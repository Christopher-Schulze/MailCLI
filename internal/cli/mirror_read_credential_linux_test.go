//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"fmt"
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

type countingReadStore struct {
	reads atomic.Int64
}

func (store *countingReadStore) Read(context.Context, credentials.Slot, bool) (credentials.Record, error) {
	store.reads.Add(1)
	return credentials.Record{Revision: 1, Value: credentials.Value{Password: "fixture IMAP password"}}, nil
}

func (store *countingReadStore) Replace(context.Context, credentials.Slot, uint64, credentials.Value, bool) (credentials.Record, error) {
	return credentials.Record{}, fmt.Errorf("unexpected credential replacement")
}

func (store *countingReadStore) Delete(context.Context, credentials.Slot, uint64, bool) error {
	return fmt.Errorf("unexpected credential deletion")
}

func TestLinuxReadTransportAsksForOAuthAccessPerConnectionAndCachesOnlyPasswords(t *testing.T) {
	clientID := linuxGoogleOAuthClientID
	openBackend, refresh := linuxOpenReadBackend, linuxRefreshOAuthAccess
	t.Cleanup(func() {
		linuxGoogleOAuthClientID, linuxOpenReadBackend, linuxRefreshOAuthAccess = clientID, openBackend, refresh
	})
	linuxGoogleOAuthClientID = "packaged-fixture.apps.googleusercontent.com"
	root := t.TempDir()
	paths := statepaths.Paths{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"), State: filepath.Join(root, "state")}
	store := &countingReadStore{}
	var opens, refreshes atomic.Int64
	linuxOpenReadBackend = func(context.Context, statepaths.Paths, accounts.Account, int, bool, bool) (credentials.Store, error) {
		opens.Add(1)
		return store, nil
	}
	linuxRefreshOAuthAccess = func(_ context.Context, _ statepaths.Paths, backend credentials.Store, _ accounts.Account,
		protocol credentials.Protocol, provider mailoauth.Provider, _ bool) (credentials.OAuthAccess, error) {
		if backend != store || protocol != credentials.IMAP || provider.Name() != mailoauth.Google {
			return credentials.OAuthAccess{}, fmt.Errorf("unexpected refresh input")
		}
		call := refreshes.Add(1)
		return credentials.OAuthAccess{Token: fmt.Sprintf("access-%d", call), Revision: uint64(call), Expiry: time.Now().Add(time.Hour)}, nil
	}

	oauth := accounts.Account{ID: "33333333-3333-4333-8333-333333333333", Revision: 4, Enabled: true, DisplayName: "OAuth fixture",
		PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"},
		CredentialBackend: accounts.CredentialSecretService,
		IMAP: &accounts.Endpoint{Host: "imap.gmail.com", Port: 993, TLSMode: accounts.TLSImplicit, Username: "owner@example.org",
			AuthMethod: accounts.AuthOAuth, CredentialID: "fixture-oauth"}}
	access := &linuxReadAccess{unlock: -1}
	ctx := context.WithValue(t.Context(), linuxReadAccessKey{}, access)
	for want := 1; want <= 3; want++ {
		config, err := ConfigureLinuxReadTransport(ctx, paths, oauth)
		if err != nil {
			t.Fatal(err)
		}
		if config.AccessToken != fmt.Sprintf("access-%d", want) || config.OAuthRevision != uint64(want) {
			t.Fatalf("connection %d reused a cached token: %q revision %d", want, config.AccessToken, config.OAuthRevision)
		}
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if config, err := ConfigureLinuxReadTransport(ctx, paths, oauth); err != nil || config.AccessToken == "" {
				t.Errorf("concurrent OAuth connection failed: %v", err)
			}
		})
	}
	group.Wait()
	if opens.Load() != 1 || refreshes.Load() != 11 {
		t.Fatalf("OAuth connections opened the backend %d times and asked for access %d times; want 1 and 11", opens.Load(), refreshes.Load())
	}
	access.configs.Range(func(_, value any) bool {
		if entry := value.(*linuxReadCredential); entry.config.AccessToken != "" || entry.config.OAuthRevision != 0 {
			t.Fatal("the invocation cache holds an OAuth access token")
		}
		return true
	})

	password := accounts.Account{ID: "44444444-4444-4444-8444-444444444444", Revision: 2, Enabled: true, DisplayName: "Password fixture",
		PrimarySender: "reader@example.org", SenderAliases: []string{"reader@example.org"},
		CredentialBackend: accounts.CredentialSecretService,
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit, Username: "reader",
			AuthMethod: accounts.AuthPassword, CredentialID: "fixture-password"}}
	for range 3 {
		config, err := ConfigureLinuxReadTransport(ctx, paths, password)
		if err != nil || config.Password != "fixture IMAP password" {
			t.Fatalf("password connection failed: %v", err)
		}
	}
	if opens.Load() != 2 || store.reads.Load() != 1 || refreshes.Load() != 11 {
		t.Fatalf("password connections opened %d backends with %d reads and %d refreshes; want 2, 1 and 11",
			opens.Load(), store.reads.Load(), refreshes.Load())
	}
}

// A deadline that ends one caller's credential lookup is not cached: a later
// lookup of the same invocation with a live context resolves anew.
func TestLinuxReadTransportDoesNotCacheContextFailures(t *testing.T) {
	openBackend := linuxOpenReadBackend
	t.Cleanup(func() { linuxOpenReadBackend = openBackend })
	root := t.TempDir()
	paths := statepaths.Paths{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"), State: filepath.Join(root, "state")}
	store := &countingReadStore{}
	var opens atomic.Int64
	linuxOpenReadBackend = func(ctx context.Context, _ statepaths.Paths, _ accounts.Account, _ int, _ bool, _ bool) (credentials.Store, error) {
		if opens.Add(1) == 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return store, nil
	}
	password := accounts.Account{ID: "44444444-4444-4444-8444-444444444444", Revision: 2, Enabled: true, DisplayName: "Password fixture",
		PrimarySender: "reader@example.org", SenderAliases: []string{"reader@example.org"},
		CredentialBackend: accounts.CredentialSecretService,
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit, Username: "reader",
			AuthMethod: accounts.AuthPassword, CredentialID: "fixture-password"}}
	ctx := context.WithValue(t.Context(), linuxReadAccessKey{}, &linuxReadAccess{unlock: -1})
	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := ConfigureLinuxReadTransport(short, paths, password); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first lookup = %v, want its deadline", err)
	}
	config, err := ConfigureLinuxReadTransport(ctx, paths, password)
	if err != nil || config.Password != "fixture IMAP password" || opens.Load() != 2 {
		t.Fatalf("lookup after a deadline = %v (opens %d), want a fresh resolution", err, opens.Load())
	}
}
