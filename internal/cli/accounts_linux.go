package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	"strconv"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

const (
	linuxCredentialUnlockRequiredCode     = "account_credential_unlock_required"
	linuxCredentialStoreUnavailableCode   = "account_credential_store_unavailable"
	linuxCredentialPublicationUnknownCode = "account_credential_publication_unknown"
)

func platformAccountHandler(commandID string) commandRunner {
	switch commandID {
	case "accounts.setup":
		return runPlatformAccountsSetup
	case "accounts.authorize":
		return runPlatformAccountsAuthorize
	case "accounts.remove":
		return runPlatformAccountsRemove
	case "vault.unlock":
		return runLinuxVaultUnlock
	case "vault.lock":
		return runLinuxVaultLock
	case "vault.generate-service-key":
		return runLinuxVaultGenerateServiceKey
	default:
		return nil
	}
}

func platformAccountCatalog(ctx context.Context, _ *mail.Service) (mail.AccountCatalog, error) {
	paths, err := statepaths.Default()
	if err != nil {
		return mail.AccountCatalog{}, linuxAccountFailure(err)
	}
	profiles, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return mail.AccountCatalog{}, linuxAccountFailure(err)
	}
	listing, err := mail.LinuxAccountCatalog(profiles)
	if err != nil {
		return mail.AccountCatalog{}, linuxAccountFailure(err)
	}
	return listing, nil
}

