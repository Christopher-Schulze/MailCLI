package smtpclient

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
	"net/textproto"
	"strings"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestProbeXOAUTH2SeparatesSMTPPolicyFromTokenData(t *testing.T) {
	for _, test := range []struct {
		name            string
		offered, policy bool
	}{
		{"authenticated without submission", true, false},
		{"submission policy denied", true, true},
		{"refuse password-only server", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			certificate := selfSignedCert(t)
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
			go func() { peer <- runSMTPXOAUTH2Peer(listener, test.offered, test.policy) }()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			err = New(WithTLSConfig(&tls.Config{RootCAs: roots})).Probe(ctx, transport.SubmitConfig{Host: "127.0.0.1",
				Port: listener.Addr().(*net.TCPAddr).Port, Username: "owner@example.invalid", AccessToken: "smtp-fixture-token", ImplicitTLS: true})
			if test.policy || !test.offered {
				if transport.ErrorCode(err) != transport.CodeSMTPAuthFailed || strings.Contains(err.Error(), "smtp-fixture-token") {
					t.Fatalf("invalid SMTP authentication evidence: %v", err)
				}
				var reply *textproto.Error
				if test.policy && (!errors.As(err, &reply) || !strings.HasPrefix(reply.Msg, "5.7.139 ") || strings.Contains(reply.Msg, "smtp-fixture-token")) {
					t.Fatal("SMTP policy evidence was absent or included bearer data")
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

func runSMTPXOAUTH2Peer(listener net.Listener, offered, policy bool) (resultErr error) {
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
	if _, err := io.WriteString(connection, "220 fixture\r\n"); err != nil {
		return err
	}
	line, err := reader.ReadString('\n')
	if err != nil || line != "EHLO [127.0.0.1]\r\n" {
		return fmt.Errorf("SMTP peer expected EHLO: %v", err)
	}
	mechanisms := "PLAIN"
	if offered {
		mechanisms += " XOAUTH2"
	}
	if _, err := fmt.Fprintf(connection, "250-fixture\r\n250 AUTH %s\r\n", mechanisms); err != nil {
		return err
	}
	line, err = reader.ReadString('\n')
	if !offered {
		if err == io.EOF && line == "" {
			return nil
		}
		return fmt.Errorf("SMTP authentication fell back to a different mechanism")
	}
	const prefix = "AUTH XOAUTH2 "
	if err != nil || !strings.HasPrefix(line, prefix) {
		return fmt.Errorf("SMTP peer expected XOAUTH2: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
	if err != nil || string(decoded) != "user=owner@example.invalid\x01auth=Bearer smtp-fixture-token\x01\x01" {
		return fmt.Errorf("SMTP peer did not receive the exact SASL response")
	}
	if policy {
		if _, err := io.WriteString(connection, "334 eyJzdGF0dXMiOiI0MDEifQ==\r\n"); err != nil {
			return err
		}
		ack, err := reader.ReadString('\n')
		if err != nil || ack != "\r\n" {
			return fmt.Errorf("SMTP peer expected an empty XOAUTH2 challenge response")
		}
		_, err = io.WriteString(connection, "535 5.7.139 smtp-fixture-token rejected\r\n")
		return err
	}
	if _, err := io.WriteString(connection, "235 2.7.0 accepted\r\n"); err != nil {
		return err
	}
	line, err = reader.ReadString('\n')
	if err != nil || line != "QUIT\r\n" {
		return fmt.Errorf("SMTP probe began another operation after authenticating: %v", err)
	}
	_, err = io.WriteString(connection, "221 bye\r\n")
	return err
}
