package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"mailcli/internal/accounts"
)

const linuxSetupInputLimit = 1 << 20

type linuxSetupDocument struct {
	SchemaVersion    int                     `json:"schema_version"`
	DisplayName      string                  `json:"display_name,omitempty"`
	PrimarySender    string                  `json:"primary_sender"`
	SenderAliases    []string                `json:"sender_aliases,omitempty"`
	IMAP             *linuxSetupEndpoint     `json:"imap,omitempty"`
	SMTP             *linuxSetupEndpoint     `json:"smtp,omitempty"`
	SharedCredential bool                    `json:"shared_credential,omitempty"`
	MailboxPolicy    *accounts.MailboxPolicy `json:"mailbox_policy,omitempty"`
}

func loadLinuxSetupDocument(ctx context.Context, input string, before accounts.Account) (linuxSetupDocument, error) {
	if input != "" {
		contents, err := readInvocationInput(ctx, input, linuxSetupInputLimit)
		if err != nil {
			return linuxSetupDocument{}, err
		}
		defer clear(contents)
		var document linuxSetupDocument
		if len(contents) > linuxSetupInputLimit || json.Unmarshal(contents, &document, json.RejectUnknownMembers(true)) != nil || document.SchemaVersion != 1 {
			return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "setup input must be one nonsecret schema_version 1 document, at most 1 MiB"}
		}
		return document, nil
	}
	if before.ID != "" {
		return linuxSavedSetupDocument(before), nil
	}
	return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "noninteractive first setup requires --input FILE or --input -", flag: "--input"}
}

func linuxSavedSetupDocument(before accounts.Account) linuxSetupDocument {
	return linuxSetupDocument{
		SchemaVersion: 1, PrimarySender: before.PrimarySender, SenderAliases: before.SenderAliases,
		DisplayName: before.DisplayName, IMAP: linuxEndpointInput(before.IMAP), SMTP: linuxEndpointInput(before.SMTP),
		SharedCredential: linuxProfileSharesCredential(before), MailboxPolicy: &before.MailboxPolicy,
	}
}

func linuxEndpointInput(endpoint *accounts.Endpoint) *linuxSetupEndpoint {
	if endpoint == nil {
		return nil
	}
	return &linuxSetupEndpoint{Host: endpoint.Host, Port: endpoint.Port, TLSMode: endpoint.TLSMode, Username: endpoint.Username}
}

func linuxProfileSharesCredential(profile accounts.Account) bool {
	return profile.IMAP != nil && profile.SMTP != nil && profile.IMAP.CredentialID == profile.SMTP.CredentialID
}

func linuxPasswordEndpoint(input *linuxSetupEndpoint, sender string, protocol string, slot string) *accounts.Endpoint {
	if input == nil {
		return nil
	}
	endpoint := &accounts.Endpoint{Host: input.Host, Port: input.Port, TLSMode: input.TLSMode,
		Username: input.Username, AuthMethod: accounts.AuthPassword, CredentialID: slot}
	if endpoint.Username == "" {
		endpoint.Username = sender
	}
	if endpoint.TLSMode == "" {
		endpoint.TLSMode = linuxSetupTLSDefault(protocol, endpoint.Port)
	}
	if endpoint.Port == 0 {
		switch {
		case protocol == "IMAP" && endpoint.TLSMode == accounts.TLSStart:
			endpoint.Port = 143
		case protocol == "IMAP":
			endpoint.Port = 993
		case endpoint.TLSMode == accounts.TLSStart:
			endpoint.Port = 587
		default:
			endpoint.Port = 465
		}
	}
	return endpoint
}

// linuxOAuthSetupChoice reports an accepted OAuth offer: interactive setup
// continues with the authorization flow instead of a password document, for
// exactly the endpoints the user confirmed.
type linuxOAuthSetupChoice struct {
	provider, address, protocol string
	imap, smtp                  *linuxSetupEndpoint
}

func (choice *linuxOAuthSetupChoice) Error() string {
	return "OAuth setup was accepted for " + choice.provider
}

func promptLinuxSetup(ctx context.Context, stderr io.Writer) (document linuxSetupDocument, resultErr error) {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return document, &commandError{code: "invalid_argument", message: "setup needs a terminal or --input FILE", flag: "--input"}
	}
	defer func() { resultErr = errors.Join(resultErr, terminal.Close()) }()
	return readLinuxSetup(ctx, terminal, stderr, newLinuxProviderDiscovery())
}