func runPlatformAccountsSetup(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "accounts.setup"
	flags := newFlagSet("accounts setup", stderr)
	input := flags.String("input", "", "versioned nonsecret setup JSON file or - for stdin")
	var discover trackedStringFlag
	flags.Var(&discover, "discover", "preview provider settings for an email address without authenticating")
	providerLookup := flags.String("provider-lookup", "", "optional third-party discovery for --discover (thunderbird)")
	accountRef := flags.String("account", "", "existing account ref")
	expected := flags.Uint64("expected-revision", 0, "expected revision for an existing account")
	smtpOnly := flags.Bool("smtp-only", false, "configure or replace only the selected account's SMTP password and endpoint")
	removeSMTP := flags.Bool("remove-smtp", false, "remove only the selected account's SMTP endpoint and credential")
	backend := flags.String("credential-store", "auto", "credential backend (auto, secret-service, vault)")
	mode := flags.String("vault-mode", "", "vault mode (interactive or service)")
	recipient := flags.String("vault-recipient", "", "public age recipient for a service vault")
	credentialName := flags.String("vault-credential", "", "supervisor credential name for a service vault")
	rekey := flags.Bool("rekey-vault", false, "stage new vault encryption before switching the existing profile")
	recoverVault := flags.Bool("recover-vault", false, "replace an unavailable vault with newly authenticated credentials")
	var retire trackedStringFlag
	flags.Var(&retire, "retire-credentials", "retry cleanup for the specified previous account revision")
	var resume, confirmed bool
	if linuxMirrorAvailable {
		flags.BoolVar(&resume, "resume-restored", false, "revalidate and resume one quarantined restored profile")
		flags.BoolVar(&confirmed, "confirm", false, "confirm resuming the selected restored profile")
	}
	jsonOutput := flags.Bool("json", false, "emit JSON without prompting")
	secretInput := linuxSetupCredentialFlags(flags)
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if explicitZeroRevision(flags) {
		return failCommand(command, *jsonOutput, explicitZeroRevisionError(), stdout, stderr)
	}
	options := linuxSetupOptions{requestedBackend: *backend, input: *secretInput, interactive: !*jsonOutput, rekeyVault: *rekey, recoverVault: *recoverVault}
	if *mode != "" || *recipient != "" || *credentialName != "" {
		options.vault = &accounts.VaultSettings{Mode: accounts.VaultMode(*mode), Recipient: *recipient, CredentialName: *credentialName}
	}
	if err := secretInput.validate(); err != nil {
		return failCommand(command, *jsonOutput, err, stdout, stderr)
	}
	selectedBackend := accounts.CredentialBackend(*backend)
	if *backend != "auto" && selectedBackend != accounts.CredentialSecretService && selectedBackend != accounts.CredentialVault {
		return failCommand(command, *jsonOutput, &commandError{code: "invalid_argument", message: "unsupported credential-store selection"}, stdout, stderr)
	}
	hasPassword := secretInput.shared != -1 || secretInput.imap != -1 || secretInput.smtp != -1
	if discover.set || *providerLookup != "" {
		if !discover.set || *input != "" || *accountRef != "" || *expected != 0 || *backend != "auto" || options.vault != nil ||
			*smtpOnly || *removeSMTP || *rekey || *recoverVault || retire.set || resume || confirmed || hasPassword ||
			secretInput.unlock != -1 || secretInput.previousUnlock != -1 {
			return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "--discover accepts only the email address, optional --provider-lookup thunderbird and --json"}, stdout, stderr)
		}
		return reportLinuxDiscovery(ctx, discover.value, *providerLookup, *jsonOutput, stdout, stderr)
	}
	if *smtpOnly || *removeSMTP {
		if (*smtpOnly && *removeSMTP) || *accountRef == "" || *expected == 0 || *backend != "auto" || options.vault != nil ||
			*rekey || *recoverVault || retire.set || resume || confirmed || secretInput.previousUnlock != -1 ||
			secretInput.shared != -1 || secretInput.imap != -1 || (*removeSMTP && (*input != "" || hasPassword)) {
			return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "an SMTP-only operation requires --account and --expected-revision; only --smtp-only accepts endpoint input and --smtp-credential-fd"}, stdout, stderr)
		}
	}
	if resume || confirmed {
		if !resume || *accountRef == "" || *input != "" || *backend != "auto" || options.vault != nil || *rekey || *recoverVault || retire.set ||
			secretInput.shared != -1 || secretInput.imap != -1 || secretInput.smtp != -1 || secretInput.previousUnlock != -1 {
			return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "--resume-restored requires --confirm and --account; configure replacement credentials separately"}, stdout, stderr)
		}
		if !confirmed {
			return failCommand(command, *jsonOutput, confirmationRequired("resuming a restored profile"), stdout, stderr)
		}
		if err := secretInput.capture(ctx); err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
		paths, profile, err := loadLinuxSelectedAccount(ctx, *accountRef, *expected)
		if err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
		outcome, err := platformResumeRestoredAccount(ctx, paths, profile, secretInput.unlock, options.interactive)
		return writeLinuxAccountChange(command, "restored_resumed", *jsonOutput, outcome, err, stdout, stderr)
	}
	if (*accountRef == "") != (*expected == 0) {
		return failCommand(command, *jsonOutput, &commandError{code: "invalid_argument", message: "existing account setup requires both --account and --expected-revision"}, stdout, stderr)
	}
	if *rekey && (*input != "" || hasPassword || *recoverVault) {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "--rekey-vault changes only the vault unlock settings", Flag: "--rekey-vault"}, stdout, stderr)
	}
	var retireRevision uint64
	if retire.set {
		var err error
		retireRevision, err = strconv.ParseUint(retire.value, 10, 64)
		if err != nil || retireRevision == 0 || retireRevision >= *expected || *accountRef == "" || *input != "" ||
			*backend != "auto" || options.vault != nil || *rekey || *recoverVault || hasPassword || secretInput.previousUnlock != -1 {
			return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "credential retirement requires an earlier revision, --account and --expected-revision, and accepts only the old vault unlock input"}, stdout, stderr)
		}
	}
	if err := secretInput.capture(ctx); err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	paths, before, err := loadLinuxSelectedAccount(ctx, *accountRef, *expected)
	if err == nil {
		err = checkLinuxAccountCapacity(ctx, paths, before)
	}
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if retire.set {
		outcome := linuxSetupOutcome{profile: before, committed: true}
		outcome.retirement = retryLinuxCredentialRetirement(ctx, paths, &outcome.profile, retireRevision, secretInput.unlock, options.interactive)
		if outcome.retirement != nil {
			return writeLinuxAccountChange(command, "retirement_pending", *jsonOutput, outcome, nil, stdout, stderr)
		}
		return writeLinuxAccountChange(command, "credentials_retired", *jsonOutput, outcome, nil, stdout, stderr)
	}
	var document linuxSetupDocument
	switch {
	case *smtpOnly || *removeSMTP:
		document, err = scopedLinuxSMTPSetup(ctx, *input, before, *removeSMTP)
	case *input == "" && before.ID == "" && options.interactive:
		document, err = promptLinuxSetup(ctx, stderr)
		if choice, ok := errors.AsType[*linuxOAuthSetupChoice](err); ok {
			return continueLinuxOAuthSetup(ctx, command, paths, before, choice, options, stdout, stderr)
		}
	default:
		document, err = loadLinuxSetupDocument(ctx, *input, before)
	}
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	options.replaceSMTP = *smtpOnly
	if *smtpOnly && options.interactive {
		endpoint := linuxPasswordEndpoint(document.SMTP, document.PrimarySender, "SMTP", "")
		endpoint.Host, err = accounts.NormalizeEndpointHost(endpoint.Host)
		if err != nil || (endpoint.TLSMode != accounts.TLSImplicit && endpoint.TLSMode != accounts.TLSStart) {
			return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "provide a valid SMTP host and verified TLS mode"}, stdout, stderr)
		}
		if err := writeLinuxDiscovery(stderr, providerDiscoveryResult{
			Source: "explicit", AuthMethod: accounts.AuthPassword, SMTP: linuxEndpointInput(endpoint),
		}); err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
	}
	outcome, err := configureLinuxAccount(ctx, paths, before, document, options)
	state := "configured"
	if options.rekeyVault {
		state = "vault_rekeyed"
	} else if *removeSMTP {
		state = "smtp_removed"
	}
	return writeLinuxAccountChange(command, state, *jsonOutput, outcome, err, stdout, stderr)
}

