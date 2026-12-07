package cli

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

type linuxSetupOptions struct {
	requestedBackend string
	vault            *accounts.VaultSettings
	input            linuxCredentialInput
	interactive      bool
	replaceSMTP      bool
	rekeyVault       bool
	recoverVault     bool
}

type linuxSetupOutcome struct {
	profile     accounts.Account
	committed   bool
	retirement  error
	initialSync string
}

func configureLinuxAccount(ctx context.Context, paths statepaths.Paths, before accounts.Account,
	document linuxSetupDocument, options linuxSetupOptions) (_ linuxSetupOutcome, resultErr error) {
	shared := document.SharedCredential || options.input.shared != -1
	profile, err := linuxSetupProfile(document, before)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	requested := options.requestedBackend
	if options.vault != nil && (requested == "" || requested == "auto") {
		requested = string(accounts.CredentialVault)
	}
	profile.CredentialBackend, err = chooseLinuxSetupBackend(ctx, paths, before.CredentialBackend, requested, options.interactive)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	if profile.CredentialBackend == accounts.CredentialVault {
		profile.Vault = options.vault
		if profile.Vault == nil {
			profile.Vault = before.Vault
		}
		if profile.Vault == nil && before.CredentialBackend != accounts.CredentialVault {
			profile.Vault = &accounts.VaultSettings{Mode: accounts.VaultInteractive}
		}
	} else if options.vault != nil || options.input.unlock != -1 {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "vault settings and unlock descriptors require a vault backend"}
	}
	if profile.CredentialBackend == accounts.CredentialVault && options.input.unlock != -1 &&
		(profile.Vault == nil || profile.Vault.Mode == accounts.VaultInteractive) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "an unlock descriptor requires service vault mode"}
	}
	if (options.rekeyVault || options.recoverVault) &&
		(!before.Enabled || before.CredentialBackend != accounts.CredentialVault || profile.CredentialBackend != accounts.CredentialVault) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "vault rekey requires an existing vault account and a vault destination"}
	}
	if options.recoverVault && (options.rekeyVault || options.input.previousUnlock != -1) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "vault recovery accepts only the new vault's unlock input"}
	}
	profile, err = accounts.Normalize(profile)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	sameBackend := before.Enabled && sameLinuxCredentialBackend(before, profile) && !options.rekeyVault && !options.recoverVault
	if options.input.previousUnlock != -1 && (sameBackend || before.Vault == nil || before.Vault.Mode != accounts.VaultService) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "previous unlock input requires a separately opened existing service vault"}
	}
	installIdentity := !sameBackend && usesLinuxPassphraseVault(profile)
	rewrapIdentity := options.rekeyVault && installIdentity && before.Vault != nil && before.Vault.IdentityID != ""
	legs, err := planLinuxSetupLegs(&profile, before, options, shared, sameBackend || installIdentity)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	if options.interactive && !sameBackend {
		if _, err := fmt.Fprintf(os.Stderr, "Credential storage: %s\n", profile.CredentialBackend); err != nil {
			return linuxSetupOutcome{}, err
		}
	}
	var priorBackend, backend credentials.Store
	defer func() {
		resultErr = errors.Join(resultErr, closeLinuxCredentialBackend(priorBackend), closeLinuxCredentialBackend(backend))
	}()
	if !sameBackend && before.Enabled && before.CredentialBackend != "" && !options.recoverVault {
		if options.interactive && before.CredentialBackend == accounts.CredentialVault &&
			(before.Vault == nil || before.Vault.Mode == accounts.VaultInteractive) {
			if _, err := fmt.Fprintln(os.Stderr, "Unlock the previous vault:"); err != nil {
				return linuxSetupOutcome{}, err
			}
		}
		if options.rekeyVault && before.Vault != nil && before.Vault.IdentityID != "" {
			if !options.interactive {
				return linuxSetupOutcome{}, credentials.ErrUnlockRequired
			}
			priorBackend, err = openLinuxInteractiveVaultFromPrompt(ctx, paths, before)
		} else {
			priorBackend, err = openLinuxCredentialBackend(ctx, paths, before, options.input.previousUnlock, options.interactive, false)
		}
		if err != nil {
			return linuxSetupOutcome{}, err
		}
		if rewrapIdentity {
			return changeLinuxVaultPassphrase(ctx, paths, before, priorBackend)
		}
		if err := verifyLinuxSetupSource(ctx, priorBackend, before, options.interactive, true); err != nil {
			return linuxSetupOutcome{}, err
		}
	}
	needsPassword := slices.ContainsFunc(legs, func(leg linuxSetupLeg) bool { return leg.endpoint != nil && !leg.preserve })
	if !sameBackend || needsPassword || options.input.unlock != -1 || linuxCredentialRetirement(before, profile) != nil {
		backend, err = prepareLinuxCredentialBackend(ctx, paths, &profile, options.input.unlock, options.interactive, !sameBackend)
		if err != nil {
			return linuxSetupOutcome{}, err
		}
		if sameBackend {
			priorBackend = backend
			if usesLegacyLinuxPassphraseVault(before) {
				if err := verifyLinuxSetupSource(ctx, backend, before, options.interactive, false); err != nil {
					return linuxSetupOutcome{}, err
				}
			}
		}
	}
	writes, readiness, err := observeLinuxSetupLegs(ctx, profile, before, legs, sameBackend, options)
	profile.Readiness = readiness
	if err != nil {
		return linuxSetupOutcome{profile: profile}, err
	}
	if err := ctx.Err(); err != nil {
		return linuxSetupOutcome{}, err
	}
	saved, err := publishLinuxAccount(ctx, paths, before, profile, priorBackend, backend, writes, options.interactive)
	if saved.ID == "" {
		return linuxSetupOutcome{}, err
	}
	outcome := linuxSetupOutcome{profile: saved, committed: true}
	outcome.retirement = completeLinuxRetirement(ctx, paths, &outcome.profile, before.Revision, priorBackend, options.interactive)
	if before.IMAP == nil && saved.IMAP != nil && readiness != nil && readiness.IMAP.State == accounts.LegReady {
		outcome.initialSync = "pending"
		if outcome.retirement == nil && err == nil {
			outcome.initialSync = initialLinuxMirrorPreview(ctx, paths, saved, backend, options.interactive)
		}
	}
	return outcome, err
}

