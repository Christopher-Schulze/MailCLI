package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

// Release builds may set these public registration values. An empty value
// leaves provider authorization unavailable before any external request.
var linuxGoogleOAuthClientID string
var linuxMicrosoftOAuthClientID string
var linuxMicrosoftOAuthDirectory string

type linuxOAuthOptions struct {
	address, account, provider, protocol, backend string
	expected                                      uint64
	unlock, callbackPort                          int
	flow                                          mailoauth.AuthorizationFlow
	vault                                         accounts.VaultSettings
	jsonOutput, showChallenge                     bool
	recoverVault                                  bool
	// imap and smtp carry the endpoints interactive setup confirmed; a new
	// profile uses them instead of the provider defaults.
	imap, smtp *linuxSetupEndpoint
}

func runPlatformAccountsAuthorize(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "accounts.authorize"
	var options linuxOAuthOptions
	flags := newFlagSet("accounts authorize", stderr)
	flags.StringVar(&options.address, "address", "", "email address for a new OAuth account")
	flags.StringVar(&options.account, "account", "", "existing account reference")
	flags.Uint64Var(&options.expected, "expected-revision", 0, "current revision of an existing account")
	flags.StringVar(&options.provider, "provider", "", "Google or Microsoft provider (inferred where possible)")
	flags.StringVar(&options.protocol, "protocol", "both", "authorize imap, smtp, or both protocol legs")
	flags.StringVar((*string)(&options.flow), "flow", "", "OAuth flow (loopback or device); use the provider default if omitted")
	flags.StringVar(&options.backend, "credential-store", "auto", "credential backend for a new account")
	flags.StringVar((*string)(&options.vault.Mode), "vault-mode", "", "interactive or service vault mode for a new account")
	flags.StringVar(&options.vault.Recipient, "vault-recipient", "", "public age recipient for a new service vault")
	flags.StringVar(&options.vault.CredentialName, "vault-credential", "", "supervisor credential for a new service vault")
	flags.BoolVar(&options.recoverVault, "recover-vault", false, "replace an unavailable vault by reauthorizing every configured protocol")
	flags.IntVar(&options.unlock, "unlock-fd", -1, "dedicated descriptor containing a service vault identity")
	flags.IntVar(&options.callbackPort, "callback-port", 0, "OAuth loopback port to forward via SSH (0 chooses a free port)")
	flags.BoolVar(&options.showChallenge, "show-challenge", false, "write short-lived authorization instructions to stderr with JSON output")
	flags.BoolVar(&options.jsonOutput, "json", false, "emit the final nonsecret result as JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if explicitZeroRevision(flags) {
		return failCommand(command, options.jsonOutput, explicitZeroRevisionError(), stdout, stderr)
	}
	interactive := !options.jsonOutput
	if (options.account == "") == (options.address == "") || (options.account == "") != (options.expected == 0) ||
		(options.unlock != -1 && options.unlock < 3) || options.callbackPort < 0 || options.callbackPort > 65535 ||
		(options.protocol != "both" && options.protocol != "imap" && options.protocol != "smtp") ||
		(options.flow != "" && options.flow != mailoauth.FlowLoopback && options.flow != mailoauth.FlowDevice) ||
		(!interactive && !options.showChallenge) || (options.recoverVault && options.account == "") {
		return failCommand(command, options.jsonOutput, &commandError{code: "invalid_argument",
			message: "select --address or --account with --expected-revision, valid protocol and descriptors, and --show-challenge for JSON"}, stdout, stderr)
	}
	if err := captureLinuxCredentialInputs(ctx, options.unlock); err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	paths, before, err := loadLinuxSelectedAccount(ctx, options.account, options.expected)
	if err == nil {
		err = checkLinuxAccountCapacity(ctx, paths, before)
	}
	if err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	return authorizeLinuxAccount(ctx, command, paths, before, options, stdout, stderr)
}

// linuxSetupAuthorize runs the authorization flow for an OAuth offer accepted
// during interactive setup; tests replace it to observe the handoff.
var linuxSetupAuthorize = authorizeLinuxAccount

