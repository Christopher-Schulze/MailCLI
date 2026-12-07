//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

type localMirrorDiagnosticReader interface {
	LocalDiagnostics(context.Context, []accounts.Account) ([]mail.Check, error)
}

func runLinuxDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := newFlagSet("doctor", stderr)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	live := flags.Bool("live", false, "authenticate to configured endpoints without submitting mail")
	diagnostics := flags.Bool("diagnostics", false, "include phase timings")
	account := flags.String("account", "", "inspect one Linux account reference")
	unlock := flags.Int("unlock-fd", -1, "dedicated service vault identity descriptor for one live account probe")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if *unlock != -1 && (!*live || *account == "" || *unlock < 3) {
		return failCommand("doctor", *jsonOutput, &mail.ValidationError{Message: "--unlock-fd requires --live, an explicit account and a descriptor of at least 3"}, stdout, stderr)
	}
	var accountID string
	if *account != "" {
		ref, err := mailref.DecodeAccount(*account)
		if err != nil {
			return failCommand("doctor", *jsonOutput, &mail.ValidationError{Message: "supply an account reference from accounts list"}, stdout, stderr)
		}
		accountID = ref.AccountID
	}
	if err := captureLinuxCredentialInputs(ctx, *unlock); err != nil {
		return failCommand("doctor", *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	localCtx, cancel := context.WithTimeout(ctx, linuxDoctorBudget)
	defer cancel()
	started := time.Now()
	checks, paths, profiles := linuxDoctorLocal(localCtx, accountID)
	var timings []mail.DiagnosticTiming
	if *diagnostics {
		timings = append(timings, mail.DiagnosticTiming{Phase: "local", Milliseconds: float64(time.Since(started)) / float64(time.Millisecond)})
	}
	if *live && len(profiles) != 0 {
		started = time.Now()
		checks = append(checks, linuxDoctorLive(ctx, paths, profiles, *unlock, !*jsonOutput)...)
		if *diagnostics {
			timings = append(timings, mail.DiagnosticTiming{Phase: "live", Milliseconds: float64(time.Since(started)) / float64(time.Millisecond)})
		}
	}
	return writeDoctorReport(mail.DiagnosticReport{Checks: checks}, timings, *jsonOutput, stdout)
}

func linuxDoctorLocal(ctx context.Context, accountID string) ([]mail.Check, statepaths.Paths, []accounts.Account) {
	checks := []mail.Check{{Name: "platform", Status: "pass", Detail: "Native Linux mail backend is available."}}
	binding, bound := ctx.Value(linuxMirrorContextKey{}).(linuxMirrorBinding)
	if bound && binding.probeSQL != nil {
		detail, err := binding.probeSQL(ctx)
		if err != nil {
			checks = append(checks, linuxDoctorMirrorFailure(err, "sqlite_runtime", "SQLite runtime probe", "Verify the installed SQLite core and FTS5 support."))
		} else {
			checks = append(checks, mail.Check{Name: "sqlite_runtime", Status: "pass", Detail: detail})
		}
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil || roots.Equal(x509.NewCertPool()) {
		checks = append(checks, mail.Check{Name: "tls_trust", Status: "fail", Code: "linux_trust_store_unavailable",
			Detail: "Install or restore the distribution CA trust bundle before opening mail connections."})
	} else {
		checks = append(checks, mail.Check{Name: "tls_trust", Status: "pass", Detail: "The local system TLS trust bundle is readable."})
	}
	paths, err := statepaths.Default()
	if err != nil {
		checks = append(checks, linuxDoctorAccountCheck("paths", "Set absolute, separate and owner-private XDG paths for MailCLI.", err))
		return checks, paths, nil
	}
	epoch, err := paths.RestoreEpoch(ctx)
	if err != nil {
		if mail.ContextErrorCode(err) != "" {
			return append(checks, linuxDoctorMirrorFailure(err, "restore", "restore marker", "")), paths, nil
		}
		checks = append(checks, mail.Check{Name: "restore", Status: "fail", Code: "restore_quarantine", Detail: statepaths.ErrRestoreMarker.Error()})
		return checks, paths, nil
	}
	restoreCheckIndex := len(checks)
	if epoch != "" {
		checks = append(checks, mail.Check{Name: "restore", Status: "pass", Detail: "The recovery marker binds this store to a fresh reference epoch. Historical effect evidence is retained."})
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		checks = append(checks, linuxDoctorAccountCheck("accounts", "Inspect the private account catalog and verify its permissions and schema.", err))
		return checks, paths, nil
	}
	profiles := catalog.Accounts
	if accountID != "" {
		profile, err := catalog.Find(accountID)
		if err != nil {
			checks = append(checks, mail.Check{Name: "accounts", Status: "fail", Code: "account_not_found",
				Detail: "Select an existing Linux account with accounts list."})
			return checks, paths, nil
		}
		profiles = []accounts.Account{profile}
	}
	if len(profiles) == 0 {
		checks = append(checks, mail.Check{Name: "accounts", Status: "fail", Code: "account_imap_unavailable",
			Detail: "Configure an enabled Linux mail account with accounts setup."})
	} else {
		checks = append(checks, mail.Check{Name: "accounts", Status: "pass", Detail: fmt.Sprintf("%d account profiles selected.", len(profiles))})
	}
	for _, profile := range profiles {
		accountRef, err := mailref.EncodeAccount(profile.ID)
		if err != nil {
			checks = append(checks, mail.Check{Name: "accounts", Status: "fail", Code: "account_configuration_failed",
				Detail: "An account cannot be represented by a valid account reference."})
			return checks, paths, nil
		}
		prefix := "account/" + accountRef + "/"
		checks = append(checks, localLinuxCredentialChecks(ctx, paths, profile, prefix)...)
		if epoch == "" {
			continue
		}
		if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
			if mail.ContextErrorCode(err) != "" {
				checks = append(checks, linuxDoctorMirrorFailure(err, prefix+"restore", "restore marker", ""))
				continue
			}
			detail := statepaths.ErrRestoreAccount.Error()
			if errors.Is(err, statepaths.ErrRestoreMarker) {
				detail = statepaths.ErrRestoreMarker.Error()
			}
			checks = append(checks, mail.Check{Name: prefix + "restore", Status: "warn",
				Code: "restore_quarantine", Detail: detail})
		}
	}
	if check := inspectLinuxSendClaims(ctx, paths); check.Name != "" {
		checks = append(checks, check)
	}
	if check := inspectSignatureConfigCheck(ctx, mail.NewSignatureStore(paths.Config)); check.Name != "" {
		checks = append(checks, check)
	}
	if !bound || binding.open == nil {
		return append(checks, mail.Check{Name: "mirror", Status: "skip", Detail: "The local SQLite diagnostic adapter is unavailable."}), paths, profiles
	}
	store, err := binding.open(ctx, paths, false)
	if err == nil && store == nil {
		return append(checks, mail.Check{Name: "mirror", Status: "skip", Detail: "No local mirror exists. Run sync after configuring IMAP."}), paths, profiles
	}
	if err == nil {
		reader, ok := store.(localMirrorDiagnosticReader)
		if ok {
			var localChecks []mail.Check
			localChecks, err = reader.LocalDiagnostics(ctx, profiles)
			checks = append(checks, localChecks...)
		}
		err = errors.Join(err, store.Close())
	}
	if err == nil {
		return checks, paths, profiles
	}
	if errors.Is(err, statepaths.ErrRestoreMarker) && mail.ContextErrorCode(err) == "" && !doctorConfirmedIntegrity(err) {
		check := mail.Check{Name: "restore", Status: "fail", Code: "restore_quarantine", Detail: statepaths.ErrRestoreMarker.Error()}
		if epoch != "" {
			checks[restoreCheckIndex] = check
		} else {
			checks = append(checks, check)
		}
		return checks, paths, nil
	}
	checks = append(checks, linuxDoctorMirrorFailure(err, "mirror", "local mirror", "Retry the local mirror check."))
	return checks, paths, profiles
}

func doctorConfirmedIntegrity(err error) bool {
	var integrity interface{ ConfirmedIntegrityFailure() bool }
	return errors.As(err, &integrity) && integrity.ConfirmedIntegrityFailure()
}

func linuxDoctorMirrorFailure(err error, name, phase, fallback string) mail.Check {
	check := mail.Check{Name: name, Status: "fail", Code: "linux_mail_store_unavailable", Detail: phase + ": " + fallback}
	var detail interface {
		error
		DiagnosticDetail() string
	}
	if errors.As(err, &detail) {
		check.Detail = detail.DiagnosticDetail()
	}
	if code := mail.ContextErrorCode(err); code != "" && !doctorConfirmedIntegrity(err) {
		check.Code = code
		if detail == nil || mail.ContextErrorCode(detail) == "" {
			check.Detail = phase + ": the check was interrupted. Retry doctor to complete it."
		}
	}
	return check
}

func linuxDoctorAccountCheck(name, fallback string, err error) mail.Check {
	if mail.ContextErrorCode(err) != "" {
		return linuxDoctorMirrorFailure(err, name, name, fallback)
	}
	if detail, ok := unsafeLinuxPathDetail(err); ok {
		return mail.Check{Name: "paths", Status: "fail", Code: linuxPrivatePathUnsafeCode, Detail: detail}
	}
	return mail.Check{Name: name, Status: "fail", Code: "account_configuration_failed", Detail: fallback}
}

func localLinuxCredentialChecks(ctx context.Context, paths statepaths.Paths, profile accounts.Account, name string) []mail.Check {
	if !profile.Enabled {
		return []mail.Check{{Name: name + "credential_policy", Status: "skip", Detail: "Account disabled. Existing local mail remains available."}}
	}
	var busErr error
	var vaultErr error
	if profile.CredentialBackend == accounts.CredentialSecretService {
		busErr = credentials.InspectSecretServiceSocket()
	}
	if profile.Vault != nil && profile.Vault.IdentityID != "" {
		present, err := credentials.VaultIdentityPresent(ctx, paths, profile)
		vaultErr = err
		if vaultErr == nil && !present {
			vaultErr = credentials.ErrVaultAuthentication
		}
	}
	checks := []mail.Check{}
	for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
		if protocol == credentials.IMAP && profile.IMAP == nil || protocol == credentials.SMTP && profile.SMTP == nil {
			checks = append(checks, mail.Check{Name: name + string(protocol) + "_credential", Status: "skip", Detail: "This protocol is unconfigured."})
			continue
		}
		check := mail.Check{Name: name + string(protocol) + "_credential", Status: "skip"}
		switch profile.CredentialBackend {
		case accounts.CredentialVault:
			slot, err := credentials.SlotFor(profile, protocol)
			var exists bool
			err = errors.Join(err, vaultErr)
			if err == nil {
				exists, err = credentials.VaultSlotPresent(ctx, paths, slot)
			}
			switch {
			case mail.ContextErrorCode(err) != "":
				check = linuxDoctorMirrorFailure(err, check.Name, "vault metadata", "")
			case err != nil:
				check.Status, check.Code, check.Detail = "fail", "account_credential_store_unavailable", "Verify the owner-private vault directory and ciphertext."
			case !exists:
				check.Status, check.Code, check.Detail = "fail", "account_credential_missing", "Provision the credential through accounts setup or accounts authorize."
			case profile.Vault != nil && profile.Vault.Mode == accounts.VaultService:
				check.Detail = "Encrypted credential present. Supply the configured supervisor identity or --unlock-fd with --live to prove access."
			default:
				check.Detail = "Encrypted credential present. A live terminal probe can verify its passphrase and account access."
			}
		case accounts.CredentialSecretService:
			check.Detail = "Secret Service configured. Use --live in an unlocked desktop session to verify the entry."
			if busErr != nil {
				check.Status, check.Code = "warn", linuxCredentialStoreUnavailableCode
				check.Detail = linuxSecretServiceFailureMessage(busErr)
			}
		default:
			check.Status, check.Code, check.Detail = "warn", "account_credential_missing", "Choose a private credential store with accounts setup."
		}
		checks = append(checks, check)
	}
	return checks
}

