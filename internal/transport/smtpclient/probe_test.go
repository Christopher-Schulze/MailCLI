package smtpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestProbeAuthenticatesOnVerifiedTLSWithoutSubmitting(t *testing.T) {
	for _, test := range []struct {
		name       string
		implicit   bool
		noUpgrade  bool
		untrusted  bool
		expired    bool
		refuseTLS  bool
		serverName string
		rejectAuth bool
		wantAuth   int
		wantCode   string
	}{
		{name: "implicit TLS", implicit: true, wantAuth: 1},
		{name: "required STARTTLS", wantAuth: 1},
		{name: "missing STARTTLS", noUpgrade: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "untrusted implicit TLS", implicit: true, untrusted: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "expired certificate", implicit: true, expired: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "wrong upgraded identity", serverName: "wrong.example", wantCode: transport.CodeSMTPTLSFailed},
		{name: "advertised STARTTLS refused", refuseTLS: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "auth denied", rejectAuth: true, wantAuth: 1, wantCode: transport.CodeSMTPAuthFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
				s.implicitTLS, s.noStartTLS, s.authFail = test.implicit, test.noUpgrade, test.rejectAuth
				if test.refuseTLS {
					s.replyOverrides = map[string]string{"STARTTLS": "454 TLS unavailable"}
				}
			})
			roots := x509.NewCertPool()
			if !test.untrusted {
				certificate, err := x509.ParseCertificate(server.tlsCert.Certificate[0])
				if err != nil {
					t.Fatal(err)
				}
				roots.AddCert(certificate)
			}
			tlsConfig := &tls.Config{ServerName: test.serverName, RootCAs: roots}
			if test.expired {
				tlsConfig.Time = func() time.Time { return time.Now().Add(48 * time.Hour) }
			}
			client := New(WithTLSConfig(tlsConfig))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := client.Probe(ctx, transport.SubmitConfig{
				Host: server.host(), Port: server.port(), Username: server.authUser, Password: server.authPass, ImplicitTLS: test.implicit,
			})
			if code := transport.ErrorCode(err); code != test.wantCode || (err == nil) != (test.wantCode == "") {
				t.Fatalf("probe returned %s, error %v, expected %q", code, err, test.wantCode)
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if server.authCalls != test.wantAuth || server.secureAuth != test.wantAuth ||
				server.mailCommand != "" || len(server.rcpts) != 0 || server.dataCalls != 0 {
				t.Fatalf("unexpected probe effects: auth=%d, secure auth=%d, recipients=%d, data=%d",
					server.authCalls, server.secureAuth, len(server.rcpts), server.dataCalls)
			}
		})
	}
}
