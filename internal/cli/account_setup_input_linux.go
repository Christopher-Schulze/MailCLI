package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/transport"
)

const linuxSetupInputLimit = 1 << 20

type linuxSetupEndpoint struct {
	Host     string           `json:"host"`
	Port     int              `json:"port,omitempty"`
	TLSMode  accounts.TLSMode `json:"tls_mode,omitempty"`
	Username string           `json:"username,omitempty"`
}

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

func loadLinuxSetupDocument(ctx context.Context, input string, before accounts.Account, interactive bool) (linuxSetupDocument, error) {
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
		return linuxSetupDocument{
			SchemaVersion: 1, PrimarySender: before.PrimarySender, SenderAliases: before.SenderAliases,
			DisplayName: before.DisplayName, IMAP: linuxEndpointInput(before.IMAP), SMTP: linuxEndpointInput(before.SMTP),
			SharedCredential: linuxProfileSharesCredential(before), MailboxPolicy: &before.MailboxPolicy,
		}, nil
	}
	if !interactive {
		return linuxSetupDocument{}, &commandError{code: "invalid_argument", message: "noninteractive first setup requires --input FILE or --input -"}
	}
	return promptLinuxSetup(ctx)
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
		endpoint.TLSMode = accounts.TLSImplicit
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

func promptLinuxSetup(ctx context.Context) (document linuxSetupDocument, resultErr error) {
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return document, &commandError{code: "invalid_argument", message: "setup needs a terminal or --input FILE"}
	}
	defer func() { resultErr = errors.Join(resultErr, terminal.Close()) }()
	read := func(label string) (string, error) {
		if _, err := fmt.Fprint(os.Stderr, label); err != nil {
			return "", err
		}
		line, err := readProtectedLine(ctx, terminal)
		return strings.TrimSpace(string(line)), err
	}
	sender, err := read("Email address: ")
	if err != nil {
		return document, err
	}
	document = linuxSetupDocument{SchemaVersion: 1, PrimarySender: sender}
	smtpHost, smtpPort, imapHost, imapPort, err := transport.ProviderHosts(sender)
	if err == nil {
		answer, err := read(fmt.Sprintf("Use IMAP %s:%d and SMTP %s:%d? [Y/n] ", imapHost, imapPort, smtpHost, smtpPort))
		if err != nil {
			return document, err
		}
		if answer == "" || strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
			document.IMAP = &linuxSetupEndpoint{Host: imapHost, Port: imapPort, TLSMode: accounts.TLSImplicit}
			document.SMTP = &linuxSetupEndpoint{Host: smtpHost, Port: smtpPort, TLSMode: accounts.TLSStart}
			document.SharedCredential = true
			return document, nil
		}
	} else if transport.ErrorCode(err) != transport.CodeUnsupportedProvider {
		return document, err
	}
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
		mode, err := read(leg.name + " TLS mode (implicit_tls or starttls, default implicit_tls): ")
		if err != nil {
			return document, err
		}
		port, err := read(leg.name + " port (blank to use the TLS mode default): ")
		if err != nil {
			return document, err
		}
		endpoint := &linuxSetupEndpoint{Host: host, TLSMode: accounts.TLSMode(mode)}
		if port != "" {
			endpoint.Port, err = strconv.Atoi(port)
			if err != nil || endpoint.Port < 1 || endpoint.Port > 65535 {
				return document, &commandError{code: "invalid_argument", message: "mail port must be an integer from 1 through 65535"}
			}
		}
		endpoint.Username, err = read(leg.name + " login name (blank to use the email address): ")
		if err != nil {
			return document, err
		}
		*leg.destination = endpoint
	}
	if document.IMAP != nil && document.SMTP != nil {
		answer, err := read("Use the same password for IMAP and SMTP? [y/N] ")
		if err != nil {
			return document, err
		}
		document.SharedCredential = strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")
	}
	return document, nil
}