// continueLinuxOAuthSetup completes an accepted OAuth offer of interactive
// setup with the authorization flow for the discovered provider and legs.
func continueLinuxOAuthSetup(ctx context.Context, command string, paths statepaths.Paths, before accounts.Account,
	choice *linuxOAuthSetupChoice, options linuxSetupOptions, stdout, stderr io.Writer) int {
	secrets := options.input
	if secrets.shared != -1 || secrets.imap != -1 || secrets.smtp != -1 || secrets.previousUnlock != -1 || options.rekeyVault || options.recoverVault {
		return failCommand(command, false, &mail.ValidationError{Message: "OAuth setup accepts no provider password descriptor, --previous-unlock-fd, --rekey-vault or --recover-vault"}, stdout, stderr)
	}
	authorize := linuxOAuthOptions{address: choice.address, provider: choice.provider, protocol: choice.protocol,
		backend: options.requestedBackend, unlock: secrets.unlock, imap: choice.imap, smtp: choice.smtp}
	if options.vault != nil {
		authorize.vault = *options.vault
	}
	return linuxSetupAuthorize(ctx, command, paths, before, authorize, stdout, stderr)
}

func linuxSetupCredentialFlags(flags *flag.FlagSet) *linuxCredentialInput {
	input := &linuxCredentialInput{}
	flags.IntVar(&input.shared, "credential-fd", -1, "dedicated descriptor containing the provider password")
	flags.IntVar(&input.imap, "imap-credential-fd", -1, "dedicated descriptor containing the IMAP password")
	flags.IntVar(&input.smtp, "smtp-credential-fd", -1, "dedicated descriptor containing the SMTP password")
	flags.IntVar(&input.unlock, "unlock-fd", -1, "dedicated descriptor containing the service vault identity")
	flags.IntVar(&input.previousUnlock, "previous-unlock-fd", -1, "separate identity descriptor for the old service vault")
	return input
}

func loadLinuxSelectedAccount(ctx context.Context, accountRef string, expected uint64) (statepaths.Paths, accounts.Account, error) {
	var profile accounts.Account
	paths, err := statepaths.Default()
	if err != nil || accountRef == "" {
		return paths, profile, err
	}
	account, err := mailref.DecodeAccount(accountRef)
	if err != nil {
		return paths, profile, &commandError{code: "invalid_argument", message: "supply a valid account ref from accounts list"}
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return paths, profile, err
	}
	profile, err = catalog.Find(account.AccountID)
	if err == nil && expected != 0 && profile.Revision != expected {
		return paths, accounts.Account{}, accounts.ErrProfileConflict
	}
	return paths, profile, err
}

// checkLinuxAccountCapacity refuses a new profile on a full catalog before
// any discovery, OAuth or credential work; publication checks again.
func checkLinuxAccountCapacity(ctx context.Context, paths statepaths.Paths, before accounts.Account) error {
	if before.ID != "" {
		return nil
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return err
	}
	return catalog.CheckNewAccountCapacity()
}

