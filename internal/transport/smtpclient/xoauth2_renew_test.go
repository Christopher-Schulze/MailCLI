package smtpclient

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mailcli/internal/transport"
)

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

// TestSMTPXOAUTH2RejectedTokenRenewsOnce: a rejected access token is renewed
// once and the session is opened once more; a renewed token the server also
// rejects is reported without a further attempt, and a failed renewal is
// reported as such. No error exposes a token.
func TestSMTPXOAUTH2RejectedTokenRenewsOnce(t *testing.T) {
	renewalFailure := errors.New("fixture renewal failed")
	for _, test := range []struct {
		name       string
		accepted   string
		renewer    *fixtureRenewer
		wantErr    error
		wantCode   string
		wantTokens []string
	}{
		{name: "renewed token accepted", accepted: "renewed-fixture-token", renewer: &fixtureRenewer{token: "renewed-fixture-token"},
			wantTokens: []string{"stale-fixture-token", "renewed-fixture-token"}},
		{name: "renewed token rejected", renewer: &fixtureRenewer{token: "renewed-fixture-token"}, wantCode: transport.CodeSMTPAuthFailed,
			wantTokens: []string{"stale-fixture-token", "renewed-fixture-token"}},
		{name: "renewal fails", renewer: &fixtureRenewer{err: renewalFailure}, wantErr: renewalFailure,
			wantTokens: []string{"stale-fixture-token"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
				s.authAdvertisement, s.oauthAccepted = "AUTH XOAUTH2", test.accepted
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := server.client().Probe(ctx, transport.SubmitConfig{Host: server.host(), Port: server.port(), Username: server.authUser,
				AccessToken: "stale-fixture-token", OAuthRenewer: test.renewer})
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
			server.mu.Lock()
			tokens := slices.Clone(server.oauthTokens)
			server.mu.Unlock()
			if len(test.renewer.rejected) != 1 || test.renewer.rejected[0] != "stale-fixture-token" || !slices.Equal(tokens, test.wantTokens) {
				t.Fatalf("renewals %v over authentications %v, want one renewal of the stale token and %v", test.renewer.rejected, tokens, test.wantTokens)
			}
		})
	}
}