func inspectLinuxSendClaims(ctx context.Context, paths statepaths.Paths) (check mail.Check) {
	root, err := privatefile.OpenDirectory(ctx, filepath.Join(paths.Data, "drafts"), false)
	if errors.Is(err, os.ErrNotExist) {
		return mail.Check{}
	}
	check = mail.Check{Name: "draft_claims", Status: "pass", Detail: "No active send claims found."}
	if err != nil {
		if mail.ContextErrorCode(err) != "" {
			return linuxDoctorMirrorFailure(err, check.Name, "draft claim inspection", "")
		}
		check.Status, check.Code, check.Detail = "fail", "draft_state_error", "Verify ownership and permissions of the private drafts directory."
		return check
	}
	defer func() {
		if err := root.Close(); err != nil && check.Code == "" {
			check.Status, check.Code, check.Detail = "warn", "draft_state_error", "The private draft directory could not be closed cleanly."
		}
	}()
	return scanLinuxSendClaims(ctx, root.ReadDir, check)
}

func scanLinuxSendClaims(ctx context.Context, readDir func(int) ([]os.DirEntry, error), check mail.Check) mail.Check {
	pending := 0
	for {
		if err := ctx.Err(); err != nil {
			check.Status, check.Code, check.Detail = "fail", mail.ContextErrorCode(err), "Draft claim inspection was interrupted. Retry doctor to complete it."
			return check
		}
		entries, err := readDir(128)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "draft_") && strings.HasSuffix(entry.Name(), ".send-claim") {
				pending++
			}
		}
		if errors.Is(err, io.EOF) {
			if pending != 0 {
				check.Status, check.Detail = "warn", fmt.Sprintf("%d active send claims need review. Inspect the affected drafts and reconcile their recorded attempts.", pending)
			}
			return check
		}
		if err != nil {
			check.Status, check.Code, check.Detail = "warn", "draft_state_error", "Draft claim inspection was incomplete. Inspect the private drafts directory."
			return check
		}
	}
}