// explicitZeroRevision reports an explicitly supplied --expected-revision 0.
// The schemas require at least 1, and the parsed 0 would otherwise read as an
// omitted flag and skip the concurrent-change check.
func explicitZeroRevision(flags *flag.FlagSet) bool {
	zero := false
	flags.Visit(func(option *flag.Flag) {
		zero = zero || (option.Name == "expected-revision" && option.Value.String() == "0")
	})
	return zero
}

func explicitZeroRevisionError() error {
	return &commandError{code: "invalid_argument", message: "--expected-revision must be at least 1", flag: "--expected-revision"}
}

func runPlatformAccountsRemove(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "accounts.remove"
	flags := newFlagSet("accounts remove", stderr)
	ref := flags.String("account", "", "exact account ref")
	expected := flags.Uint64("expected-revision", 0, "expected profile revision")
	confirm := flags.Bool("confirm", false, "confirm disabling this account")
	unlock := flags.Int("unlock-fd", -1, "dedicated descriptor containing the service vault identity")
	jsonOutput := flags.Bool("json", false, "emit JSON without prompting")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if explicitZeroRevision(flags) {
		return failCommand(command, *jsonOutput, explicitZeroRevisionError(), stdout, stderr)
	}
	if *ref == "" || (*unlock != -1 && *unlock < 3) {
		return failCommand(command, *jsonOutput, &commandError{code: "invalid_argument", message: "account removal requires --account and --confirm and a valid unlock descriptor when supplied"}, stdout, stderr)
	}
	if !*confirm {
		return failCommand(command, *jsonOutput, confirmationRequired("account removal"), stdout, stderr)
	}
	if err := captureLinuxCredentialInputs(ctx, *unlock); err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	paths, before, err := loadLinuxSelectedAccount(ctx, *ref, *expected)
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	// The descriptor can only open the credentials of the profile whose
	// retirement this run performs; reject it before the profile changes.
	retired := before
	if !before.Enabled {
		if index := linuxRetirementIndex(before, before.Revision-1); index >= 0 {
			retired = before.CredentialRetirements[index].PreviousProfile(before)
		}
	}
	if *unlock != -1 && !linuxServiceVaultAccount(retired) {
		return failCommand(command, *jsonOutput, &commandError{code: "invalid_argument", message: "--unlock-fd requires a service vault account", flag: "--unlock-fd"}, stdout, stderr)
	}
	disabled := before
	var publicationErr error
	retireRevision := before.Revision - 1
	if before.Enabled {
		disabled.Enabled, disabled.Readiness = false, nil
		disabled, publicationErr = publishLinuxAccount(ctx, paths, before, disabled, nil, nil, nil, false)
		if disabled.ID == "" {
			return writeLinuxAccountChange(command, "disabled", *jsonOutput, linuxSetupOutcome{}, publicationErr, stdout, stderr)
		}
		retireRevision = before.Revision
	}
	outcome := linuxSetupOutcome{profile: disabled, committed: true}
	if !before.Enabled && len(before.CredentialRetirements) == 0 && before.CredentialBackend != "" &&
		(before.Vault == nil || before.Vault.IdentityID == "") {
		// Older installations may have declined or lost the cleanup after
		// disabling the account, before the catalog carried retirement records.
		backend, err := openLinuxCredentialBackend(ctx, paths, before, *unlock, !*jsonOutput, false)
		outcome.retirement = err
		if err == nil {
			before.Enabled = true
			outcome.retirement = errors.Join(retireLinuxCredentialSlots(ctx, backend, before, !*jsonOutput),
				closeLinuxCredentialBackend(backend))
		}
	} else {
		outcome.retirement = retryLinuxCredentialRetirement(ctx, paths, &outcome.profile, retireRevision, *unlock, !*jsonOutput)
	}
	return writeLinuxAccountChange(command, "disabled", *jsonOutput, outcome, publicationErr, stdout, stderr)
}