// authorizeLinuxAccount runs one OAuth authorization after the command
// validated options and captured descriptor inputs.
func authorizeLinuxAccount(ctx context.Context, command string, paths statepaths.Paths, before accounts.Account,
	options linuxOAuthOptions, stdout, stderr io.Writer) int {
	interactive := !options.jsonOutput
	profile, provider, imap, smtp, err := prepareLinuxOAuthAccount(ctx, paths, options, before)
	if err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if err := configureLinuxOAuthBackend(ctx, paths, &profile, before, options); err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	backend, err := prepareLinuxCredentialBackend(ctx, paths, &profile, options.unlock, interactive, !before.Enabled || options.recoverVault)
	if err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if !options.recoverVault && usesLegacyLinuxPassphraseVault(before) {
		if err := verifyLinuxSetupSource(ctx, backend, before, interactive, false); err != nil {
			return failCommand(command, options.jsonOutput, linuxAccountFailure(errors.Join(err, closeLinuxCredentialBackend(backend))), stdout, stderr)
		}
	}
	// Hold no credential store connection through the browser authorization;
	// the publication below reconnects on its first read.
	if err := closeLinuxCredentialBackend(backend); err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	login := profile.PrimarySender
	if imap {
		login = profile.IMAP.Username
	} else if smtp {
		login = profile.SMTP.Username
	}
	token, err := provider.Authorize(ctx, mailoauth.AuthorizationRequest{LoginHint: login, CallbackPort: options.callbackPort, Flow: options.flow},
		func(challenge mailoauth.Challenge) error {
			return presentLinuxOAuthChallenge(ctx, challenge, interactive, stderr)
		})
	if err != nil {
		return failCommand(command, options.jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	grant := credentials.OAuthGrant{Provider: string(provider.Name()), Issuer: provider.Issuer(), ClientID: provider.ClientID(),
		RefreshToken: token.RefreshToken, Scopes: provider.Scopes()}
	outcome, err := publishLinuxOAuthAccount(ctx, paths, backend, before, profile, grant, token.AccessToken, imap, smtp, interactive, options.recoverVault)
	err = errors.Join(err, closeLinuxCredentialBackend(backend))
	return writeLinuxAccountChange(command, "authorized", options.jsonOutput, outcome, err, stdout, stderr)
}

func guessLinuxOAuthProvider(profile accounts.Account, address string) mailoauth.ProviderName {
	for _, name := range []mailoauth.ProviderName{mailoauth.Google, mailoauth.Microsoft} {
		if mailoauth.MailEndpoint(name, profile.IMAP, false) || mailoauth.MailEndpoint(name, profile.SMTP, true) {
			return name
		}
	}
	_, domain, _ := strings.Cut(strings.ToLower(address), "@")
	switch domain {
	case "gmail.com", "googlemail.com":
		return mailoauth.Google
	case "outlook.com", "hotmail.com", "live.com", "msn.com":
		return mailoauth.Microsoft
	}
	return ""
}

func linuxDefaultOAuthSetup(address string, provider mailoauth.ProviderName, protocol string) linuxSetupDocument {
	smtpHost, imapHost := "smtp.gmail.com", "imap.gmail.com"
	if provider == mailoauth.Microsoft {
		smtpHost, imapHost = "smtp.office365.com", "outlook.office365.com"
		if guessLinuxOAuthProvider(accounts.Account{}, address) == mailoauth.Microsoft {
			smtpHost = "smtp-mail.outlook.com"
		}
	}
	document := linuxSetupDocument{PrimarySender: address}
	if protocol != "smtp" {
		document.IMAP = &linuxSetupEndpoint{Host: imapHost, TLSMode: accounts.TLSImplicit}
	}
	if protocol != "imap" {
		document.SMTP = &linuxSetupEndpoint{Host: smtpHost, TLSMode: accounts.TLSStart}
	}
	return document
}

func prepareLinuxOAuthAccount(ctx context.Context, paths statepaths.Paths, options linuxOAuthOptions, before accounts.Account) (accounts.Account, mailoauth.Provider, bool, bool, error) {
	name := mailoauth.ProviderName(strings.ToLower(options.provider))
	if name == "" {
		name = guessLinuxOAuthProvider(before, options.address)
	}
	profile := before
	if before.ID == "" {
		document := linuxDefaultOAuthSetup(options.address, name, options.protocol)
		if options.imap != nil || options.smtp != nil {
			document.IMAP, document.SMTP = nil, nil
			if options.protocol != "smtp" {
				document.IMAP = options.imap
			}
			if options.protocol != "imap" {
				document.SMTP = options.smtp
			}
		}
		var err error
		profile, err = linuxSetupProfile(document, before)
		if err != nil {
			return accounts.Account{}, mailoauth.Provider{}, false, false, err
		}
	}
	imap, smtp := profile.IMAP != nil && options.protocol != "smtp", profile.SMTP != nil && options.protocol != "imap"
	if (options.protocol == "imap" && !imap) || (options.protocol == "smtp" && !smtp) ||
		(imap && !mailoauth.MailEndpoint(name, profile.IMAP, false)) || (smtp && !mailoauth.MailEndpoint(name, profile.SMTP, true)) ||
		(before.ID != "" && (!before.Enabled || options.recoverVault) && (imap != (profile.IMAP != nil) || smtp != (profile.SMTP != nil))) {
		return accounts.Account{}, mailoauth.Provider{}, false, false, &mailoauth.Error{Code: mailoauth.CodeInvalidBinding,
			Message: "select the provider's verified TLS endpoints. Authorize every configured leg when recovering or enabling an account."}
	}
	provider, err := newLinuxOAuthProvider(ctx, paths, name, imap, smtp)
	if err != nil {
		return accounts.Account{}, mailoauth.Provider{}, false, false, err
	}
	if err := provider.ValidateAuthorizationRequest(mailoauth.AuthorizationRequest{CallbackPort: options.callbackPort, Flow: options.flow}); err != nil {
		return accounts.Account{}, mailoauth.Provider{}, false, false, err
	}
	if imap && smtp && !strings.EqualFold(profile.IMAP.Username, profile.SMTP.Username) {
		return accounts.Account{}, mailoauth.Provider{}, false, false, &mailoauth.Error{Code: mailoauth.CodeInvalidBinding,
			Message: "choose one protocol when the configured mail principals differ"}
	}
	// One grant receives one credential slot, including both legs when
	// authorized together. A new slot leaves the old profile usable until CAS.
	id, err := mailref.NewUUID()
	if err != nil {
		return accounts.Account{}, mailoauth.Provider{}, false, false, err
	}
	if imap {
		endpoint := *profile.IMAP
		endpoint.AuthMethod, endpoint.CredentialID = accounts.AuthOAuth, id
		profile.IMAP = &endpoint
	}
	if smtp {
		endpoint := *profile.SMTP
		endpoint.AuthMethod, endpoint.CredentialID = accounts.AuthOAuth, id
		profile.SMTP = &endpoint
	}
	if before.Enabled && linuxProfileSharesCredential(before) && imap != smtp {
		retained := &profile.IMAP
		if imap {
			retained = &profile.SMTP
		}
		endpoint := **retained
		endpoint.CredentialID, err = mailref.NewUUID()
		if err != nil {
			return accounts.Account{}, mailoauth.Provider{}, false, false, err
		}
		*retained = &endpoint
	}
	profile.Enabled = true
	return profile, provider, imap, smtp, nil
}

func configureLinuxOAuthBackend(ctx context.Context, paths statepaths.Paths, profile *accounts.Account, before accounts.Account, options linuxOAuthOptions) error {
	if options.recoverVault && (!before.Enabled || before.CredentialBackend != accounts.CredentialVault ||
		(options.backend != "auto" && options.backend != string(accounts.CredentialVault))) {
		return &mail.ValidationError{Message: "OAuth vault recovery requires an enabled vault account and a vault destination"}
	}
	if before.ID != "" && !options.recoverVault && (options.vault != (accounts.VaultSettings{}) || (options.backend != "auto" && options.backend != string(before.CredentialBackend))) {
		return &mail.ValidationError{Message: "keep the configured credential backend when reauthorizing an existing account"}
	}
	requested := options.backend
	if before.ID == "" && options.vault != (accounts.VaultSettings{}) && requested == "auto" {
		requested = string(accounts.CredentialVault)
	}
	backend, err := chooseLinuxSetupBackend(ctx, paths, before.CredentialBackend, requested, !options.jsonOutput)
	if err != nil {
		return err
	}
	profile.CredentialBackend = backend
	if (before.ID == "" || options.recoverVault) && backend == accounts.CredentialVault {
		settings := options.vault
		if settings == (accounts.VaultSettings{}) && before.Vault != nil {
			settings = *before.Vault
		}
		if settings.Mode == "" {
			settings.Mode = accounts.VaultInteractive
		}
		profile.Vault = &settings
	}
	if (options.vault != (accounts.VaultSettings{}) && backend != accounts.CredentialVault) ||
		(options.unlock != -1 && (profile.Vault == nil || profile.Vault.Mode != accounts.VaultService)) {
		return &mail.ValidationError{Message: "vault settings and unlock descriptors require the matching vault mode"}
	}
	*profile, err = accounts.Normalize(*profile)
	return err
}

func presentLinuxOAuthChallenge(ctx context.Context, challenge mailoauth.Challenge, interactive bool, output io.Writer) error {
	if diagnostics, ok := output.(*commandDiagnosticBuffer); ok {
		output = diagnostics.processOutput
	}
	if _, err := fmt.Fprintf(output, "Open %s\n", challenge.URL); err != nil {
		return err
	}
	if challenge.UserCode != "" {
		_, err := fmt.Fprintf(output, "Enter code %s before %s.\n", challenge.UserCode, challenge.ExpiresAt.UTC().Format(time.RFC3339))
		return err
	}
	if os.Getenv("SSH_CONNECTION") != "" {
		_, err := fmt.Fprintf(output, "From your browser machine, add ssh -L 127.0.0.1:%[1]d:127.0.0.1:%[1]d to your connection to this Linux host.\n", challenge.CallbackPort)
		return err
	}
	if interactive && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "") {
		if launcher, err := exec.LookPath("xdg-open"); err == nil {
			openCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			if err := exec.CommandContext(openCtx, launcher, challenge.URL).Run(); err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	return nil
}

func publishLinuxOAuthAccount(ctx context.Context, paths statepaths.Paths, backend credentials.Store, before, profile accounts.Account,
	grant credentials.OAuthGrant, token string, imap, smtp, interactive, recoverVault bool) (linuxSetupOutcome, error) {
	readiness := accounts.Readiness{IMAP: unobservedLinuxLeg(profile.IMAP), SMTP: unobservedLinuxLeg(profile.SMTP)}
	if before.Readiness != nil && before.Enabled {
		readiness.IMAP, readiness.SMTP = before.Readiness.IMAP, before.Readiness.SMTP
	}
	var credentialProtocol credentials.Protocol
	if imap {
		probe, cancel := context.WithTimeout(ctx, transport.TransferCommandBudget)
		client := imapclient.New()
		config := linuxIMAPEndpointConfig(profile)
		config.AccessToken = token
		readiness.IMAP = linuxTransportReadiness(errors.Join(client.Probe(probe, config), client.Close()))
		readiness.ObservedAt = readiness.IMAP.ObservedAt
		cancel()
		credentialProtocol = credentials.IMAP
	}
	if smtp {
		probe, cancel := context.WithTimeout(ctx, transport.TransferCommandBudget)
		endpoint := profile.SMTP
		readiness.SMTP = linuxTransportReadiness(smtpclient.New().Probe(probe, transport.SubmitConfig{
			Host: endpoint.Host, Port: endpoint.Port, Username: endpoint.Username, AccessToken: token,
			ImplicitTLS: endpoint.TLSMode == accounts.TLSImplicit,
		}))
		readiness.ObservedAt = readiness.SMTP.ObservedAt
		cancel()
		credentialProtocol = credentials.SMTP
	}
	profile.Readiness = &readiness
	imapReady := imap && readiness.IMAP.State == accounts.LegReady
	smtpReady := smtp && readiness.SMTP.State == accounts.LegReady
	if (!imapReady && !smtpReady) || recoverVault && (imap && !imapReady || smtp && !smtpReady) {
		return linuxSetupOutcome{profile: profile}, &commandError{code: "account_probe_failed", message: "the selected protocols did not meet the OAuth setup requirement over verified TLS"}
	}
	slot, err := credentials.SlotFor(profile, credentialProtocol)
	if err != nil {
		return linuxSetupOutcome{}, err
	}
	writes := []linuxCredentialWrite{{slot: slot, value: credentials.Value{OAuth: &grant}}}
	if before.Enabled && linuxProfileSharesCredential(before) && imap != smtp {
		retained := credentials.IMAP
		if imap {
			retained = credentials.SMTP
		}
		slot, err := credentials.SlotFor(profile, retained)
		if err != nil {
			return linuxSetupOutcome{}, err
		}
		writes = append(writes, linuxCredentialWrite{slot: slot, copyFrom: retained})
	}
	previous := backend
	if recoverVault {
		previous = nil
	}
	saved, err := publishLinuxAccount(ctx, paths, before, profile, previous, backend, writes, interactive)
	if saved.ID == "" {
		return linuxSetupOutcome{}, err
	}
	outcome := linuxSetupOutcome{profile: saved, committed: true}
	outcome.retirement = completeLinuxRetirement(ctx, paths, &outcome.profile, before.Revision, previous, interactive)
	if before.IMAP == nil && imapReady {
		outcome.initialSync = "pending"
	}
	return outcome, err
}

func unobservedLinuxLeg(endpoint *accounts.Endpoint) accounts.LegReadiness {
	if endpoint == nil {
		return accounts.LegReadiness{State: accounts.LegUnconfigured}
	}
	return accounts.LegReadiness{State: accounts.LegUnavailable, Code: "account_probe_not_observed"}
}

func linuxIMAPEndpointConfig(profile accounts.Account) transport.ImapConfig {
	return transport.ImapConfig{Host: profile.IMAP.Host, Port: profile.IMAP.Port, Username: profile.IMAP.Username,
		RequireStartTLS: profile.IMAP.TLSMode == accounts.TLSStart, ProfileID: profile.ID, ProfileRevision: profile.Revision}
}