const (
	// linuxDoctorBudget bounds the local phase and, separately, the live
	// probe of each account, so one unreachable server cannot consume the
	// budget of the accounts after it.
	linuxDoctorBudget = 30 * time.Second
	// linuxDoctorProbeLimit is the number of accounts probed at once in JSON
	// mode. Human mode probes one account at a time because a credential
	// store may prompt on the terminal.
	linuxDoctorProbeLimit = 3
)

func linuxDoctorLive(ctx context.Context, paths statepaths.Paths, profiles []accounts.Account, unlock int, interactive bool) (checks []mail.Check) {
	imap, err := newLinuxMirrorClient(paths)
	if err != nil {
		return []mail.Check{{Name: "live", Status: "fail", Code: "linux_mail_store_unavailable", Detail: "IMAP probe client could not be initialized."}}
	}
	defer func() {
		if err := imap.Close(); err != nil {
			checks = append(checks, mail.Check{Name: "live_cleanup", Status: "warn", Detail: "An authenticated probe did not close cleanly."})
		}
	}()
	smtp := smtpclient.New()
	if ctx.Err() == nil && slices.ContainsFunc(profiles, func(profile accounts.Account) bool {
		return linuxDoctorProbes(profile) && profile.CredentialBackend == accounts.CredentialSecretService
	}) {
		collectionCtx, cancelCollection := context.WithTimeout(ctx, linuxDoctorBudget)
		checks = append(checks, linuxSecretServiceCollectionCheck(credentials.InspectSecretServiceCollection(collectionCtx)))
		cancelCollection()
	}
	limit := linuxDoctorProbeLimit
	if interactive {
		limit = 1
	}
	results := probeLinuxDoctorAccounts(ctx, len(profiles), limit, linuxDoctorBudget, func(accountCtx context.Context, index int) []mail.Check {
		return linuxDoctorProbeAccount(accountCtx, paths, profiles[index], unlock, interactive, imap, smtp)
	})
	for _, result := range results {
		checks = append(checks, result...)
	}
	return checks
}