func chooseLinuxSetupBackend(ctx context.Context, paths statepaths.Paths, saved accounts.CredentialBackend,
	requested string, interactive bool) (backend accounts.CredentialBackend, resultErr error) {
	backend, err := credentials.ChooseBackend(ctx, saved, requested, credentials.NewSecretService(paths).Probe)
	if err != nil || backend != accounts.CredentialVault || saved != "" || requested == string(accounts.CredentialVault) {
		return backend, err
	}
	selectionRequired := &commandError{code: linuxVaultSelectionRequiredCode,
		message: "Secret Service is unavailable. Use the desktop keyring or explicitly choose the encrypted vault with accounts setup --credential-store vault."}
	if !interactive {
		return "", selectionRequired
	}
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", selectionRequired
	}
	defer func() { resultErr = errors.Join(resultErr, terminal.Close()) }()
	if _, err := fmt.Fprint(terminal, "Secret Service is unavailable. The local vault encrypts mail credentials and opens with a passphrase.\nUse the encrypted vault? [y/N] "); err != nil {
		return "", err
	}
	line, err := readProtectedLine(ctx, terminal)
	if err != nil {
		return "", err
	}
	if len(line) == 0 || line[len(line)-1] != '\n' || !linuxSetupYes(strings.TrimSpace(string(line)), false) {
		return "", selectionRequired
	}
	return backend, nil
}

