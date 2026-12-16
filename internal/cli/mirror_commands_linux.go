//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

const (
	linuxMirrorAvailable  = true
	platformSyncCheckHelp = "compare server and local mailbox counts and UIDs without fetching bodies"
	platformSyncHelpNote  = ""
)

type LinuxMirrorBackend interface {
	SyncAccount(context.Context, statepaths.Paths, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.LinuxSyncMode) (mail.LinuxSyncAccountReport, error)
	RefreshSearchIndex(context.Context, statepaths.Paths, accounts.Account, bool) (int, bool, error)
	CheckAccount(context.Context, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.SyncCheckRequest) (mail.SyncCheckResult, error)
	NewAccountMessages(context.Context, statepaths.Paths, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.NewMessagesRequest) (mail.NewMailbox, error)
	Close() error
}

type linuxMirrorBinding struct {
	open      func(context.Context, statepaths.Paths, bool) (LinuxMirrorBackend, error)
	errorCode func(error) string
	probeSQL  func(context.Context) (string, error)
}

type linuxMirrorContextKey struct{}

// WithLinuxMirror binds the binary's native store to one CLI invocation.
func WithLinuxMirror(ctx context.Context,
	open func(context.Context, statepaths.Paths, bool) (LinuxMirrorBackend, error), classify func(error) string,
	probeSQLite func(context.Context) (string, error)) context.Context {
	return context.WithValue(ctx, linuxMirrorContextKey{}, linuxMirrorBinding{open: open, errorCode: classify, probeSQL: probeSQLite})
}

type linuxMirrorCommand struct {
	paths    statepaths.Paths
	profiles []accounts.Account
	options  mirrorCommandOptions
	store    LinuxMirrorBackend
	client   *imapclient.Client
	binding  linuxMirrorBinding
}

func openMirrorCommand(ctx context.Context, accountRef string, options mirrorCommandOptions,
	write bool) (linuxMirrorCommand, error) {
	command := linuxMirrorCommand{options: options}
	binding, ok := ctx.Value(linuxMirrorContextKey{}).(linuxMirrorBinding)
	if !ok || binding.open == nil || binding.errorCode == nil {
		return command, &commandError{code: "linux_mail_store_unavailable", message: "the Linux command lacks a native mail store"}
	}
	command.binding = binding
	if options.unlockFD != -1 && (options.unlockFD < 3 || accountRef == "") {
		return command, &commandError{code: "invalid_argument", message: "--unlock-fd requires a dedicated descriptor and one explicit --account"}
	}
	if err := captureLinuxCredentialInputs(ctx, options.unlockFD); err != nil {
		return command, linuxAccountFailure(err)
	}
	paths, err := statepaths.Default()
	if err != nil {
		return command, linuxAccountFailure(err)
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return command, linuxAccountFailure(err)
	}
	if accountRef == "" {
		for _, profile := range catalog.Accounts {
			if profile.Enabled && profile.IMAP != nil {
				command.profiles = append(command.profiles, profile)
			}
		}
	} else {
		ref, err := mailref.DecodeAccount(accountRef)
		if err != nil {
			return command, &commandError{code: "invalid_argument", message: "supply a valid account ref from accounts list", cause: err}
		}
		profile, err := catalog.Find(ref.AccountID)
		if err != nil {
			return command, linuxAccountFailure(err)
		}
		if profile.Enabled && profile.IMAP != nil {
			command.profiles = append(command.profiles, profile)
		}
	}
	if len(command.profiles) == 0 {
		return command, &commandError{code: "account_imap_unavailable", message: "configure an enabled account with IMAP access"}
	}
	if !options.indexOnly && accountRef != "" {
		if err := paths.RequireRestoredAccount(ctx, command.profiles[0].ID, command.profiles[0].CreatedRestoreEpoch); err != nil {
			return command, err
		}
	}
	if options.unlockFD != -1 {
		if !linuxServiceVaultAccount(command.profiles[0]) {
			return command, &commandError{code: "invalid_argument", message: "--unlock-fd requires a service vault account", flag: "--unlock-fd"}
		}
	}
	command.paths = paths
	command.store, err = binding.open(ctx, paths, write)
	if err != nil {
		return linuxMirrorCommand{}, linuxSyncCommandError(err, binding.errorCode)
	}
	if options.indexOnly {
		return command, nil
	}
	command.client, err = imapclient.NewWithOptions(imapclient.ClientOptions{
		MutationLockDir: filepath.Join(paths.State, "imap-locks"), MaxConnectionsPerAccount: options.connections,
	})
	if err != nil {
		return linuxMirrorCommand{}, errors.Join(linuxSyncCommandError(err, binding.errorCode), command.close())
	}
	return command, nil
}