func readLinuxSetup(ctx context.Context, terminal io.Reader, stderr io.Writer, discovery linuxProviderDiscovery) (linuxSetupDocument, error) {
	read := func(label string) (string, error) {
		if _, err := fmt.Fprint(stderr, label); err != nil {
			return "", err
		}
		line, err := readProtectedLine(ctx, terminal)
		if err != nil {
			return "", err
		}
		if len(line) == 0 || line[len(line)-1] != '\n' {
			return "", io.EOF
		}
		return strings.TrimSpace(string(line)), nil
	}
	sender, err := read("Email address: ")
	if err != nil {
		return linuxSetupDocument{}, err
	}
	address, err := parseLinuxDiscoveryAddress(sender)
	if err != nil {
		return linuxSetupDocument{}, err
	}
	document := linuxSetupDocument{SchemaVersion: 1, PrimarySender: sender}
	candidate := discovery.local(ctx, address)
	if err := ctx.Err(); err != nil {
		return document, err
	}
	if candidate.State == "" && address.domain != "" {
		answer, err := read(fmt.Sprintf("Look up %s and, if needed, its mail provider's MX domain at autoconfig.thunderbird.net? [Y/n] ", address.domain))
		if err != nil {
			return document, err
		}
		if linuxSetupYes(answer, true) {
			candidate, err = discovery.thunderbird(ctx, address, stderr)
			if err != nil {
				return document, err
			}
		}
	}
	if candidate.State != "" {
		candidate = completeLinuxDiscovery(candidate, sender)
		if err := writeLinuxDiscovery(stderr, candidate); err != nil {
			return document, err
		}
		question := "Use these endpoints? [Y/n] "
		if candidate.AuthMethod == accounts.AuthOAuth {
			question = "Use OAuth for these endpoints? [Y/n] "
		}
		answer, err := read(question)
		if err != nil {
			return document, err
		}
		if linuxSetupYes(answer, true) {
			if candidate.AuthMethod == accounts.AuthOAuth {
				return document, &linuxOAuthSetupChoice{provider: candidate.OAuthProvider, address: sender, protocol: candidate.OAuthProtocol,
					imap: candidate.IMAP, smtp: candidate.SMTP}
			}
			document.IMAP, document.SMTP = candidate.IMAP, candidate.SMTP
		}
	}
	if document.IMAP == nil && document.SMTP == nil {
		for _, leg := range []struct {
			name        string
			destination **linuxSetupEndpoint
		}{{"IMAP", &document.IMAP}, {"SMTP", &document.SMTP}} {
			host, err := read(leg.name + " hostname (blank to skip): ")
			if err != nil {
				return document, err
			}
			if host == "" {
				continue
			}
			port, err := read(leg.name + " port (blank for the default): ")
			if err != nil {
				return document, err
			}
			endpoint := &linuxSetupEndpoint{Host: host}
			if port != "" {
				endpoint.Port, err = strconv.Atoi(port)
				if err != nil || endpoint.Port < 1 || endpoint.Port > 65535 {
					return document, &commandError{code: "invalid_argument", message: "mail port must be an integer from 1 through 65535"}
				}
			}
			mode, err := read(fmt.Sprintf("%s TLS mode (implicit_tls or starttls, default %s): ", leg.name, linuxSetupTLSDefault(leg.name, endpoint.Port)))
			if err != nil {
				return document, err
			}
			endpoint.TLSMode = accounts.TLSMode(mode)
			endpoint.Username, err = read(leg.name + " login name (blank to use the email address): ")
			if err != nil {
				return document, err
			}
			resolved := linuxPasswordEndpoint(endpoint, sender, leg.name, "")
			resolved.Host, err = accounts.NormalizeEndpointHost(resolved.Host)
			if err != nil {
				return document, err
			}
			if resolved.TLSMode != accounts.TLSStart && resolved.TLSMode != accounts.TLSImplicit {
				return document, &commandError{code: "invalid_argument", message: "TLS mode must be implicit_tls or starttls"}
			}
			*leg.destination = linuxEndpointInput(resolved)
		}
		if document.IMAP == nil && document.SMTP == nil {
			return document, &commandError{code: "invalid_argument", message: "configure an IMAP or SMTP endpoint"}
		}
		if err := writeLinuxDiscovery(stderr, providerDiscoveryResult{Source: "manual", AuthMethod: accounts.AuthPassword, IMAP: document.IMAP, SMTP: document.SMTP}); err != nil {
			return document, err
		}
		answer, err := read("Confirm these endpoints? [Y/n] ")
		if err != nil {
			return document, err
		}
		if !linuxSetupYes(answer, true) {
			return document, &commandError{code: "invalid_argument", message: "setup cancelled before authentication"}
		}
	}
	if document.IMAP != nil && document.SMTP != nil {
		answer, err := read("Use the same password for IMAP and SMTP? [y/N] ")
		if err != nil {
			return document, err
		}
		document.SharedCredential = linuxSetupYes(answer, false)
	}
	return document, nil
}

func linuxSetupYes(answer string, defaultYes bool) bool {
	return (answer == "" && defaultYes) || strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
}

func linuxSetupTLSDefault(protocol string, port int) accounts.TLSMode {
	if (protocol == "IMAP" && port == 143) || (protocol == "SMTP" && port == 587) {
		return accounts.TLSStart
	}
	return accounts.TLSImplicit
}

func scopedLinuxSMTPSetup(ctx context.Context, input string, before accounts.Account, remove bool) (linuxSetupDocument, error) {
	if !before.Enabled {
		return linuxSetupDocument{}, accounts.ErrProfileNotFound
	}
	document := linuxSavedSetupDocument(before)
	if remove {
		if before.IMAP == nil || before.SMTP == nil {
			return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "--remove-smtp requires an IMAP and SMTP account; use accounts remove to disable an SMTP-only account", flag: "--remove-smtp"}
		}
		document.SMTP, document.SharedCredential = nil, false
		return document, nil
	}
	if input != "" {
		update, err := loadLinuxSetupDocument(ctx, input, accounts.Account{})
		if err != nil {
			return linuxSetupDocument{}, err
		}
		if !strings.EqualFold(update.PrimarySender, before.PrimarySender) || update.SMTP == nil ||
			update.IMAP != nil || update.DisplayName != "" || len(update.SenderAliases) != 0 ||
			update.MailboxPolicy != nil || update.SharedCredential {
			return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "--smtp-only input requires the saved primary sender and only an SMTP endpoint", flag: "--smtp-only"}
		}
		document.SMTP = update.SMTP
	}
	if document.SMTP == nil {
		return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "--smtp-only needs an SMTP endpoint in --input or the saved profile"}
	}
	document.SharedCredential = false
	return document, nil
}
