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
	"sync"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/transport"
)

// fixtureRenewer records renewal calls and answers with a scripted token or
// error.
type fixtureRenewer struct {
	mu       sync.Mutex
	rejected []string
	token    string
	err      error
}

func (renewer *fixtureRenewer) Renew(_ context.Context, rejected string) (string, error) {
	renewer.mu.Lock()
	defer renewer.mu.Unlock()
	renewer.rejected = append(renewer.rejected, rejected)
	return renewer.token, renewer.err
}

// TestXOAUTH2RejectedTokenRenewsOnce: a rejected access token is renewed
// once and the connection is dialed once more; a renewed token the server
// also rejects is reported without a further attempt, and a failed renewal
// is reported as such. No error exposes a token.
func TestXOAUTH2RejectedTokenRenewsOnce(t *testing.T) {
	renewalFailure := errors.New("fixture renewal failed")
	for _, test := range []struct {
		name            string
		accepted        string
		renewer         *fixtureRenewer
		wantErr         error
		wantCode        string
		wantConnections int
	}{
		{name: "renewed token accepted", accepted: "renewed-fixture-token", renewer: &fixtureRenewer{token: "renewed-fixture-token"}, wantConnections: 2},
		{name: "renewed token rejected", renewer: &fixtureRenewer{token: "renewed-fixture-token"}, wantCode: transport.CodeIMAPAuthFailed, wantConnections: 2},
		{name: "renewal fails", renewer: &fixtureRenewer{err: renewalFailure}, wantErr: renewalFailure, wantConnections: 1},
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
			var tokens []string
			var peer sync.WaitGroup
			peer.Go(func() {
				for {
					connection, err := listener.Accept()
					if err != nil {
						return
					}
					token, err := serveIMAPXOAUTH2Token(connection, test.accepted)
					tokens = append(tokens, token)
					if err != nil {
						t.Error(err)
					}
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			client := New()
			client.TLSConfig = &tls.Config{RootCAs: roots}
			err = client.Probe(ctx, transport.ImapConfig{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port,
				Username: "owner@example.invalid", AccessToken: "stale-fixture-token", OAuthRevision: 9, OAuthRenewer: test.renewer})
			closeErr := client.Close()
			if err := listener.Close(); err != nil {
				t.Error(err)
			}
			peer.Wait()
			if closeErr != nil {
				t.Fatal(closeErr)
			}
			switch {
			case test.wantErr != nil:
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("error = %v, want the renewal failure", err)
				}
			case test.wantCode != "":
				if transport.ErrorCode(err) != test.wantCode {
					t.Fatalf("error = %v, want %s", err, test.wantCode)
				}
			case err != nil:
				t.Fatal(err)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-token") {
				t.Fatalf("the error exposed an access token: %v", err)
			}
			if len(test.renewer.rejected) != 1 || test.renewer.rejected[0] != "stale-fixture-token" || len(tokens) != test.wantConnections {
				t.Fatalf("renewals %v over connections %v, want one renewal of the stale token and %d connections",
					test.renewer.rejected, tokens, test.wantConnections)
			}
			if test.wantConnections == 2 && tokens[1] != "renewed-fixture-token" {
				t.Fatalf("the second connection used %q, want the renewed token", tokens[1])
			}
		})
	}
}

// serveIMAPXOAUTH2Token serves one connection up to XOAUTH2 and returns the
// bearer token it received; it accepts only the given token and then
// expects LOGOUT.
func serveIMAPXOAUTH2Token(connection net.Conn, accepted string) (token string, resultErr error) {
	defer func() {
		// The client may close first after BYE or a rejection.
		if err := connection.Close(); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if err := connection.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
		return "", err
	}
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] fixture\r\n"); err != nil {
		return "", err
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	words := strings.Fields(line)
	if len(words) != 4 || words[1] != "AUTHENTICATE" || words[2] != "XOAUTH2" {
		return "", fmt.Errorf("peer expected an XOAUTH2 initial response, got %q", line)
	}
	decoded, err := base64.StdEncoding.DecodeString(words[3])
	if err != nil {
		return "", err
	}
	_, bearer, found := strings.Cut(string(decoded), "auth=Bearer ")
	token, _, _ = strings.Cut(bearer, "\x01")
	if !found || token == "" {
		return "", fmt.Errorf("peer did not receive a bearer token")
	}
	if token != accepted {
		_, err := fmt.Fprintf(connection, "%s NO [AUTHENTICATIONFAILED] invalid credentials\r\n", words[0])
		return token, err
	}
	if _, err := fmt.Fprintf(connection, "%s OK [CAPABILITY IMAP4rev1] authenticated\r\n", words[0]); err != nil {
		return token, err
	}
	line, err = reader.ReadString('\n')
	if err != nil {
		return token, err
	}
	tag, command, _ := strings.Cut(strings.TrimSpace(line), " ")
	if command != "LOGOUT" {
		return token, fmt.Errorf("unexpected command after authentication: %q", line)
	}
	_, err = fmt.Fprintf(connection, "* BYE fixture\r\n%s OK logout\r\n", tag)
	return token, err
}