func newLinuxMirrorClient(paths statepaths.Paths) (*imapclient.Client, error) {
	return imapclient.NewWithOptions(imapclient.ClientOptions{MutationLockDir: filepath.Join(paths.State, "imap-locks")})
}

func (command linuxMirrorCommand) close() error {
	var result error
	if command.client != nil {
		result = command.client.Close()
	}
	if command.store != nil {
		result = errors.Join(result, command.store.Close())
	}
	return result
}

func (command linuxMirrorCommand) configure(ctx context.Context, profile accounts.Account) (transport.ImapConfig, error) {
	if err := command.paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
		return transport.ImapConfig{}, err
	}
	backend, err := openLinuxCredentialBackend(ctx, command.paths, profile, command.options.unlockFD, command.options.interactive, false)
	if err != nil {
		return transport.ImapConfig{}, linuxAccountFailure(err)
	}
	// Each configuration, and so each watch cycle, opens and closes its own
	// credential store connection: a keyring restart or a profile revision
	// change never meets a connection from an earlier cycle.
	config, err := linuxMirrorIMAPConfig(ctx, command.paths, profile, backend, command.options.interactive)
	if closeErr := closeLinuxCredentialBackend(backend); closeErr != nil && err == nil {
		return transport.ImapConfig{}, linuxAccountFailure(closeErr)
	}
	return config, err
}

func linuxMirrorIMAPConfig(ctx context.Context, paths statepaths.Paths, profile accounts.Account, backend credentials.Store, interactive bool) (transport.ImapConfig, error) {
	if profile.IMAP == nil {
		return transport.ImapConfig{}, &commandError{code: "account_imap_unavailable", message: "the account has no IMAP endpoint"}
	}
	config := linuxIMAPEndpointConfig(profile)
	if profile.IMAP.AuthMethod == accounts.AuthOAuth {
		for _, name := range []mailoauth.ProviderName{mailoauth.Google, mailoauth.Microsoft} {
			if !mailoauth.MailEndpoint(name, profile.IMAP, false) {
				continue
			}
			provider, err := newLinuxOAuthProvider(ctx, paths, name, true, false)
			if err != nil {
				return transport.ImapConfig{}, linuxAccountFailure(err)
			}
			access, err := linuxRefreshOAuthAccess(ctx, paths, backend, profile, credentials.IMAP, provider, interactive)
			if err != nil {
				return transport.ImapConfig{}, linuxAccountFailure(err)
			}
			config.AccessToken, config.OAuthRevision, config.OAuthExpiry = access.Token, access.Revision, access.Expiry
			config.OAuthRenewer = newLinuxOAuthRenewer(paths, profile, credentials.IMAP, provider, backend)
			return config, nil
		}
		return transport.ImapConfig{}, &commandError{code: mailoauth.CodeInvalidBinding, message: "the configured IMAP endpoint does not accept a registered OAuth grant"}
	}
	record, err := credentials.Resolve(ctx, backend, profile, credentials.IMAP, false, interactive)
	if err != nil {
		return transport.ImapConfig{}, linuxAccountFailure(err)
	}
	if profile.IMAP.AuthMethod != accounts.AuthPassword || record.Value.Password == "" {
		return transport.ImapConfig{}, &commandError{code: "account_imap_unavailable", message: "the account needs an authorized IMAP credential"}
	}
	config.Password = record.Value.Password
	return config, nil
}

type linuxReadAccessKey struct{}

type linuxReadAccess struct {
	unlock      int
	interactive bool
	prompt      sync.Mutex
	configs     sync.Map
}

type linuxReadCredentialKey struct {
	account  string
	revision uint64
}

// linuxReadCredential is one invocation's opened credential source for a
// profile revision. A password entry keeps the finished configuration; an
// OAuth entry keeps only the backend, so every new connection asks
// credentials.RefreshOAuth, which rereads the grant under its slot lock and
// enforces expiry and credential revision before reusing an access token.
type linuxReadCredential struct {
	ready   chan struct{}
	done    atomic.Bool
	backend credentials.Store
	config  transport.ImapConfig
	err     error
}

