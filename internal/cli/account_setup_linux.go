package cli

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"os"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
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
}

type linuxSetupOutcome struct {
	profile     accounts.Account
	committed   bool
	retirement  error
	initialSync string
}

func configureLinuxAccount(ctx context.Context, paths statepaths.Paths, before accounts.Account,
	document linuxSetupDocument, options linuxSetupOptions) (linuxSetupOutcome, error) {
	profile, err := linuxSetupProfile(document, before, options.input.shared != -1)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	if (options.input.imap != -1 && profile.IMAP == nil) || (options.input.smtp != -1 && profile.SMTP == nil) ||
		(linuxProfileSharesCredential(profile) && (options.input.imap != -1 || options.input.smtp != -1)) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "credential descriptor selection must match the configured protocol legs"}
	}
	requested := options.requestedBackend
	if options.vault != nil && (requested == "" || requested == "auto") {
		requested = string(accounts.CredentialVault)
	}
	profile.CredentialBackend, err = credentials.ChooseBackend(ctx, before.CredentialBackend, requested, credentials.NewSecretService(paths).Probe)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	if profile.CredentialBackend == accounts.CredentialVault {
		profile.Vault = options.vault
		if profile.Vault == nil {
			profile.Vault = before.Vault
		}
		if profile.Vault == nil {
			profile.Vault = &accounts.VaultSettings{Mode: accounts.VaultInteractive}
		}
	} else if options.vault != nil || options.input.unlock != -1 {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "vault settings and unlock descriptors require a vault backend"}
	}
	if profile.Vault != nil && profile.Vault.Mode == accounts.VaultInteractive && options.input.unlock != -1 {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "an unlock descriptor requires service vault mode"}
	}
	if options.rekeyVault && (before.CredentialBackend != accounts.CredentialVault || profile.CredentialBackend != accounts.CredentialVault) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "vault rekey requires an existing vault account and a vault destination"}
	}
	profile, err = accounts.Normalize(profile)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	sameBackend := sameLinuxCredentialBackend(before, profile) && !options.rekeyVault
	if options.input.previousUnlock != -1 && (sameBackend || before.Vault == nil || before.Vault.Mode != accounts.VaultService) {
		return linuxSetupOutcome{}, &commandError{code: "invalid_argument", message: "previous unlock input requires a separately opened existing service vault"}
	}
	if options.interactive && !sameBackend {
		if _, err := fmt.Fprintf(os.Stderr, "Credential storage: %s\n", profile.CredentialBackend); err != nil {
			return linuxSetupOutcome{}, err
		}
	}
	var priorBackend credentials.Store
	var priorUnlockErr error
	if !sameBackend && before.CredentialBackend != "" {
		if options.interactive && before.CredentialBackend == accounts.CredentialVault &&
			(before.Vault == nil || before.Vault.Mode == accounts.VaultInteractive) {
			if _, err := fmt.Fprintln(os.Stderr, "Unlock the previous vault:"); err != nil {
				return linuxSetupOutcome{}, err
			}
		}
		priorBackend, priorUnlockErr = openLinuxCredentialBackend(ctx, paths, before, options.input.previousUnlock, options.interactive, false)
	}
	backend, err := openLinuxCredentialBackend(ctx, paths, profile, options.input.unlock, options.interactive, !sameBackend)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	if sameBackend {
		priorBackend = backend
	}
	writes, readiness, err := observeLinuxSetupLegs(ctx, profile, before, priorBackend, options)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	profile.Readiness = &readiness
	if readiness.IMAP.State != accounts.LegReady && readiness.SMTP.State != accounts.LegReady {
		return linuxSetupOutcome{profile: profile}, &commandError{code: "account_probe_failed", message: "neither configured protocol completed authenticated TLS setup"}
	}
	if err := ctx.Err(); err != nil {
		return linuxSetupOutcome{}, err
	}
	saved, err := publishLinuxAccount(ctx, accounts.NewStore(paths), profile, before.Revision, backend, writes, options.interactive)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	outcome := linuxSetupOutcome{profile: saved, committed: true,
		retirement: errors.Join(priorUnlockErr, retireLinuxCredentialSlots(ctx, priorBackend, before, saved, options.interactive))}
	if outcome.retirement == nil && before.IMAP == nil && saved.IMAP != nil && readiness.IMAP.State == accounts.LegReady {
		outcome.initialSync = initialLinuxMirrorPreview(ctx, paths, saved, backend, options.interactive)
	}
	return outcome, nil
}

