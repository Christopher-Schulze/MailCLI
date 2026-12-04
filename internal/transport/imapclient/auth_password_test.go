package imapclient

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestAuthenticatedIMAPCapabilitiesReplaceGreeting(t *testing.T) {
	for _, scenario := range []struct {
		name, completion string
		wantQueries      int
	}{
		{"no authenticated advertisement", "<tag> OK logged in", 1},
		{"unstructured mention", "<tag> OK logged in [CAPABILITY IMAP4rev1 UTF8=ACCEPT]", 1},
		{"authoritative tagged advertisement", "<tag> OK [CAPABILITY IMAP4rev1] logged in", 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			server := newFakeServer(t, fakeServerConfig{authOK: true,
				capabilities: []string{"IMAP4rev1", "UTF8=ACCEPT", "IDLE"}, loginResponse: scenario.completion,
				capabilityResponse: "* CAPABILITY IMAP4rev1\r\n<tag> OK capabilities confirmed"})
			client, cfg := newFakeClient(t, server)
			leaf, err := x509.ParseCertificate(server.cert.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(leaf)
			client.TLSConfig = &tls.Config{RootCAs: roots}
			session, err := client.connect(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := session.conn.Close(); err != nil {
					t.Error(err)
				}
			}()
			server.mu.Lock()
			queries := server.capabilityCalls
			server.mu.Unlock()
			if queries != scenario.wantQueries || session.idle || session.mailboxEncoding != transport.MailboxEncodingModifiedUTF7 {
				t.Fatalf("authenticated capability queries = %d, want %d; IDLE = %t; mailbox encoding = %s",
					queries, scenario.wantQueries, session.idle, session.mailboxEncoding)
			}
		})
	}
}

func TestIMAPRevisionMatrixRejectsRev2OnlyServers(t *testing.T) {
	for _, test := range []struct {
		name               string
		capabilities       []string
		omitGreeting       bool
		loginResponse      string
		wantCode           string
		wantLogin          bool
		wantCapabilityCall int
	}{
		{name: "rev1 only", capabilities: []string{"IMAP4rev1"}, wantLogin: true, wantCapabilityCall: 1},
		{name: "rev1 and rev2", capabilities: []string{"IMAP4rev1", "IMAP4rev2"}, wantLogin: true, wantCapabilityCall: 1},
		{name: "rev2 only in greeting", capabilities: []string{"IMAP4rev2"}, wantCode: transport.CodeIMAPProtocolUnsupported},
		{name: "rev2 only on the pre-auth query", capabilities: []string{"IMAP4rev2"}, omitGreeting: true,
			wantCode: transport.CodeIMAPProtocolUnsupported, wantCapabilityCall: 1},
		{name: "rev2 only after login", capabilities: []string{"IMAP4rev1"}, loginResponse: "<tag> OK [CAPABILITY IMAP4rev2] logged in",
			wantCode: transport.CodeIMAPProtocolUnsupported, wantLogin: true},
		{name: "rev2 only on the post-login query", capabilities: []string{"IMAP4rev1"}, loginResponse: "<tag> OK logged in",
			wantCode: transport.CodeIMAPProtocolUnsupported, wantLogin: true, wantCapabilityCall: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := fakeServerConfig{authOK: true, capabilities: test.capabilities, omitGreetingCapabilities: test.omitGreeting,
				loginResponse: test.loginResponse, otherMboxes: []string{"INBOX"}}
			if test.name == "rev2 only on the post-login query" {
				config.capabilityResponse = "* CAPABILITY IMAP4rev2\r\n<tag> OK capabilities"
			}
			server := newFakeServer(t, config)
			client, cfg := newFakeClient(t, server)
			_, err := client.ListMailboxes(t.Context(), cfg)
			if code := transport.ErrorCode(err); code != test.wantCode {
				t.Fatalf("revision result = %q (%v), want %q", code, err, test.wantCode)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			commands := server.Commands()
			login, mailbox := false, false
			for _, command := range commands {
				login = login || command == "LOGIN" || strings.HasPrefix(command, "AUTHENTICATE")
				mailbox = mailbox || command == "LIST" || command == "SELECT" || command == "EXAMINE" || command == "STATUS"
			}
			server.mu.Lock()
			queries := server.capabilityCalls
			server.mu.Unlock()
			if login != test.wantLogin || mailbox != (test.wantCode == "") || queries != test.wantCapabilityCall {
				t.Fatalf("commands = %v with %d CAPABILITY queries; want login %t, mailbox %t, %d queries",
					commands, queries, test.wantLogin, test.wantCode == "", test.wantCapabilityCall)
			}
		})
	}
}