var (
	linuxOpenReadBackend    = openLinuxCredentialBackend
	linuxRefreshOAuthAccess = credentials.RefreshOAuth
)

// linuxOAuthRenewer serves one configuration whose access token a mail
// server rejected: the first call drops that token from the credential store
// and the invocation cache and refreshes once; every later call returns the
// same token or error, so a second rejection is reported instead of looping.
// A vault the invocation already unlocked, whatever unlocked it, is reused
// as backend: a vault holds no connection, so it stays usable after
// closeLinuxCredentialBackend, and a one-shot --unlock-fd is never read
// again. Any other backend is opened non-interactively for the renewal and
// closed after it, so no prompt runs during a transfer.
type linuxOAuthRenewer struct {
	paths    statepaths.Paths
	profile  accounts.Account
	protocol credentials.Protocol
	provider mailoauth.Provider
	vault    *credentials.Vault

	mu    sync.Mutex
	done  bool
	token string
	err   error
}

func (renewer *linuxOAuthRenewer) Renew(ctx context.Context, rejected string) (string, error) {
	renewer.mu.Lock()
	defer renewer.mu.Unlock()
	if !renewer.done {
		renewer.done = true
		renewer.token, renewer.err = renewLinuxOAuthAccess(ctx, renewer, rejected)
	}
	return renewer.token, renewer.err
}

// newLinuxOAuthRenewer keeps backend for the renewal only when it is a vault.
func newLinuxOAuthRenewer(paths statepaths.Paths, profile accounts.Account, protocol credentials.Protocol,
	provider mailoauth.Provider, backend credentials.Store) *linuxOAuthRenewer {
	vault, _ := backend.(*credentials.Vault)
	return &linuxOAuthRenewer{paths: paths, profile: profile, protocol: protocol, provider: provider, vault: vault}
}

func renewLinuxOAuthAccess(ctx context.Context, renewer *linuxOAuthRenewer, rejected string) (_ string, resultErr error) {
	paths, profile, protocol, provider := renewer.paths, renewer.profile, renewer.protocol, renewer.provider
	var backend credentials.Store = renewer.vault
	if renewer.vault == nil {
		opened, err := linuxOpenReadBackend(ctx, paths, profile, -1, false, false)
		if err != nil {
			return "", linuxAccountFailure(err)
		}
		defer func() {
			if err := closeLinuxCredentialBackend(opened); err != nil && resultErr == nil {
				resultErr = linuxAccountFailure(err)
			}
		}()
		backend = opened
	}
	if err := credentials.DiscardOAuthAccess(ctx, paths, backend, profile, protocol, rejected); err != nil {
		return "", linuxAccountFailure(err)
	}
	access, err := linuxRefreshOAuthAccess(ctx, paths, backend, profile, protocol, provider, false)
	if err != nil {
		return "", linuxAccountFailure(err)
	}
	return access.Token, nil
}