func linuxSetupProfile(document linuxSetupDocument, before accounts.Account, shared bool) (accounts.Account, error) {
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
	if document.IMAP != nil && document.SMTP != nil && !document.SharedCredential && !shared {
		smtpSlot, err = mailref.NewUUID()
		if err != nil {
			return accounts.Account{}, err
		}
	}
	profile.IMAP = linuxPasswordEndpoint(document.IMAP, profile.PrimarySender, "IMAP", imapSlot)
	profile.SMTP = linuxPasswordEndpoint(document.SMTP, profile.PrimarySender, "SMTP", smtpSlot)
	return accounts.Normalize(profile)
}

func observeLinuxSetupLegs(ctx context.Context, profile, before accounts.Account, old credentials.Store,
	options linuxSetupOptions) ([]linuxCredentialWrite, accounts.Readiness, error) {
	readiness := accounts.Readiness{
		IMAP: accounts.LegReadiness{State: accounts.LegUnconfigured}, SMTP: accounts.LegReadiness{State: accounts.LegUnconfigured},
	}
	var writes []linuxCredentialWrite
	var sharedPassword string
	for _, leg := range []struct {
		kind     credentials.Protocol
		endpoint *accounts.Endpoint
		previous *accounts.Endpoint
		result   *accounts.LegReadiness
		fd       int
	}{
		{credentials.IMAP, profile.IMAP, before.IMAP, &readiness.IMAP, options.input.imap},
		{credentials.SMTP, profile.SMTP, before.SMTP, &readiness.SMTP, options.input.smtp},
	} {
		if leg.endpoint == nil {
			continue
		}
		password := sharedPassword
		if password == "" {
			fd := leg.fd
			if options.input.shared != -1 {
				fd = options.input.shared
			}
			var err error
			replace := options.replaceSMTP && (leg.kind == credentials.SMTP || linuxProfileSharesCredential(profile))
			password, err = setupLinuxPassword(ctx, profile, before, old, leg.kind, leg.endpoint, leg.previous, fd, options.interactive, replace)
			if err != nil {
				return nil, readiness, err
			}
			slot, err := credentials.SlotFor(profile, leg.kind)
			if err != nil {
				return nil, readiness, err
			}
			writes = append(writes, linuxCredentialWrite{slot: slot, value: credentials.Value{Password: password}})
			if linuxProfileSharesCredential(profile) {
				sharedPassword = password
			}
		}
		*leg.result = linuxMailReadiness(ctx, profile, leg.kind, leg.endpoint, password)
	}
	readiness.ObservedAt = time.Now().UTC()
	return writes, readiness, nil
}

func setupLinuxPassword(ctx context.Context, profile, before accounts.Account, old credentials.Store, kind credentials.Protocol,
	endpoint, previous *accounts.Endpoint, fd int, interactive, replace bool) (string, error) {
	canReuse := !replace && fd == -1 && old != nil && before.Enabled && linuxSameEndpoint(endpoint, previous)
	if canReuse && linuxProfileSharesCredential(profile) {
		canReuse = linuxProfileSharesCredential(before) && linuxSameEndpoint(profile.SMTP, before.SMTP)
	}
	if canReuse {
		value, err := credentials.Resolve(ctx, old, before, kind, false, interactive)
		if err == nil {
			return value.Value.Password, nil
		}
		if !errors.Is(err, credentials.ErrNotFound) {
			return "", err
		}
	}
	description := strings.ToUpper(string(kind))
	if linuxProfileSharesCredential(profile) {
		description = "Shared IMAP and SMTP"
	}
	return readLinuxProviderPassword(ctx, fd, description, interactive)
}

func linuxSameEndpoint(left, right *accounts.Endpoint) bool {
	return left != nil && right != nil && left.Host == right.Host && left.Port == right.Port &&
		left.TLSMode == right.TLSMode && left.Username == right.Username && left.AuthMethod == right.AuthMethod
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
	if err == nil {
		return accounts.LegReadiness{State: accounts.LegReady}
	}
	code := transport.ErrorCode(err)
	switch code {
	case transport.CodeIMAPAuthFailed, transport.CodeSMTPAuthFailed:
		var reply *textproto.Error
		if errors.As(err, &reply) && (reply.Code == 534 || reply.Code == 538 || strings.HasPrefix(reply.Msg, "5.7.139 ")) {
			return accounts.LegReadiness{State: accounts.LegPolicyDenied, Code: code}
		}
		return accounts.LegReadiness{State: accounts.LegAuthRequired, Code: code}
	case "":
		code = string(accounts.LegUnavailable)
	}
	return accounts.LegReadiness{State: accounts.LegUnavailable, Code: code}
}
