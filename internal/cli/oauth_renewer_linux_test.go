//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailoauth"
	"mailcli/internal/statepaths"
)

// storedAccessStore holds one OAuth grant with a stored access token and
// records every replacement.
type storedAccessStore struct {
	mu       sync.Mutex
	grant    credentials.OAuthGrant
	replaced []credentials.Value
}

func (store *storedAccessStore) Read(context.Context, credentials.Slot, bool) (credentials.Record, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	grant := store.grant
	return credentials.Record{Revision: uint64(1 + len(store.replaced)), Value: credentials.Value{OAuth: &grant}}, nil
}

func (store *storedAccessStore) Replace(_ context.Context, _ credentials.Slot, _ uint64, value credentials.Value, _ bool) (credentials.Record, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.replaced = append(store.replaced, value)
	store.grant = *value.OAuth
	return credentials.Record{Revision: uint64(1 + len(store.replaced)), Value: value}, nil
}

func (store *storedAccessStore) Delete(context.Context, credentials.Slot, uint64, bool) error {
	return errors.New("unexpected credential deletion")
}

// The renewer drops the rejected token from the store and refreshes once;
// a second call, as after a second rejection, returns the same token or
// error without another refresh, so a rejected renewal cannot loop.
func TestLinuxOAuthRenewerRefreshesOnce(t *testing.T) {
	openBackend, refresh := linuxOpenReadBackend, linuxRefreshOAuthAccess
	t.Cleanup(func() { linuxOpenReadBackend, linuxRefreshOAuthAccess = openBackend, refresh })
	refreshFailure := &mailoauth.Error{Code: mailoauth.CodeReauthorizationRequired, Message: "fixture rejected grant"}
	for _, test := range []struct {
		name       string
		refreshErr error
	}{
		{name: "refresh succeeds"},
		{name: "refresh fails", refreshErr: refreshFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			paths := statepaths.Paths{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"), State: filepath.Join(root, "state")}
			store := &storedAccessStore{grant: credentials.OAuthGrant{Provider: "google", ClientID: "fixture.apps.googleusercontent.com",
				RefreshToken: "fixture-refresh", Scopes: []string{"https://mail.google.com/"},
				Access: &credentials.OAuthStoredAccess{Token: "rejected-fixture-token", Expiry: time.Now().Add(time.Hour), Scopes: []string{"https://mail.google.com/"}}}}
			var opens, refreshes atomic.Int32
			linuxOpenReadBackend = func(_ context.Context, _ statepaths.Paths, _ accounts.Account, unlock int, interactive, _ bool) (credentials.Store, error) {
				if unlock != -1 || interactive {
					return nil, errors.New("renewal opened an interactive or descriptor-bound backend")
				}
				opens.Add(1)
				return store, nil
			}
			linuxRefreshOAuthAccess = func(_ context.Context, _ statepaths.Paths, backend credentials.Store, _ accounts.Account,
				protocol credentials.Protocol, _ mailoauth.Provider, interactive bool) (credentials.OAuthAccess, error) {
				refreshes.Add(1)
				if backend != store || protocol != credentials.IMAP || interactive {
					return credentials.OAuthAccess{}, errors.New("unexpected refresh input")
				}
				if store.grant.Access != nil {
					return credentials.OAuthAccess{}, errors.New("the refresh still saw the rejected token")
				}
				if test.refreshErr != nil {
					return credentials.OAuthAccess{}, test.refreshErr
				}
				return credentials.OAuthAccess{Token: "renewed-fixture-token", Revision: 3, Expiry: time.Now().Add(time.Hour)}, nil
			}
			profile := accounts.Account{ID: "55555555-5555-4555-8555-555555555555", Revision: 2, Enabled: true, DisplayName: "OAuth fixture",
				PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"}, CredentialBackend: accounts.CredentialSecretService,
				IMAP: &accounts.Endpoint{Host: "imap.gmail.com", Port: 993, TLSMode: accounts.TLSImplicit, Username: "owner@example.org",
					AuthMethod: accounts.AuthOAuth, CredentialID: "fixture-oauth"}}
			renewer := &linuxOAuthRenewer{paths: paths, profile: profile, protocol: credentials.IMAP}
			for call := range 2 {
				token, err := renewer.Renew(t.Context(), "rejected-fixture-token")
				if test.refreshErr == nil && (err != nil || token != "renewed-fixture-token") ||
					test.refreshErr != nil && (!errors.Is(err, test.refreshErr) && errorCode(err) != mailoauth.CodeReauthorizationRequired || token != "") {
					t.Fatalf("call %d: token %q, %v", call, token, err)
				}
			}
			if opens.Load() != 1 || refreshes.Load() != 1 || len(store.replaced) != 1 || store.replaced[0].OAuth.Access != nil {
				t.Fatalf("renewal opened %d backends, refreshed %d times and wrote %d records; want one each, dropping the token",
					opens.Load(), refreshes.Load(), len(store.replaced))
			}
		})
	}
}