func parseReadFlags(ctx context.Context, flags *flag.FlagSet, args []string, jsonOutput *bool, stdout, stderr io.Writer) (context.Context, int) {
	id := strings.ReplaceAll(flags.Name(), " ", ".")
	var offline bool
	if !linuxMailboxMutation(id) && !linuxDraftSendCommand(id) {
		flags.BoolVar(&offline, "offline", false, "read from the Linux mirror without network or credential access")
	}
	access := &linuxReadAccess{unlock: -1}
	switch id {
	case "messages.get", "messages.raw", "messages.state", "messages.effect", "attachments.list", "attachments.save",
		"drafts.open", "drafts.adopt", "messages.reply", "messages.forward":
		flags.IntVar(&access.unlock, "unlock-fd", -1, "dedicated descriptor holding the service vault identity for an online read")
	case "messages.mark", "messages.move", "messages.copy", "messages.delete":
		flags.IntVar(&access.unlock, "unlock-fd", -1, "dedicated descriptor holding the service vault identity for an online mailbox change")
	case "drafts.send", "drafts.reconcile":
		flags.IntVar(&access.unlock, "unlock-fd", -1, "dedicated descriptor holding the service vault identity for online draft delivery or recovery")
	}
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return ctx, code
	}
	if id == "messages.effect" {
		observe := flags.Lookup("observe").Value.String() == "true"
		if observe && offline || !observe && access.unlock != -1 {
			return ctx, failCommand(id, *jsonOutput, &mail.ValidationError{Message: "--observe requires online access; --unlock-fd requires --observe"}, stdout, stderr)
		}
		if !observe {
			return mail.WithOfflineRead(ctx), -1
		}
	}
	if access.unlock != -1 && (offline || access.unlock < 3) {
		return ctx, failCommand(id, *jsonOutput, &mail.ValidationError{Message: "--unlock-fd requires online access and a descriptor of at least 3", Flag: "--unlock-fd"}, stdout, stderr)
	}
	if offline {
		return mail.WithOfflineRead(ctx), -1
	}
	if err := captureLinuxCredentialInputs(ctx, access.unlock); err != nil {
		return ctx, failCommand(id, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	access.interactive = !*jsonOutput
	return context.WithValue(ctx, linuxReadAccessKey{}, access), -1
}

// ConfigureLinuxReadTransport resolves one invocation's protected IMAP input
// after the native reader has accepted the exact reference and online policy.
func ConfigureLinuxReadTransport(ctx context.Context, paths statepaths.Paths, profile accounts.Account) (transport.ImapConfig, error) {
	access, ok := ctx.Value(linuxReadAccessKey{}).(*linuxReadAccess)
	if !ok || mail.OfflineRead(ctx) {
		return transport.ImapConfig{}, &commandError{code: "offline_source_unavailable", message: "online mail access is disabled for this invocation"}
	}
	if err := ctx.Err(); err != nil {
		return transport.ImapConfig{}, err
	}
	if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
		return transport.ImapConfig{}, err
	}
	if access.unlock != -1 && !linuxServiceVaultAccount(profile) {
		return transport.ImapConfig{}, &mail.ValidationError{Message: "--unlock-fd requires a service vault account", Flag: "--unlock-fd"}
	}
	oauth := profile.IMAP != nil && profile.IMAP.AuthMethod == accounts.AuthOAuth
	entry := &linuxReadCredential{ready: make(chan struct{})}
	key := linuxReadCredentialKey{profile.ID, profile.Revision}
	if existing, loaded := access.configs.LoadOrStore(key, entry); loaded {
		entry = existing.(*linuxReadCredential)
		if !entry.done.Load() {
			select {
			case <-ctx.Done():
				return transport.ImapConfig{}, ctx.Err()
			case <-entry.ready:
			}
		}
		if err := ctx.Err(); err != nil {
			return transport.ImapConfig{}, err
		}
		if linuxReadCredentialContextFailure(entry.err) {
			// The owner removed its entry before closing ready; resolve anew.
			return ConfigureLinuxReadTransport(ctx, paths, profile)
		}
		if entry.err != nil || !oauth {
			return entry.config, entry.err
		}
		return linuxMirrorIMAPConfig(ctx, paths, profile, entry.backend, access.interactive)
	}
	defer func() {
		// A deadline or cancellation belongs to this caller only and is
		// never cached for later lookups of the invocation.
		if linuxReadCredentialContextFailure(entry.err) {
			access.configs.Delete(key)
		}
		entry.done.Store(true)
		close(entry.ready)
	}()
	if access.interactive && profile.CredentialBackend == accounts.CredentialVault && profile.Vault != nil && profile.Vault.Mode == accounts.VaultInteractive {
		access.prompt.Lock()
		entry.backend, entry.err = linuxOpenReadBackend(ctx, paths, profile, access.unlock, true, false)
		access.prompt.Unlock()
	} else {
		entry.backend, entry.err = linuxOpenReadBackend(ctx, paths, profile, access.unlock, access.interactive, false)
	}
	if entry.err != nil {
		entry.err = linuxAccountFailure(entry.err)
		return entry.config, entry.err
	}
	if oauth {
		return linuxMirrorIMAPConfig(ctx, paths, profile, entry.backend, access.interactive)
	}
	entry.config, entry.err = linuxMirrorIMAPConfig(ctx, paths, profile, entry.backend, access.interactive)
	return entry.config, entry.err
}

