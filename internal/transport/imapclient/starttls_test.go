package imapclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestProbeDoesNotReuseAuthenticationAcrossProfileRevisions(t *testing.T) {
	server := newFakeServer(t, fakeServerConfig{authOK: true, authPassword: "old-fixture-password"})
	leaf, err := x509.ParseCertificate(server.cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	host, rawPort, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil {
		t.Fatal(err)
	}
	client := New()
	client.TLSConfig = &tls.Config{RootCAs: roots}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	cfg := transport.ImapConfig{Host: host, Port: port, Username: "fixture-user", Password: "old-fixture-password",
		ProfileID: "fixture-profile", ProfileRevision: 1}
	if err := client.Probe(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	server.SetAuthPassword("new-fixture-password")
	cfg.ProfileRevision++
	if err := client.Probe(ctx, cfg); transport.ErrorCode(err) != transport.CodeIMAPAuthFailed {
		t.Fatalf("stale password reused an authenticated session: %v", err)
	}
	cfg.Password = "new-fixture-password"
	if err := client.Probe(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if count := server.ConnectionCount(); count != 3 {
		t.Fatalf("credential change used %d connections, expected two fresh attempts", count)
	}
}

func TestProbeAndSentMirrorRequireVerifiedStartTLSBeforeCredentials(t *testing.T) {
	for _, test := range []struct {
		name         string
		offerUpgrade bool
		serverName   string
		expired      bool
		mirrorSent   bool
		wantCommands []string
		wantCode     string
	}{
		{"verified upgrade", true, "", false, false, []string{"CAPABILITY", "STARTTLS", "CAPABILITY", "LOGIN", "CAPABILITY", "LOGOUT"}, ""},
		{"upgrade missing", false, "", false, false, []string{"CAPABILITY"}, transport.CodeIMAPConnectFailed},
		{"wrong certificate identity", true, "wrong.example", false, false, []string{"CAPABILITY", "STARTTLS"}, transport.CodeIMAPConnectFailed},
		{"expired certificate", true, "", true, false, []string{"CAPABILITY", "STARTTLS"}, transport.CodeIMAPConnectFailed},
		{"Sent mirror verifies TLS before choosing a mailbox", true, "", false, true, []string{"CAPABILITY", "STARTTLS", "CAPABILITY", "LOGIN", "CAPABILITY", "SELECT"}, transport.CodeIMAPCommandRejected},
		{"Sent mirror requires an upgrade", false, "", false, true, []string{"CAPABILITY"}, transport.CodeIMAPConnectFailed},
		{"Sent mirror rejects an untrusted identity", true, "wrong.example", false, true, []string{"CAPABILITY", "STARTTLS"}, transport.CodeIMAPConnectFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			cert := generateTestCert(t)
			leaf, err := x509.ParseCertificate(cert.Certificate[0])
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
			type trace struct {
				commands []string
				err      error
			}
			traced := make(chan trace, 1)
			go func() {
				commands, err := traceStartTLSSession(listener, deadline, cert, test.offerUpgrade)
				traced <- trace{commands: commands, err: err}
			}()
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			client := New()
			client.TLSConfig = &tls.Config{RootCAs: roots, ServerName: test.serverName}
			if test.expired {
				client.TLSConfig.Time = func() time.Time { return time.Now().Add(48 * time.Hour) }
			}
			cfg := transport.ImapConfig{
				Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Username: "fixture-user",
				Password: "fixture-password", RequireStartTLS: true,
			}
			if test.mirrorSent {
				cfg.SentMailbox = "Sent"
				var evidence transport.AppendEvidence
				evidence, err = client.AppendToSent(ctx, cfg, nil, "<fixture@example.org>")
				if evidence.Appended {
					t.Fatal("the fixture did not accept a Sent message")
				}
			} else {
				err = client.Probe(ctx, cfg)
			}
			closeErr := client.Close()
			if (err != nil) != (test.wantCode != "") || transport.ErrorCode(err) != test.wantCode || closeErr != nil {
				t.Fatalf("unexpected IMAP result: %v, close error: %v", err, closeErr)
			}
			select {
			case outcome := <-traced:
				if outcome.err != nil || !slices.Equal(outcome.commands, test.wantCommands) {
					t.Fatalf("peer observed %v, expected %v, error: %v", outcome.commands, test.wantCommands, outcome.err)
				}
			case <-ctx.Done():
				t.Fatal("peer trace did not finish")
			}
		})
	}
}

func traceStartTLSSession(listener net.Listener, deadline time.Time, certificate tls.Certificate, offerUpgrade bool) ([]string, error) {
	raw, err := listener.Accept()
	if err != nil {
		return nil, err
	}
	defer func() { _ = raw.Close() }()
	if err := raw.SetDeadline(deadline); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(raw, "* OK fixture ready\r\n"); err != nil {
		return nil, err
	}
	wire := raw
	reader := bufio.NewReader(wire)
	var observed []string
	secure := false
	for len(observed) < 6 {
		line, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return observed, nil
		}
		if err != nil {
			return observed, err
		}
		tag, command, args, err := splitCommand(strings.TrimSpace(line))
		if err != nil {
			return observed, errors.New("invalid fixture request")
		}
		observed = append(observed, command)
		switch command {
		case "CAPABILITY":
			caps := "IMAP4rev1"
			if !secure && offerUpgrade {
				caps += " STARTTLS UTF8=ACCEPT"
			}
			if _, err := fmt.Fprintf(wire, "* CAPABILITY %s\r\n%s OK capabilities\r\n", caps, tag); err != nil {
				return observed, err
			}
		case "STARTTLS":
			if _, err := fmt.Fprintf(wire, "%s OK begin TLS\r\n", tag); err != nil {
				return observed, err
			}
			connection := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}})
			if err := connection.Handshake(); err != nil {
				return observed, nil // The test separately checks the client TLS result.
			}
			wire, reader, secure = connection, bufio.NewReader(connection), true
		case "LOGIN":
			if !secure || !slices.Equal(args, []string{"fixture-user", "fixture-password"}) {
				return observed, errors.New("credential issued before TLS or did not match")
			}
			if _, err := fmt.Fprintf(wire, "%s OK authenticated\r\n", tag); err != nil {
				return observed, err
			}
		case "SELECT":
			if !secure || !slices.Equal(args, []string{"Sent"}) {
				return observed, errors.New("unexpected Sent mailbox selection")
			}
			_, err := fmt.Fprintf(wire, "%s NO fixture mailbox unavailable\r\n", tag)
			return observed, err
		case "LOGOUT":
			_, err := reader.ReadByte()
			if !errors.Is(err, io.EOF) {
				return observed, errors.New("expected connection close after logout")
			}
		default:
			return observed, errors.New("unexpected protocol operation through the probe")
		}
	}
	return observed, nil
}
