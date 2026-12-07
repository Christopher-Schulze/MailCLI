//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailoauth"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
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
		protocol   credentials.Protocol
		refreshErr error
	}{
		{name: "IMAP refresh succeeds", protocol: credentials.IMAP},
		{name: "IMAP refresh fails", protocol: credentials.IMAP, refreshErr: refreshFailure},
		{name: "SMTP refresh succeeds", protocol: credentials.SMTP},
		{name: "SMTP refresh fails", protocol: credentials.SMTP, refreshErr: refreshFailure},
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
				if backend != store || protocol != test.protocol || interactive {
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
					AuthMethod: accounts.AuthOAuth, CredentialID: "fixture-oauth"},
				SMTP: &accounts.Endpoint{Host: "smtp.gmail.com", Port: 465, TLSMode: accounts.TLSImplicit, Username: "owner@example.org",
					AuthMethod: accounts.AuthOAuth, CredentialID: "fixture-oauth"}}
			renewer := newLinuxOAuthRenewer(paths, profile, test.protocol, mailoauth.Provider{}, store)
			if renewer.vault != nil {
				t.Fatal("a backend that is not a vault was kept for the renewal")
			}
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

// A service vault unlocked once through an inherited pipe renews a rejected
// token through that same vault: the renewal opens no backend, the rejected
// token leaves the real vault record, and the pipe, read once at the start,
// could not unlock a second backend. A Secret Service backend is not kept.
func TestLinuxOAuthRenewalReusesTheDescriptorUnlockedVault(t *testing.T) {
	clientID, openBackend, refresh := linuxGoogleOAuthClientID, linuxOpenReadBackend, linuxRefreshOAuthAccess
	t.Cleanup(func() {
		linuxGoogleOAuthClientID, linuxOpenReadBackend, linuxRefreshOAuthAccess = clientID, openBackend, refresh
	})
	linuxGoogleOAuthClientID = "packaged-fixture.apps.googleusercontent.com"
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	paths := statepaths.Paths{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"), State: filepath.Join(root, "state")}
	endpoint := func(host string, port int, credentialID string) *accounts.Endpoint {
		return &accounts.Endpoint{Host: host, Port: port, TLSMode: accounts.TLSImplicit, Username: "owner@example.org",
			AuthMethod: accounts.AuthOAuth, CredentialID: credentialID}
	}
	profile := accounts.Account{ID: "66666666-6666-4666-8666-666666666666", Revision: 1, Enabled: true, DisplayName: "Vault OAuth fixture",
		PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"}, CredentialBackend: accounts.CredentialVault,
		Vault: &accounts.VaultSettings{Mode: accounts.VaultService, Recipient: public},
		IMAP:  endpoint("imap.gmail.com", 993, "fixture-oauth-imap"), SMTP: endpoint("smtp.gmail.com", 465, "fixture-oauth-smtp")}
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	seed := credentials.NewVault(paths, keys)
	for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
		slot, err := credentials.SlotFor(profile, protocol)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := seed.Replace(t.Context(), slot, 0, credentials.Value{OAuth: &credentials.OAuthGrant{Provider: "google",
			ClientID: "packaged-fixture.apps.googleusercontent.com", RefreshToken: "fixture-refresh", Scopes: []string{"https://mail.google.com/"},
			Access: &credentials.OAuthStoredAccess{Token: "rejected-fixture-token", Expiry: time.Now().Add(time.Hour),
				Scopes: []string{"https://mail.google.com/"}}}}, false); err != nil {
			t.Fatal(err)
		}
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	if _, err := writer.WriteString(private + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	unlock := int(reader.Fd())
	if _, err := unix.FcntlInt(uintptr(unlock), unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	ctx, closeScope := WithLinuxCredentialScope(t.Context())
	t.Cleanup(func() { _ = closeScope() })
	if err := captureLinuxCredentialInputs(ctx, unlock); err != nil {
		t.Fatal(err)
	}
	backend, err := openLinuxCredentialBackend(ctx, paths, profile, unlock, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openLinuxCredentialBackend(ctx, paths, profile, unlock, false, false); err == nil {
		t.Fatal("the unlock pipe opened a second vault; the fixture does not prove a one-shot descriptor")
	}

	var opens, refreshes atomic.Int32
	linuxOpenReadBackend = func(context.Context, statepaths.Paths, accounts.Account, int, bool, bool) (credentials.Store, error) {
		opens.Add(1)
		return nil, credentials.ErrUnlockRequired
	}
	linuxRefreshOAuthAccess = func(ctx context.Context, _ statepaths.Paths, store credentials.Store, profile accounts.Account,
		protocol credentials.Protocol, _ mailoauth.Provider, interactive bool) (credentials.OAuthAccess, error) {
		refreshes.Add(1)
		slot, err := credentials.SlotFor(profile, protocol)
		if err != nil || store != backend || interactive {
			return credentials.OAuthAccess{}, errors.Join(errors.New("unexpected refresh input"), err)
		}
		record, err := store.Read(ctx, slot, false)
		if err != nil {
			return credentials.OAuthAccess{}, err
		}
		if access := record.Value.OAuth.Access; access != nil {
			return credentials.OAuthAccess{Token: access.Token, Revision: record.Revision, Expiry: access.Expiry}, nil
		}
		return credentials.OAuthAccess{Token: "renewed-fixture-token", Revision: record.Revision + 1, Expiry: time.Now().Add(time.Hour)}, nil
	}
	config, err := linuxMirrorIMAPConfig(ctx, paths, profile, backend, false)
	if err != nil || config.AccessToken != "rejected-fixture-token" {
		t.Fatalf("IMAP configuration: token %q, %v", config.AccessToken, err)
	}
	if err := closeLinuxCredentialBackend(backend); err != nil {
		t.Fatal(err)
	}
	renewers := map[credentials.Protocol]transport.OAuthRenewer{
		credentials.IMAP: config.OAuthRenewer,
		credentials.SMTP: newLinuxOAuthRenewer(paths, profile, credentials.SMTP, mailoauth.Provider{}, backend),
	}
	for protocol, renewer := range renewers {
		token, err := renewer.Renew(ctx, "rejected-fixture-token")
		if err != nil || token != "renewed-fixture-token" {
			t.Fatalf("%s renewal: token %q, %v", protocol, token, err)
		}
		slot, err := credentials.SlotFor(profile, protocol)
		if err != nil {
			t.Fatal(err)
		}
		record, err := seed.Read(t.Context(), slot, false)
		if err != nil || record.Value.OAuth == nil || record.Value.OAuth.Access != nil || record.Revision != 2 {
			t.Fatalf("%s renewal left the rejected token in the vault: revision %d, %v", protocol, record.Revision, err)
		}
	}
	if opens.Load() != 0 || refreshes.Load() != 3 {
		t.Fatalf("renewals opened %d backends and refreshed %d times; want 0 and 3", opens.Load(), refreshes.Load())
	}

	secretService := credentials.NewSecretService(paths)
	t.Cleanup(func() { _ = closeLinuxCredentialBackend(secretService) })
	profile.CredentialBackend, profile.Vault = accounts.CredentialSecretService, nil
	linuxRefreshOAuthAccess = func(context.Context, statepaths.Paths, credentials.Store, accounts.Account, credentials.Protocol,
		mailoauth.Provider, bool) (credentials.OAuthAccess, error) {
		return credentials.OAuthAccess{Token: "fixture-token", Revision: 1, Expiry: time.Now().Add(time.Hour)}, nil
	}
	config, err = linuxMirrorIMAPConfig(ctx, paths, profile, secretService, false)
	if err != nil {
		t.Fatal(err)
	}
	if renewer, ok := config.OAuthRenewer.(*linuxOAuthRenewer); !ok || renewer.vault != nil {
		t.Fatalf("a Secret Service backend was kept for the renewal: %T", config.OAuthRenewer)
	}
}