func linuxReadCredentialContextFailure(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func platformSync(ctx context.Context, _ *mail.Service, ref string, options mirrorCommandOptions) (_ mail.SyncResult, resultErr error) {
	command, err := openMirrorCommand(ctx, ref, options, true)
	if err != nil {
		return mail.SyncResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, command.close()) }()
	result := mail.SyncResult{AccountRef: ref, IndexOnly: options.indexOnly}
	if options.indexOnly {
		for index, profile := range command.profiles {
			accountRef, err := mailref.EncodeAccount(profile.ID)
			if err != nil {
				return result, err
			}
			count, pending, err := command.store.RefreshSearchIndex(ctx, command.paths, profile, options.rebuildIndex && index == 0)
			report := mail.LinuxSyncAccountReport{AccountID: profile.ID, AccountRef: accountRef, IndexedDocuments: &count, Mailboxes: []mail.LinuxSyncMailboxReport{}}
			if pending {
				report.Gap = "index_pending"
			}
			if err != nil {
				failure := linuxSyncCommandError(err, command.binding.errorCode)
				report.FailureCode = errorCode(failure)
				result.Linux = append(result.Linux, report)
				return result, failure
			}
			result.Linux = append(result.Linux, report)
			result.Triggered = true
		}
		return result, nil
	}
	accountRefs := make([]string, len(command.profiles))
	for index, profile := range command.profiles {
		if accountRefs[index], err = mailref.EncodeAccount(profile.ID); err != nil {
			return result, errors.Join(resultErr, err)
		}
	}
	deadline := time.Now().Add(time.Duration(options.maxSeconds) * time.Second)
	reports := make([]mail.LinuxSyncAccountReport, len(command.profiles))
	failures := make([]error, len(command.profiles))
	forEachLinuxAccount(len(command.profiles), linuxAccountLimit(options.interactive), func(index int) {
		profile := command.profiles[index]
		// One configuration serves every round: a credential input such as
		// --unlock-fd is read once.
		report := mail.LinuxSyncAccountReport{Mailboxes: []mail.LinuxSyncMailboxReport{}}
		config, err := command.configure(ctx, profile)
		if err == nil {
			report, err = syncLinuxProfileRounds(deadline, func() bool { return linuxSyncConfigLastsARound(config, time.Now()) },
				func() (mail.LinuxSyncAccountReport, error) {
					return command.store.SyncAccount(ctx, command.paths, command.client, profile, config, mail.LinuxSyncRefresh)
				})
		}
		if err != nil {
			failures[index] = linuxSyncCommandError(err, command.binding.errorCode)
			report.FailureCode = errorCode(failures[index])
		}
		reports[index] = report
	})
	for index, report := range reports {
		report.AccountID, report.AccountRef = command.profiles[index].ID, accountRefs[index]
		if report.Mailboxes == nil {
			report.Mailboxes = []mail.LinuxSyncMailboxReport{}
		}
		resultErr = errors.Join(resultErr, failures[index])
		result.Linux = append(result.Linux, report)
		result.Triggered = result.Triggered || report.CatalogKnown
	}
	complete, continuable := linuxSyncCompleteness(result.Linux)
	result.Complete, result.Continuable, result.MaxSeconds = &complete, continuable, options.maxSeconds
	return result, resultErr
}

// linuxSyncContinuableGaps are the gaps that another bounded round advances;
// the others need disk space, a server change or the user.
var linuxSyncContinuableGaps = []string{"inventory_pending", "source_pending", "index_pending"}

// linuxSyncRoundBound is the longest a single sync round may take: the
// command deadline of a sync without a budget.
const linuxSyncRoundBound = 2 * time.Minute

// linuxSyncConfigLastsARound reports whether the configuration's OAuth
// access token, if any, stays valid for another full round. A password
// configuration does not expire.
func linuxSyncConfigLastsARound(config transport.ImapConfig, now time.Time) bool {
	return config.OAuthExpiry.IsZero() || config.OAuthExpiry.Sub(now) > linuxSyncRoundBound+time.Minute
}

// syncLinuxProfileRounds runs one sync round and, while the deadline has not
// passed and the configuration lasts another round, further rounds as long
// as the account has a continuable gap and the previous round made progress.
// The budget is checked only between rounds.
func syncLinuxProfileRounds(deadline time.Time, configUsable func() bool, round func() (mail.LinuxSyncAccountReport, error)) (mail.LinuxSyncAccountReport, error) {
	report, err := round()
	for err == nil && linuxSyncAccountContinuable(report) && time.Now().Before(deadline) && configUsable() {
		before := linuxSyncProgress(report)
		report, err = round()
		if err == nil && linuxSyncProgress(report) == before {
			break
		}
	}
	return report, err
}

