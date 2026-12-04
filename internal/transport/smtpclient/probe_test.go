package smtpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/textproto"
	"strings"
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
		skipVerify bool
		expired    bool
		refuseTLS  bool
		serverName string
		rejectAuth bool
		authReply  string
		wantAuth   int
		wantCode   string
	}{
		{name: "implicit TLS", implicit: true, wantAuth: 1},
		{name: "required STARTTLS", wantAuth: 1},
		{name: "missing STARTTLS", noUpgrade: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "untrusted implicit TLS", implicit: true, untrusted: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "unverified implicit TLS", implicit: true, skipVerify: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "expired certificate", implicit: true, expired: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "wrong upgraded identity", serverName: "wrong.example", wantCode: transport.CodeSMTPTLSFailed},
		{name: "advertised STARTTLS refused", refuseTLS: true, wantCode: transport.CodeSMTPTLSFailed},
		{name: "auth denied", rejectAuth: true, wantAuth: 1, wantCode: transport.CodeSMTPAuthFailed},
		{name: "auth temporarily unavailable", rejectAuth: true, authReply: "454 4.7.0 Temporary authentication failure", wantAuth: 1,
			wantCode: transport.CodeSMTPAuthUnavailable},
		{name: "auth permanently rejected", rejectAuth: true, authReply: "535 5.7.8 Authentication credentials invalid", wantAuth: 1,
			wantCode: transport.CodeSMTPAuthFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
				s.implicitTLS, s.noStartTLS, s.authFail = test.implicit, test.noUpgrade, test.rejectAuth
				s.authFailReply = test.authReply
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
			tlsConfig := &tls.Config{ServerName: test.serverName, RootCAs: roots, InsecureSkipVerify: test.skipVerify}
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

func TestPasswordAuthenticationMechanisms(t *testing.T) {
	for _, test := range []struct {
		name, advertised, mechanism, code string
		loginResponses                    int
		refuse, premature, extra          bool
	}{
		{name: "standard PLAIN", advertised: "AUTH PLAIN", mechanism: "PLAIN"},
		{name: "legacy PLAIN", advertised: "AUTH=PLAIN", mechanism: "PLAIN"},
		{name: "standard LOGIN", advertised: "AUTH login", mechanism: "LOGIN", loginResponses: 2},
		{name: "legacy LOGIN", advertised: "AUTH=LOGIN", mechanism: "LOGIN", loginResponses: 2},
		{name: "PLAIN preferred", advertised: "AUTH LOGIN PLAIN", mechanism: "PLAIN"},
		{name: "legacy list prefers PLAIN", advertised: "AUTH=LOGIN PLAIN", mechanism: "PLAIN"},
		{name: "no advertisement", mechanism: "PLAIN"},
		{name: "unrelated mechanism", advertised: "AUTH XOAUTH2", mechanism: "PLAIN"},
		{name: "PLAIN refusal", advertised: "AUTH LOGIN PLAIN", mechanism: "PLAIN", code: transport.CodeSMTPAuthFailed, refuse: true},
		{name: "LOGIN policy refusal", advertised: "AUTH LOGIN", mechanism: "LOGIN", loginResponses: 2, code: transport.CodeSMTPAuthFailed, refuse: true},
		{name: "premature LOGIN success", advertised: "AUTH LOGIN", mechanism: "LOGIN", code: transport.CodeSMTPAuthFailed, premature: true},
		{name: "extra LOGIN challenge", advertised: "AUTH LOGIN", mechanism: "LOGIN", loginResponses: 2, code: transport.CodeSMTPAuthFailed, extra: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, operation := range []string{"probe", "submit"} {
				t.Run(operation, func(t *testing.T) {
					server := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
						s.authAdvertisement = test.advertised
						s.implicitTLS = operation == "submit"
						s.authFail, s.loginPrematureSuccess, s.loginExtraChallenge = test.refuse, test.premature, test.extra
					})
					cfg := transport.SubmitConfig{Host: server.host(), Port: server.port(), Username: server.authUser,
						Password: server.authPass, ImplicitTLS: server.implicitTLS}
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					client := server.client()
					var err error
					wantData := 0
					if operation == "submit" {
						_, err = client.Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
						if test.code == "" {
							wantData = 1
						}
					} else {
						err = client.Probe(ctx, cfg)
					}
					if code := transport.ErrorCode(err); code != test.code || (err == nil) != (test.code == "") {
						t.Fatalf("error code = %q, want %q in %v", code, test.code, err)
					}
					if err != nil && strings.Contains(err.Error(), cfg.Password) {
						t.Fatal("authentication error included the password")
					}
					if test.refuse && test.mechanism == "LOGIN" {
						var reply *textproto.Error
						if !errors.As(err, &reply) || reply.Code != 535 || reply.Msg != "5.7.139 policy rejected authenticated submission" {
							t.Fatal("authentication error lost the redacted provider policy status")
						}
					}
					server.mu.Lock()
					defer server.mu.Unlock()
					if server.authCalls != 1 || server.secureAuth != 1 || server.authMechanism != test.mechanism ||
						server.loginResponses != test.loginResponses || server.dataCalls != wantData || (server.mailCommand != "") != (wantData == 1) {
						t.Fatalf("unexpected SMTP effects: auth=%d secure=%d mechanism=%q LOGIN responses=%d MAIL=%t DATA=%d",
							server.authCalls, server.secureAuth, server.authMechanism, server.loginResponses, server.mailCommand != "", server.dataCalls)
					}
				})
			}
		})
	}
}