// probeLinuxDoctorAccounts runs probe for each account index with its own
// budget, at most limit at a time, and returns the results in index order.
// A probe reports its failures as checks and never stops the others.
func probeLinuxDoctorAccounts(ctx context.Context, count, limit int, budget time.Duration,
	probe func(context.Context, int) []mail.Check) [][]mail.Check {
	results := make([][]mail.Check, count)
	var group errgroup.Group
	group.SetLimit(limit)
	for index := range count {
		group.Go(func() error {
			accountCtx, cancel := context.WithTimeout(ctx, budget)
			defer cancel()
			results[index] = probe(accountCtx, index)
			return nil
		})
	}
	_ = group.Wait()
	return results
}

func linuxDoctorProbes(profile accounts.Account) bool {
	return profile.Enabled && (profile.IMAP != nil || profile.SMTP != nil)
}

func linuxDoctorProbeAccount(ctx context.Context, paths statepaths.Paths, profile accounts.Account, unlock int, interactive bool,
	imap *imapclient.Client, smtp *smtpclient.Client) []mail.Check {
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		return []mail.Check{{Name: "accounts", Status: "fail", Code: "account_configuration_failed",
			Detail: "An account cannot be represented by a valid account reference."}}
	}
	prefix := "account/" + accountRef + "/"
	if !linuxDoctorProbes(profile) {
		return []mail.Check{{Name: prefix + "live", Status: "skip", Detail: "No enabled endpoint is configured for a live probe."}}
	}
	if err := ctx.Err(); err != nil {
		return []mail.Check{{Name: prefix + "live", Status: "fail", Code: mail.ContextErrorCode(err),
			Detail: "The live probe was interrupted before this account. Retry doctor to complete it."}}
	}
	if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
		return []mail.Check{linuxLiveCheck(prefix+"live", err)}
	}
	if unlock != -1 && (profile.CredentialBackend != accounts.CredentialVault || profile.Vault == nil || profile.Vault.Mode != accounts.VaultService) {
		return []mail.Check{linuxLiveCheck(prefix+"live", &mail.ValidationError{Message: "only service vault accounts accept --unlock-fd"})}
	}
	var checks []mail.Check
	backend, err := openLinuxCredentialBackend(ctx, paths, profile, unlock, interactive, false)
	if err != nil {
		failure := linuxAccountFailure(err)
		if profile.IMAP != nil {
			checks = append(checks, linuxLiveCheck(prefix+"imap", failure))
		}
		if profile.SMTP != nil {
			checks = append(checks, linuxLiveCheck(prefix+"smtp", failure))
		}
		return checks
	}
	if profile.IMAP != nil {
		config, err := linuxMirrorIMAPConfig(ctx, paths, profile, backend, interactive)
		if err == nil {
			err = imap.Probe(ctx, config)
		}
		checks = append(checks, linuxLiveCheck(prefix+"imap", err))
	}
	if profile.SMTP != nil {
		config, err := linuxSubmissionConfig(ctx, paths, profile, backend, interactive)
		if err == nil {
			err = smtp.Probe(ctx, config)
		}
		checks = append(checks, linuxLiveCheck(prefix+"smtp", err))
	}
	if err := closeLinuxCredentialBackend(backend); err != nil {
		checks = append(checks, mail.Check{Name: prefix + "live_cleanup", Status: "warn", Detail: "The credential store connection did not close cleanly."})
	}
	return checks
}