func linuxSyncAccountContinuable(report mail.LinuxSyncAccountReport) bool {
	if report.FailureCode != "" {
		return false
	}
	if slices.Contains(linuxSyncContinuableGaps, report.Gap) {
		return true
	}
	return slices.ContainsFunc(report.Mailboxes, func(mailbox mail.LinuxSyncMailboxReport) bool {
		return slices.Contains(linuxSyncContinuableGaps, mailbox.Gap)
	})
}

// linuxSyncProgress sums the durable per-mailbox counts a round can advance.
func linuxSyncProgress(report mail.LinuxSyncAccountReport) int {
	total := 0
	for _, mailbox := range report.Mailboxes {
		total += mailbox.HeaderCount + mailbox.RawComplete + mailbox.RawOversize + mailbox.RawUnavailable + mailbox.Indexed
		if mailbox.InventoryComplete {
			total++
		}
	}
	return total
}

// linuxSyncCompleteness reports whether every account and mailbox ended
// without a gap, and whether an incomplete result can be advanced by running
// the same command again.
func linuxSyncCompleteness(reports []mail.LinuxSyncAccountReport) (complete, continuable bool) {
	complete = true
	for _, report := range reports {
		if report.FailureCode != "" || report.Gap != "" || slices.ContainsFunc(report.Mailboxes, func(mailbox mail.LinuxSyncMailboxReport) bool {
			return mailbox.Gap != ""
		}) {
			complete = false
		}
		continuable = continuable || linuxSyncAccountContinuable(report)
	}
	return complete, !complete && continuable
}

func platformSyncCheck(ctx context.Context, _ *mail.Service, ref string, options mirrorCommandOptions) (_ mail.SyncCheckResult, resultErr error) {
	request := mail.SyncCheckRequest{MailboxRef: options.checkMailbox, Cursor: options.checkCursor}
	if strings.HasPrefix(request.MailboxRef, "mbx_") {
		mailbox, err := mailref.DecodeMailbox(request.MailboxRef)
		if err != nil {
			return mail.SyncCheckResult{}, &commandError{code: "invalid_argument", message: "invalid mailbox reference", cause: err}
		}
		accountRef, err := mailref.EncodeAccount(mailbox.AccountID)
		if err != nil || (ref != "" && ref != accountRef) {
			return mail.SyncCheckResult{}, &commandError{code: "invalid_argument", message: "mailbox and account references must match", cause: err}
		}
		ref = accountRef
	}
	command, err := openMirrorCommand(ctx, ref, options, false)
	if err != nil {
		return mail.SyncCheckResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, command.close()) }()
	if request.MailboxRef != "" && len(command.profiles) != 1 {
		return mail.SyncCheckResult{}, &commandError{code: "invalid_argument",
			message: "--mailbox with a role or path needs --account when several accounts are enabled"}
	}
	return collectLinuxSyncCheck(ctx, ref, command.profiles, func(ctx context.Context, profile accounts.Account) (mail.SyncCheckResult, error) {
		config, err := command.configure(ctx, profile)
		if err != nil {
			return mail.SyncCheckResult{}, err
		}
		return command.store.CheckAccount(ctx, command.client, profile, config, request)
	}, command.binding.errorCode)
}

// collectLinuxSyncCheck checks each profile in order. A caller cancellation
// stops before the next profile and returns operation_canceled with the
// collected rows; a cursor that does not match is a plain invalid_argument
// without partial data.
func collectLinuxSyncCheck(ctx context.Context, ref string, profiles []accounts.Account,
	check func(context.Context, accounts.Account) (mail.SyncCheckResult, error), classify func(error) string) (mail.SyncCheckResult, error) {
	result := mail.SyncCheckResult{AccountRef: ref, Mailboxes: []mail.MailboxDelta{}}
	var lastFailure error
	observed := false
	for _, profile := range profiles {
		if canceled := linuxCallerCanceled(ctx, nil, "sync check"); canceled != nil {
			return result, canceled
		}
		captured, err := check(ctx, profile)
		if errors.Is(err, mail.ErrSyncCheckCursor) {
			return mail.SyncCheckResult{}, err
		}
		if canceled := linuxCallerCanceled(ctx, err, "sync check"); canceled != nil {
			return result, canceled
		}
		result.Mailboxes = append(result.Mailboxes, captured.Mailboxes...)
		result.Failures = append(result.Failures, captured.Failures...)
		result.Skipped = append(result.Skipped, captured.Skipped...)
		result.MismatchedMailboxes += captured.MismatchedMailboxes
		if err != nil {
			accountRef, refErr := mailref.EncodeAccount(profile.ID)
			if refErr != nil {
				return result, refErr
			}
			lastFailure = linuxSyncCommandError(err, classify)
			result.Failures = append(result.Failures, mail.SyncCheckFailure{
				Account: accountRef, Code: errorCode(lastFailure), Message: lastFailure.Error(),
			})
			continue
		}
		observed = true
	}
	if !observed {
		return result, lastFailure
	}
	result.Complete = len(result.Failures) == 0
	result.CountsMatch = result.Complete && result.MismatchedMailboxes == 0
	return result, nil
}

