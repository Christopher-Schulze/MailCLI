package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func runPlatformSendSetup(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "send.setup"
	flags, options := newSendSetupFlags(stderr)
	flags.Lookup("credential-account").Usage = "provider login name for this sender"
	var secretInput linuxCredentialInput
	secretInput.imap, secretInput.smtp, secretInput.previousUnlock = -1, -1, -1
	flags.IntVar(&secretInput.shared, "credential-fd", -1, "dedicated descriptor containing the provider password")
	flags.IntVar(&secretInput.unlock, "unlock-fd", -1, "dedicated descriptor containing the service vault identity")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	sender := strings.TrimSpace(*options.from)
	username := strings.TrimSpace(*options.credentialAccount)
	explicit := *options.smtpHost != "" || *options.smtpPort != 0 || *options.imapHost != "" || *options.imapPort != 0
	if sender == "" || (explicit && *options.accountRef == "") ||
		(username != "" && !strings.EqualFold(sender, username) && *options.accountRef == "") ||
		!validLinuxSetupEndpointPair(*options.smtpHost, *options.smtpPort) || !validLinuxSetupEndpointPair(*options.imapHost, *options.imapPort) ||
		(*options.remove && (explicit || username != "" || secretInput.shared != -1)) {
		return failCommand(command, *options.jsonOutput, &commandError{code: "invalid_argument", message: "send setup requires --from, complete endpoint pairs with an explicit --account, and a standalone --remove"}, stdout, stderr)
	}
	if err := secretInput.validate(); err != nil {
		return failCommand(command, *options.jsonOutput, err, stdout, stderr)
	}
	if err := secretInput.capture(ctx); err != nil {
		return failCommand(command, *options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	paths, before, err := loadLinuxSelectedAccount(ctx, *options.accountRef, 0)
	var catalog *accounts.Catalog
	if err == nil && *options.accountRef == "" {
		catalog = &accounts.Catalog{}
		*catalog, err = accounts.NewStore(paths).Load(ctx)
		if err == nil {
			before, err = catalog.ResolveSender(sender, "")
			if errors.Is(err, accounts.ErrProfileNotFound) && !*options.remove {
				err = nil
			}
		}
	}
	if err != nil {
		return failCommand(command, *options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if before.ID != "" && !slices.ContainsFunc(before.SenderAliases, func(alias string) bool { return strings.EqualFold(alias, sender) }) {
		return failCommand(command, *options.jsonOutput, &commandError{code: "invalid_argument", message: "the account does not own this sender alias"}, stdout, stderr)
	}
	if !*options.remove {
		// The sender lookup already loaded the catalog; check it in place.
		var capacityErr error
		if catalog != nil && before.ID == "" {
			capacityErr = catalog.CheckNewAccountCapacity()
		} else {
			capacityErr = checkLinuxAccountCapacity(ctx, paths, before)
		}
		if capacityErr != nil {
			return failCommand(command, *options.jsonOutput, linuxAccountFailure(capacityErr), stdout, stderr)
		}
	}
	interactive := !*options.jsonOutput
	if *options.remove {
		outcome, err := forgetLinuxSMTPCredential(ctx, paths, before, secretInput.unlock, interactive)
		return writeLinuxAccountChange(command, "credential_removed", *options.jsonOutput, outcome, err, stdout, stderr)
	}
	document, err := linuxSendSetupDocument(ctx, before, sender)
	if err != nil {
		return failCommand(command, *options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if *options.smtpHost != "" {
		mode := accounts.TLSStart
		if *options.smtpPort == 465 {
			mode = accounts.TLSImplicit
		}
		document.SMTP = &linuxSetupEndpoint{Host: *options.smtpHost, Port: *options.smtpPort, TLSMode: mode}
	}
	if *options.imapHost != "" {
		mode := accounts.TLSImplicit
		if *options.imapPort == 143 {
			mode = accounts.TLSStart
		}
		document.IMAP = &linuxSetupEndpoint{Host: *options.imapHost, Port: *options.imapPort, TLSMode: mode}
	}
	if document.SMTP == nil {
		return failCommand(command, *options.jsonOutput, &commandError{code: "invalid_argument", message: "configure an SMTP endpoint with accounts setup or an explicit endpoint pair"}, stdout, stderr)
	}
	if username != "" {
		document.SMTP.Username = username
		if before.ID == "" && document.IMAP != nil && document.SharedCredential {
			document.IMAP.Username = username
		}
	}
	if before.ID != "" && document.IMAP != nil {
		secretInput.smtp, secretInput.shared = secretInput.shared, -1
	}
	outcome, err := configureLinuxAccount(ctx, paths, before, document, linuxSetupOptions{
		input: secretInput, interactive: interactive, replaceSMTP: true,
	})
	return writeLinuxAccountChange(command, "configured", *options.jsonOutput, outcome, err, stdout, stderr)
}

func validLinuxSetupEndpointPair(host string, port int) bool {
	return (host == "" && port == 0) || (strings.TrimSpace(host) != "" && port >= 1 && port <= 65535)
}

func linuxSendSetupDocument(ctx context.Context, before accounts.Account, sender string) (linuxSetupDocument, error) {
	if before.ID != "" {
		return loadLinuxSetupDocument(ctx, "", before)
	}
	smtpHost, smtpPort, imapHost, imapPort, err := transport.ProviderHosts(sender)
	if err != nil {
		return linuxSetupDocument{}, err
	}
	return linuxSetupDocument{SchemaVersion: 1, PrimarySender: sender, SharedCredential: true,
		IMAP: &linuxSetupEndpoint{Host: imapHost, Port: imapPort, TLSMode: accounts.TLSImplicit},
		SMTP: &linuxSetupEndpoint{Host: smtpHost, Port: smtpPort, TLSMode: accounts.TLSStart}}, nil
}

func forgetLinuxSMTPCredential(ctx context.Context, paths statepaths.Paths, before accounts.Account, unlock int,
	interactive bool) (_ linuxSetupOutcome, resultErr error) {
	if before.ID == "" || !before.Enabled || before.SMTP == nil {
		return linuxSetupOutcome{}, accounts.ErrProfileNotFound
	}
	backend, err := openLinuxCredentialBackend(ctx, paths, before, unlock, interactive, false)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, closeLinuxCredentialBackend(backend)) }()
	if usesLegacyLinuxPassphraseVault(before) {
		if err := verifyLinuxSetupSource(ctx, backend, before, interactive, false); err != nil {
			return linuxSetupOutcome{}, err
		}
	}
	candidate := before
	newSMTP, err := mailref.NewUUID()
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	smtp := *before.SMTP
	smtp.CredentialID = newSMTP
	candidate.SMTP = &smtp
	observed := time.Now().UTC()
	readiness := accounts.Readiness{ObservedAt: observed, IMAP: unobservedLinuxLeg(candidate.IMAP)}
	if before.Readiness != nil {
		readiness.IMAP = before.Readiness.IMAP
	}
	readiness.SMTP = accounts.LegReadiness{State: accounts.LegAuthRequired, Code: "account_credential_missing", ObservedAt: observed}
	candidate.Readiness = &readiness
	var writes []linuxCredentialWrite
	if linuxProfileSharesCredential(before) {
		// The old payload authorizes both legs. Move the retained value to an
		// IMAP-only slot before removing SMTP's reference to that payload.
		imap := *before.IMAP
		imap.CredentialID, err = mailref.NewUUID()
		if err != nil {
			return linuxSetupOutcome{}, err
		}
		candidate.IMAP = &imap
		slot, err := credentials.SlotFor(candidate, credentials.IMAP)
		if err != nil {
			return linuxSetupOutcome{}, err
		}
		writes = []linuxCredentialWrite{{slot: slot, copyFrom: credentials.IMAP}}
	}
	saved, err := publishLinuxAccount(ctx, paths, before, candidate, backend, backend, writes, interactive)
	if saved.ID == "" {
		return linuxSetupOutcome{}, err
	}
	outcome := linuxSetupOutcome{profile: saved, committed: true}
	outcome.retirement = completeLinuxRetirement(ctx, paths, &outcome.profile, before.Revision, backend, interactive)
	return outcome, err
}