func linuxSecretServiceCollectionCheck(err error) mail.Check {
	check := mail.Check{Name: "secret_service_collection", Status: "pass", Detail: "The default Secret Service collection is unlocked."}
	if err == nil {
		return check
	}
	check.Status = "warn"
	if errors.Is(err, credentials.ErrLocked) {
		check.Code, check.Detail = linuxCredentialUnlockRequiredCode, "The default Secret Service collection is locked."
	} else if code := mail.ContextErrorCode(err); code != "" {
		check.Status, check.Code, check.Detail = "fail", code, "The default Secret Service collection inspection was interrupted. Retry doctor to complete it."
	} else {
		check.Code = linuxCredentialStoreUnavailableCode
		check.Detail = linuxSecretServiceFailureMessage(err)
		if check.Detail == "" {
			check.Detail = "The default Secret Service collection could not be verified."
		}
	}
	return check
}

func linuxLiveCheck(name string, err error) mail.Check {
	if err == nil {
		return mail.Check{Name: name, Status: "pass", Detail: "Endpoint authenticated over verified TLS."}
	}
	code := watchFailureCode(err)
	probeInterrupted := code == transport.CodeIMAPCanceled || code == transport.CodeIMAPTimeout || code == transport.CodeSMTPTimeout
	if doctorConfirmedIntegrity(err) || (!probeInterrupted && mail.ContextErrorCode(err) != "") {
		return linuxDoctorMirrorFailure(err, name, "live probe", "")
	}
	detail := "Check the configured endpoint and retry its live probe."
	switch code {
	case "account_credential_unlock_required":
		detail = "Unlock the configured keyring or vault and retry."
	case "account_credential_store_unavailable", "account_credential_missing":
		detail = "Restore access to the credential store or authorize this protocol again."
	case "oauth_refresh_uncertain", "oauth_reauthorization_required", "oauth_denied", "oauth_registration_unavailable":
		detail = "Review the OAuth registration and authorize the affected protocol again."
	case "oauth_refresh_deferred":
		detail = "The OAuth provider deferred authentication. Wait for its retry window before running another live probe."
	case "oauth_refresh_unsent":
		detail = "The refresh stopped before dispatch. Restore connectivity and retry with the saved grant."
	case "restore_quarantine":
		detail = statepaths.ErrRestoreAccount.Error()
		if errors.Is(err, statepaths.ErrRestoreMarker) {
			detail = statepaths.ErrRestoreMarker.Error()
		}
	case transport.CodeIMAPAuthFailed, transport.CodeSMTPAuthFailed:
		detail = "The endpoint rejected authorization. Check credential validity and protocol policy."
	case transport.CodeIMAPCanceled, "operation_canceled":
		detail = "The probe was canceled. Retry doctor to complete it."
	case transport.CodeIMAPTimeout, transport.CodeSMTPTimeout, "operation_timeout":
		detail = "The probe timed out. Check connectivity and retry."
		if errors.Is(err, context.Canceled) {
			detail = "The probe was canceled. Retry doctor to complete it."
		}
	case "invalid_argument":
		detail = "Use --unlock-fd with an account configured for a service vault."
	}
	if transport.IsTLSVerificationFailure(err) {
		detail = "Verify the endpoint hostname and system CA trust before retrying."
	}
	if storeMessage := linuxSecretServiceFailureMessage(err); storeMessage != "" {
		detail = storeMessage
	}
	return mail.Check{Name: name, Status: "fail", Code: code, Detail: detail}
}