func platformNewMessages(ctx context.Context, _ *mail.Service, request mail.NewMessagesRequest,
	options mirrorCommandOptions) (_ mail.NewMessagesResult, resultErr error) {
	if strings.HasPrefix(request.MailboxRef, "mbx_") {
		ref, err := mailref.DecodeMailbox(request.MailboxRef)
		if err != nil {
			return mail.NewMessagesResult{}, &commandError{code: "invalid_argument", message: "invalid mailbox reference", cause: err}
		}
		accountRef, err := mailref.EncodeAccount(ref.AccountID)
		if err != nil || (request.AccountRef != "" && request.AccountRef != accountRef) {
			return mail.NewMessagesResult{}, &commandError{code: "invalid_argument", message: "mailbox and account references must match", cause: err}
		}
		request.AccountRef = accountRef
	}
	command, err := openMirrorCommand(ctx, request.AccountRef, options, false)
	if err != nil {
		return mail.NewMessagesResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, command.close()) }()
	return collectLinuxNewMessages(ctx, command.profiles, request, linuxAccountLimit(options.interactive), func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
		config, err := command.configure(ctx, profile)
		if err != nil {
			return mail.NewMailbox{}, err
		}
		return command.store.NewAccountMessages(ctx, command.paths, command.client, profile, config, request)
	}, command.binding.errorCode)
}

// linuxAccountLimit is the number of accounts a command works on at once.
// Human mode handles one account at a time because a credential store may
// prompt on the terminal.
func linuxAccountLimit(interactive bool) int {
	if interactive {
		return 1
	}
	return mail.AccountConcurrency
}

// forEachLinuxAccount runs work for every account index, at most limit at a
// time, and returns once all have finished. Work stores its own result by
// index, so the caller aggregates in catalog order.
func forEachLinuxAccount(count, limit int, work func(index int)) {
	var group errgroup.Group
	group.SetLimit(limit)
	for index := range count {
		group.Go(func() error {
			work(index)
			return nil
		})
	}
	_ = group.Wait()
}

// collectLinuxNewMessages observes the profiles, at most limit at a time,
// and aggregates them in catalog order. Caller cancellation starts no
// further profile, so no later credential lookup happens, and returns the
// rows before the first account it stopped with operation_canceled; an
// elapsed deadline while the caller is live stays a per-account failure.
func collectLinuxNewMessages(ctx context.Context, profiles []accounts.Account, request mail.NewMessagesRequest, limit int,
	observe func(context.Context, accounts.Account) (mail.NewMailbox, error), classify func(error) string) (mail.NewMessagesResult, error) {
	result := mail.NewMessagesResult{Mailboxes: []mail.NewMailbox{}, Skipped: []mail.SyncCheckSkip{}, Failures: []mail.NewMessagesFailure{}}
	type observation struct {
		started bool
		row     mail.NewMailbox
		err     error
	}
	observations := make([]observation, len(profiles))
	forEachLinuxAccount(len(profiles), limit, func(index int) {
		if linuxCallerCanceled(ctx, nil, "new-message discovery") != nil {
			return
		}
		observations[index].started = true
		observations[index].row, observations[index].err = observe(ctx, profiles[index])
	})
	var lastFailure error
	for index, profile := range profiles {
		if !observations[index].started {
			return result, linuxCallerCanceled(ctx, nil, "new-message discovery")
		}
		row, err := observations[index].row, observations[index].err
		if err != nil {
			if canceled := linuxCallerCanceled(ctx, err, "new-message discovery"); canceled != nil {
				return result, canceled
			}
			lastFailure = linuxSyncCommandError(err, classify)
			accountRef, refErr := mailref.EncodeAccount(profile.ID)
			if refErr != nil {
				return result, refErr
			}
			result.Failures = append(result.Failures, mail.NewMessagesFailure{
				Account: accountRef, Mailbox: request.MailboxRef, Code: errorCode(lastFailure), Message: lastFailure.Error(),
			})
			continue
		}
		if row.State != mail.NewMailboxStateChecked {
			code := transport.CodeMailboxUIDValidityChanged
			if row.State == mail.NewMailboxStateUnresolved {
				// Linux leaves a mailbox unresolved only when the mirror
				// belongs to another receiving identity.
				code = "account_binding_changed"
			}
			result.Failures = append(result.Failures, mail.NewMessagesFailure{
				Account: row.AccountRef, Mailbox: row.MailboxRef, Code: code, Message: row.Reason,
			})
		}
		result.Mailboxes = append(result.Mailboxes, row)
		result.NewCount += row.NewCount
	}
	if len(result.Mailboxes) == 0 && lastFailure != nil {
		return result, lastFailure
	}
	result.Complete = len(result.Failures) == 0
	return result, nil
}