func retryLinuxCredentialRetirement(ctx context.Context, paths statepaths.Paths, profile *accounts.Account,
	revision uint64, unlock int, interactive bool) error {
	index := linuxRetirementIndex(*profile, revision)
	if index < 0 {
		return nil
	}
	previous := profile.CredentialRetirements[index].PreviousProfile(*profile)
	exists, err := linuxRetirementHasData(ctx, paths, previous)
	if err != nil {
		return err
	}
	if !exists {
		return completeLinuxRetirement(ctx, paths, profile, revision, nil, interactive)
	}
	if unlock != -1 && !linuxServiceVaultAccount(previous) {
		return credentials.ErrUnsafeUnlockSource
	}
	backend, err := openLinuxCredentialBackend(ctx, paths, previous, unlock, interactive, false)
	if err != nil {
		return err
	}
	return errors.Join(completeLinuxRetirement(ctx, paths, profile, revision, backend, interactive),
		closeLinuxCredentialBackend(backend))
}

func writeLinuxAccountChange(command, state string, jsonOutput bool, outcome linuxSetupOutcome, err error, stdout, stderr io.Writer) int {
	result := accountChangeResult{State: state, Committed: &outcome.committed, Readiness: outcome.profile.Readiness,
		CredentialBackend: outcome.profile.CredentialBackend, RetirementRevisions: outcome.profile.RetirementRevisions()}
	result.RetirementPending = len(result.RetirementRevisions) != 0 || outcome.retirement != nil
	if !outcome.committed {
		result.State = "uncommitted"
	}
	if errorCode(err) == "account_publication_unknown" {
		result.State, result.Committed = "publication_unknown", nil
	}
	if outcome.committed {
		ref, encodeErr := mailref.EncodeAccount(outcome.profile.ID)
		if encodeErr != nil {
			return failCommand(command, jsonOutput, linuxAccountFailure(encodeErr), stdout, stderr)
		}
		result.Ref, result.Revision = ref, outcome.profile.Revision
		result.InitialSync = outcome.initialSync
	}
	data := responseData{AccountChange: &result}
	if command == "send.setup" && outcome.committed {
		action := "stored"
		if state == "credential_removed" {
			action = "removed"
		}
		data.SendSetup = &sendSetupResult{Account: outcome.profile.PrimarySender, AccountRef: result.Ref, Action: action}
		if outcome.profile.SMTP != nil {
			data.SendSetup.CredentialAccount = outcome.profile.SMTP.Username
		}
	}
	if !jsonOutput && outcome.committed && (err != nil || outcome.retirement != nil) {
		writeFormat(stderr, "Account %s committed at revision %d.\n", result.Ref, result.Revision)
		if len(result.RetirementRevisions) != 0 {
			writeFormat(stderr, "Credential retirement pending for revisions %v.\n", result.RetirementRevisions)
		}
	}
	if err != nil {
		return failCommandWithData(command, jsonOutput, data, linuxAccountFailure(err), stdout, stderr)
	}
	if outcome.retirement != nil {
		message := "account change committed. Retry only credential retirement using accounts setup --retire-credentials and the saved revisions"
		if len(result.RetirementRevisions) == 0 {
			message = "account is disabled and cleanup is pending. Retry accounts remove with the saved credential store unlocked"
		}
		return failCommandWithData(command, jsonOutput, data, &commandError{code: "account_credential_retirement_pending",
			message: message}, stdout, stderr)
	}
	if jsonOutput {
		return writeSuccess(stdout, command, data)
	}
	writeFormat(stdout, "%s\t%s\trevision %d\n", result.Ref, result.State, result.Revision)
	if result.CredentialBackend != "" {
		writeFormat(stdout, "Credential storage: %s\n", result.CredentialBackend)
	}
	if result.Readiness != nil {
		writeFormat(stdout, "IMAP: %s\nSMTP: %s\n", result.Readiness.IMAP.State, result.Readiness.SMTP.State)
	}
	switch result.InitialSync {
	case "pending":
		writeLine(stdout, "Initial sync pending.")
	case "previewed":
		writeLine(stdout, "Recent inbox headers are available. Run sync to continue.")
	}
	return 0
}

