package imapclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestProbeXOAUTH2UsesVerifiedIMAPWithoutPasswordFallback(t *testing.T) {
	for _, test := range []struct {
		name                     string
		initial, reject, offered bool
	}{
		{"SASL initial response", true, false, true},
		{"SASL continuation", false, false, true},
		{"refused with challenge", true, true, true},
		{"mechanism absent", false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			certificate := generateTestCert(t)
			leaf, err := x509.ParseCertificate(certificate.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			roots := x509.NewCertPool()
			roots.AddCert(leaf)
			listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := listener.Close(); err != nil {
					t.Error(err)
				}
			})
			peer := make(chan error, 1)
			go func() { peer <- runIMAPXOAUTH2Peer(listener, test.offered, test.initial, test.reject) }()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			client := New()
			client.TLSConfig = &tls.Config{RootCAs: roots}
			err = client.Probe(ctx, transport.ImapConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
				Username: "owner@example.invalid", AccessToken: "imap-fixture-token", OAuthRevision: 9})
			if closeErr := client.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if test.reject || !test.offered {
				if transport.ErrorCode(err) != transport.CodeIMAPAuthFailed || strings.Contains(err.Error(), "imap-fixture-token") {
					t.Fatalf("unexpected authentication rejection: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-peer:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func runIMAPXOAUTH2Peer(listener net.Listener, offered, initial, reject bool) (resultErr error) {
	connection, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() {
		if err := connection.Close(); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if err := connection.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		return err
	}
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "* OK fixture\r\n"); err != nil {
		return err
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return err
	}
	tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
	if command != "CAPABILITY" {
		return fmt.Errorf("peer expected capability discovery before authenticating")
	}
	capabilities := "IMAP4rev1"
	if offered {
		capabilities += " AUTH=XOAUTH2"
	}
	if initial {
		capabilities += " SASL-IR"
	}
	if _, err := fmt.Fprintf(connection, "* CAPABILITY %s\r\n%s OK capability\r\n", capabilities, tag); err != nil {
		return err
	}
	line, err = reader.ReadString('\n')
	if !offered {
		if err == io.EOF && line == "" {
			return nil
		}
		return fmt.Errorf("authentication was attempted without XOAUTH2")
	}
	if err != nil {
		return err
	}
	words := strings.Fields(line)
	if len(words) < 3 || words[1] != "AUTHENTICATE" || words[2] != "XOAUTH2" || (len(words) == 4) != initial {
		return fmt.Errorf("peer received an unexpected authentication mechanism or SASL response")
	}
	var encoded string
	if initial {
		encoded = words[3]
	} else {
		if _, err := io.WriteString(connection, "+ \r\n"); err != nil {
			return err
		}
		encoded, err = reader.ReadString('\n')
		if err != nil {
			return err
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || string(decoded) != "user=owner@example.invalid\x01auth=Bearer imap-fixture-token\x01\x01" {
		return fmt.Errorf("peer did not receive the exact XOAUTH2 SASL response")
	}
	if reject {
		if _, err := io.WriteString(connection, "+ eyJzdGF0dXMiOiI0MDEifQ==\r\n"); err != nil {
			return err
		}
		ack, err := reader.ReadString('\n')
		if err != nil || ack != "\r\n" {
			return fmt.Errorf("peer did not receive an empty challenge acknowledgment")
		}
		_, err = fmt.Fprintf(connection, "%s NO imap-fixture-token\r\n", words[0])
		return err
	}
	if _, err := fmt.Fprintf(connection, "%s OK [CAPABILITY IMAP4rev1] authenticated\r\n", words[0]); err != nil {
		return err
	}
	line, err = reader.ReadString('\n')
	if err != nil {
		return err
	}
	tag, command, _ = strings.Cut(strings.TrimSpace(line), " ")
	if command != "LOGOUT" {
		return fmt.Errorf("the authenticated probe performed an unexpected mailbox action")
	}
	if _, err := fmt.Fprintf(connection, "* BYE fixture\r\n%s OK logout\r\n", tag); err != nil {
		return err
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return fmt.Errorf("probe did not close the TLS session after logout: %v", err)
	}
	return nil
}