func TestIMAPLoginClassifiesTemporaryUnavailability(t *testing.T) {
	for _, test := range []struct{ completion, want string }{
		{"<tag> NO [UNAVAILABLE] authentication backend unavailable", transport.CodeIMAPAuthUnavailable},
		{"<tag> NO [unavailable] authentication backend unavailable", transport.CodeIMAPAuthUnavailable},
		{"<tag> NO [AUTHENTICATIONFAILED] invalid credentials", transport.CodeIMAPAuthFailed},
		{"<tag> NO invalid credentials", transport.CodeIMAPAuthFailed},
	} {
		t.Run(test.completion, func(t *testing.T) {
			server := newFakeServer(t, fakeServerConfig{authOK: true, loginResponse: test.completion})
			client, cfg := newFakeClient(t, server)
			err := client.Probe(t.Context(), cfg)
			if code := transport.ErrorCode(err); code != test.want {
				t.Fatalf("LOGIN rejection code = %q (%v), want %q", code, err, test.want)
			}
			if transport.IsTransientReadFailure(err) != (test.want == transport.CodeIMAPAuthUnavailable) ||
				transport.IsConfigurationFailure(err) != (test.want == transport.CodeIMAPAuthFailed) {
				t.Fatalf("LOGIN rejection %q has the wrong retry classification", test.want)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIMAPPasswordQueriesUnknownCapabilitiesBeforeChoosingLogin(t *testing.T) {
	for _, test := range []struct{ completion, want string }{
		{"OK [CAPABILITY IMAP4rev1] authenticated", ""},
		{"NO [UNAVAILABLE] authentication backend unavailable", transport.CodeIMAPAuthUnavailable},
		{"NO [AUTHENTICATIONFAILED] invalid credentials", transport.CodeIMAPAuthFailed},
	} {
		t.Run(test.completion, func(t *testing.T) {
			if code := transport.ErrorCode(probeLoginDisabledIMAP(t, test.completion)); code != test.want {
				t.Fatalf("SASL PLAIN completion %q returned %q, want %q", test.completion, code, test.want)
			}
		})
	}
}

func probeLoginDisabledIMAP(t *testing.T, completion string) error {
	t.Helper()
	certificate := generateTestCert(t)
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(6 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	peer := make(chan error, 1)
	go func() {
		peer <- func() (resultErr error) {
			raw, err := listener.Accept()
			if err != nil {
				return err
			}
			defer func() { resultErr = errors.Join(resultErr, raw.Close()) }()
			if err := raw.SetDeadline(deadline); err != nil {
				return err
			}
			wire := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}})
			reader := bufio.NewReader(wire)
			command := func(want string) (string, error) {
				line, err := reader.ReadString('\n')
				if err != nil {
					return "", err
				}
				tag, value, found := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
				if !found || value != want {
					return "", fmt.Errorf("the IMAP peer received %q, want %q", value, want)
				}
				return tag, nil
			}
			if _, err := io.WriteString(wire, "* OK fixture ready\r\n"); err != nil {
				return err
			}
			tag, err := command("CAPABILITY")
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(wire, "* CAPABILITY IMAP4rev1 LOGINDISABLED AUTH=PLAIN\r\n%s OK capabilities\r\n", tag); err != nil {
				return err
			}
			tag, err = command("AUTHENTICATE PLAIN")
			if err != nil {
				return err
			}
			if _, err := io.WriteString(wire, "+ \r\n"); err != nil {
				return err
			}
			line, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			if decoded, err := base64.StdEncoding.DecodeString(strings.TrimRight(line, "\r\n")); err != nil || string(decoded) != "\x00user\x00pass" {
				return errors.New("unexpected SASL PLAIN credentials")
			}
			if _, err := fmt.Fprintf(wire, "%s %s\r\n", tag, completion); err != nil {
				return err
			}
			if !strings.HasPrefix(completion, "OK ") {
				// A rejected session ends with LOGOUT or a closed connection.
				line, err := reader.ReadString('\n')
				if err == nil && !strings.HasSuffix(strings.TrimRight(line, "\r\n"), " LOGOUT") {
					return fmt.Errorf("the IMAP peer received %q after a rejected authentication", line)
				}
				return nil
			}
			_, err = command("LOGOUT")
			return err
		}()
	}()
	client := New()
	client.TLSConfig = &tls.Config{RootCAs: roots}
	probeErr := client.Probe(t.Context(), transport.ImapConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
		Username: "user", Password: "pass"})
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	return probeErr
}

func TestIMAPUTF8PasswordUsesVerifiedPlainAuthentication(t *testing.T) {
	for _, scenario := range []struct {
		name                string
		startTLS, plainAuth bool
	}{
		{"implicit TLS", false, true},
		{"verified STARTTLS", true, true},
		{"verified TLS with no compatible SASL mechanism", false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			certificate := generateTestCert(t)
			leaf, err := x509.ParseCertificate(certificate.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(leaf)
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := listener.Close(); err != nil {
					t.Error(err)
				}
			})
			deadline := time.Now().Add(6 * time.Second)
			if err := listener.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			peer := make(chan error, 1)
			go func() {
				peer <- observeUTF8IMAPAuthentication(listener, deadline, certificate, scenario.startTLS, scenario.plainAuth)
			}()
			client := New()
			client.TLSConfig = &tls.Config{RootCAs: roots}
			err = client.Probe(t.Context(), transport.ImapConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
				RequireStartTLS: scenario.startTLS, Username: "fïxture", Password: "fixture-ä"})
			if scenario.plainAuth && err != nil || !scenario.plainAuth && transport.ErrorCode(err) != transport.CodeIMAPAuthFailed {
				t.Fatalf("SASL authentication result = %v", err)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func observeUTF8IMAPAuthentication(listener net.Listener, deadline time.Time, certificate tls.Certificate,
	startTLS, plainAuth bool) (resultErr error) {
	raw, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, raw.Close()) }()
	if err := raw.SetDeadline(deadline); err != nil {
		return err
	}
	wire := raw
	reader := bufio.NewReader(wire)
	upgrade := func() error {
		connection := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}})
		if err := connection.Handshake(); err != nil {
			return err
		}
		wire, reader = connection, bufio.NewReader(connection)
		return nil
	}
	command := func(want string) (string, error) {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		tag, value, found := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		if !found || value != want {
			return "", errors.New("the TLS IMAP peer received an unexpected command")
		}
		return tag, nil
	}
	authenticatedCaps := "IMAP4rev1 AUTH=PLAIN"
	if !plainAuth {
		authenticatedCaps = "IMAP4rev1"
	}
	if startTLS {
		if _, err := io.WriteString(wire, "* OK fixture ready\r\n"); err != nil {
			return err
		}
		tag, err := command("CAPABILITY")
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(wire, "* CAPABILITY IMAP4rev1 STARTTLS AUTH=PLAIN\r\n%s OK capabilities\r\n", tag); err != nil {
			return err
		}
		tag, err = command("STARTTLS")
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(wire, "%s OK upgrade\r\n", tag); err != nil {
			return err
		}
		if err := upgrade(); err != nil {
			return err
		}
		tag, err = command("CAPABILITY")
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(wire, "* CAPABILITY %s\r\n%s OK capabilities\r\n", authenticatedCaps, tag); err != nil {
			return err
		}
	} else {
		if err := upgrade(); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(wire, "* OK [CAPABILITY %s] ready\r\n", authenticatedCaps); err != nil {
			return err
		}
	}
	if !plainAuth {
		if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
			return errors.New("client attempted a command without a compatible advertised mechanism")
		}
		return nil
	}
	tag, err := command("AUTHENTICATE PLAIN")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(wire, "+ \r\n"); err != nil {
		return err
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	rawCredentials, err := base64.StdEncoding.DecodeString(strings.TrimRight(line, "\r\n"))
	if err != nil || string(rawCredentials) != "\x00fïxture\x00fixture-ä" {
		return errors.New("unexpected UTF-8 SASL credentials")
	}
	if _, err := fmt.Fprintf(wire, "%s OK authenticated\r\n", tag); err != nil {
		return err
	}
	tag, err = command("CAPABILITY")
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(wire, "* CAPABILITY IMAP4rev1 UTF8=ACCEPT\r\n%s OK authenticated capabilities\r\n", tag); err != nil {
		return err
	}
	tag, err = command("ENABLE UTF8=ACCEPT")
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(wire, "* ENABLED UTF8=ACCEPT\r\n%s OK enabled\r\n", tag); err != nil {
		return err
	}
	_, err = command("LOGOUT")
	return err
}