func linuxAccountFailure(cause error) error {
	if commandFailure, ok := errors.AsType[*commandError](cause); ok {
		return commandFailure
	}
	if limit, ok := errors.AsType[*accounts.AccountLimitError](cause); ok {
		return &commandError{code: accountLimitReachedCode, message: limit.Error() +
			"; reconfigure a disabled profile with accounts setup --account REF --expected-revision N instead", cause: cause}
	}
	if oauthFailure, ok := errors.AsType[*mailoauth.Error](cause); ok {
		return &commandError{code: oauthFailure.Code, message: oauthFailure.Message, cause: oauthFailure}
	}
	for _, restoreErr := range []error{statepaths.ErrRestoreMarker, statepaths.ErrRestoreAccount} {
		if errors.Is(cause, restoreErr) {
			return &commandError{code: "restore_quarantine", message: restoreErr.Error(), cause: cause}
		}
	}
	var publication *privatefile.PublicationError
	secretServiceMessage := linuxSecretServiceFailureMessage(cause)
	result := &commandError{code: "account_configuration_failed", message: "account configuration could not be read or saved", cause: cause}
	switch {
	case errors.As(cause, &publication):
		result.code, result.message = linuxCredentialPublicationUnknownCode, "credential publication requires inspection before retrying account setup"
	case errors.Is(cause, accounts.ErrProfileNotFound):
		result.code, result.message = "account_not_found", "account ref does not exist in this installation"
	case errors.Is(cause, accounts.ErrProfileConflict):
		result.code, result.message = "account_binding_changed", "account revision changed; run accounts list and retry against the current revision"
	case errors.Is(cause, accounts.ErrAmbiguousSender):
		result.code, result.message = "account_binding_ambiguous", "several accounts own this sender; pass --account"
	case errors.Is(cause, accounts.ErrInvalidProfile), errors.Is(cause, credentials.ErrUnsafeUnlockSource), errors.Is(cause, credentials.ErrInvalidRecord):
		result.code, result.message = "invalid_argument", "invalid account profile or protected input"
	case errors.Is(cause, credentials.ErrUnlockRequired), errors.Is(cause, credentials.ErrVaultAuthentication), errors.Is(cause, credentials.ErrLocked), errors.Is(cause, credentials.ErrPromptDismissed):
		result.code, result.message = linuxCredentialUnlockRequiredCode, "unlock the configured account credential store and retry"
	case errors.Is(cause, credentials.ErrVaultKeyringUnavailable):
		return &commandError{code: "vault_keyring_unavailable", message: "the requested Linux vault keyring scope is unavailable. Use a private login session, the terminal passphrase, or a service vault.", cause: cause}
	case errors.Is(cause, credentials.ErrNotFound):
		result.code, result.message = "account_credential_missing", "provide the required provider password through a dedicated descriptor or a terminal"
	case secretServiceMessage != "":
		result.code, result.message = linuxCredentialStoreUnavailableCode, secretServiceMessage
	case errorCode(cause) == transport.CodeUnsupportedProvider:
		result.code, result.message = transport.CodeUnsupportedProvider, "configure verified manual endpoints with accounts setup for this email domain"
	case errors.Is(cause, context.Canceled), errors.Is(cause, context.DeadlineExceeded):
		result.code = mail.ContextErrorCode(cause)
		result.message = "account operation was canceled"
		if result.code == "operation_timeout" {
			result.message = "account operation exceeded its deadline"
		}
	case strings.HasPrefix(errorCode(cause), "invalid_"):
		result.code, result.message = "invalid_argument", "invalid account configuration"
	}
	return result
}

func linuxSecretServiceFailureMessage(err error) string {
	switch {
	case errors.Is(err, credentials.ErrSessionBusMissing):
		return "No local user session bus is available. Run in the desktop session or configure a service vault."
	case errors.Is(err, credentials.ErrUntrustedBus):
		return "The local session bus address or owner could not be trusted. Check the current desktop session."
	case errors.Is(err, credentials.ErrSecretServiceInactive):
		return "The local session bus is available. Start its Secret Service provider or configure a service vault."
	case errors.Is(err, credentials.ErrKeyringUnavailable):
		return "Secret Service has no default collection. Select one in the desktop keyring."
	case errors.Is(err, credentials.ErrKeyringDenied):
		return "Secret Service denied access. Check the desktop keyring's access policy."
	case errors.Is(err, credentials.ErrServiceOwnerChange):
		return "The Secret Service provider changed during access. Retry in the current desktop session."
	case errors.Is(err, credentials.ErrSessionEncryption):
		return "The active Secret Service provider could not establish an encrypted session."
	case errors.Is(err, credentials.ErrServiceConnection):
		return "The local session bus or Secret Service provider could not complete the request."
	case errors.Is(err, credentials.ErrServiceUnavailable):
		return "The selected credential store is unavailable in this session."
	}
	return ""
}