// linuxCallerCanceled reports caller cancellation of a per-account loop,
// including a wrapped cancellation cause, like macOS discovery does; a
// deadline is not one.
func linuxCallerCanceled(ctx context.Context, err error, operation string) error {
	contextErr := ctx.Err()
	if contextErr != context.Canceled && (contextErr != nil || !errors.Is(err, context.Canceled)) {
		return nil
	}
	return &commandError{code: "operation_canceled", message: operation + " canceled", cause: errors.Join(context.Canceled, err)}
}

func initialLinuxMirrorPreview(ctx context.Context, paths statepaths.Paths, profile accounts.Account,
	backend credentials.Store, interactive bool) (state string) {
	binding, ok := ctx.Value(linuxMirrorContextKey{}).(linuxMirrorBinding)
	if !ok || binding.open == nil {
		return "pending"
	}
	previewCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := paths.RequireRestoredAccount(previewCtx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
		return "pending"
	}
	config, err := linuxMirrorIMAPConfig(previewCtx, paths, profile, backend, interactive)
	if err != nil {
		return "pending"
	}
	store, err := binding.open(previewCtx, paths, true)
	if err != nil {
		return "pending"
	}
	command := linuxMirrorCommand{store: store}
	defer func() {
		if err := command.close(); err != nil {
			state = "pending"
		}
	}()
	command.client, err = newLinuxMirrorClient(paths)
	if err != nil {
		return "pending"
	}
	report, err := store.SyncAccount(previewCtx, paths, command.client, profile, config, mail.LinuxSyncPreview)
	if err != nil || report.ObservedMailboxes == 0 {
		return "pending"
	}
	return "previewed"
}

func linuxSyncCommandError(err error, classify func(error) string) error {
	if existing, ok := errors.AsType[*commandError](err); ok {
		return existing
	}
	if operation, ok := errors.AsType[*mail.OperationError](err); ok {
		return operation
	}
	if waiting, ok := errors.AsType[*statepaths.AccountOwnerWaitError](err); ok {
		return waiting
	}
	failure := &commandError{code: "operation_failed", message: "the Linux mail observation could not finish", cause: err}
	switch classify(err) {
	case "mailbox_observation_changed":
		failure.code, failure.message = "mailbox_observation_changed", "mailbox or account changed; retry the observation"
	case "not_found":
		failure.code, failure.message = "not_found", "the selected mailbox is unavailable"
	case "linux_mail_store_unavailable":
		failure.code, failure.message = "linux_mail_store_unavailable", err.Error()
	case "disk_space":
		failure.code, failure.message = "disk_space", "insufficient disk space to commit the Linux mail checkpoint"
	default:
		if code := mail.ContextErrorCode(err); code == "operation_canceled" {
			failure.code, failure.message = code, "synchronization was canceled; committed progress is retained"
		} else if code == "operation_timeout" {
			failure.code, failure.message = code, "synchronization ran out of time; committed progress is retained"
		} else if code := transport.ErrorCode(err); code != "" {
			failure.code, failure.message = code, err.Error()
		}
	}
	return failure
}