func changeLinuxVaultPassphrase(ctx context.Context, paths statepaths.Paths, profile accounts.Account, backend credentials.Store) (linuxSetupOutcome, error) {
	vault, ok := backend.(*credentials.Vault)
	if !ok {
		return linuxSetupOutcome{}, credentials.ErrBinding
	}
	passphrase, err := readInteractiveVaultPassphrase(ctx, true)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	defer clear(passphrase)
	outcome := linuxSetupOutcome{profile: profile}
	err = accounts.NewStore(paths).WithProfileRevision(ctx, profile.ID, profile.Revision, func() error {
		err := vault.RewrapIdentity(ctx, passphrase)
		outcome.committed = err == nil
		return err
	})
	var uncertain *privatefile.PublicationError
	switch {
	case errors.Is(err, credentials.ErrConflict):
		return outcome, accounts.ErrProfileConflict
	case errors.As(err, &uncertain):
		return outcome, &commandError{code: "account_publication_unknown",
			message: "vault passphrase change requires verification. Try opening the vault with the new passphrase before retrying.", cause: err}
	default:
		return outcome, err
	}
}

func linuxSetupProfile(document linuxSetupDocument, before accounts.Account) (accounts.Account, error) {
	profile := accounts.Account{ID: before.ID, Revision: before.Revision, Enabled: true,
		DisplayName: document.DisplayName, PrimarySender: document.PrimarySender, SenderAliases: document.SenderAliases,
		MailboxPolicy: before.MailboxPolicy}
	if profile.DisplayName == "" {
		profile.DisplayName = profile.PrimarySender
	}
	if len(profile.SenderAliases) == 0 {
		profile.SenderAliases = []string{profile.PrimarySender}
	}
	if document.MailboxPolicy != nil {
		profile.MailboxPolicy = *document.MailboxPolicy
	}
	var err error
	if profile.ID == "" {
		profile.ID, err = mailref.NewUUID()
		if err != nil {
			return accounts.Account{}, err
		}
	}
	imapSlot, err := mailref.NewUUID()
	if err != nil {
		return accounts.Account{}, err
	}
	smtpSlot := imapSlot
	if document.IMAP != nil && document.SMTP != nil {
		smtpSlot, err = mailref.NewUUID()
		if err != nil {
			return accounts.Account{}, err
		}
	}
	profile.IMAP = linuxPasswordEndpoint(document.IMAP, profile.PrimarySender, "IMAP", imapSlot)
	profile.SMTP = linuxPasswordEndpoint(document.SMTP, profile.PrimarySender, "SMTP", smtpSlot)
	return accounts.Normalize(profile)
}

func linuxMailReadiness(ctx context.Context, profile accounts.Account, kind credentials.Protocol,
	endpoint *accounts.Endpoint, password string) accounts.LegReadiness {
	probe, cancel := context.WithTimeout(ctx, transport.TransferCommandBudget)
	defer cancel()
	var err error
	if kind == credentials.IMAP {
		client := imapclient.New()
		err = client.Probe(probe, transport.ImapConfig{
			Host: endpoint.Host, Port: endpoint.Port, Username: endpoint.Username, Password: password,
			ProfileID: profile.ID, ProfileRevision: profile.Revision + 1, RequireStartTLS: endpoint.TLSMode == accounts.TLSStart,
		})
		err = errors.Join(err, client.Close())
	} else {
		err = smtpclient.New().Probe(probe, transport.SubmitConfig{
			Host: endpoint.Host, Port: endpoint.Port, Username: endpoint.Username, Password: password,
			ImplicitTLS: endpoint.TLSMode == accounts.TLSImplicit,
		})
	}
	return linuxTransportReadiness(err)
}

func linuxTransportReadiness(err error) accounts.LegReadiness {
	observedAt := time.Now().UTC()
	if err == nil {
		return accounts.LegReadiness{State: accounts.LegReady, ObservedAt: observedAt}
	}
	code := transport.ErrorCode(err)
	switch code {
	case transport.CodeIMAPAuthFailed, transport.CodeSMTPAuthFailed:
		var reply *textproto.Error
		if errors.As(err, &reply) && (reply.Code == 534 || reply.Code == 538 || strings.HasPrefix(reply.Msg, "5.7.139 ")) {
			return accounts.LegReadiness{State: accounts.LegPolicyDenied, Code: code, ObservedAt: observedAt}
		}
		return accounts.LegReadiness{State: accounts.LegAuthRequired, Code: code, ObservedAt: observedAt}
	case "":
		code = string(accounts.LegUnavailable)
	}
	return accounts.LegReadiness{State: accounts.LegUnavailable, Code: code, ObservedAt: observedAt}
}
