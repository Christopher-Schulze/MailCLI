package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"mailcli/internal/accounts"
	"mailcli/internal/mailoauth"
	"mailcli/internal/statepaths"
)

const fixtureMailScope = "https://mail.google.com/"

// countingStore counts the credential writes of the wrapped backend.
type countingStore struct {
	Store
	replaces atomic.Int32
}

func (store *countingStore) Replace(ctx context.Context, slot Slot, expectedRevision uint64, value Value, interactive bool) (Record, error) {
	store.replaces.Add(1)
	return store.Store.Replace(ctx, slot, expectedRevision, value, interactive)
}

// oauthTokenFixture is a token endpoint that numbers its access tokens and
// answers with the scripted outcome of each request.
type oauthTokenFixture struct {
	requests atomic.Int32
	outcome  func(sequence int32) string
}

func (fixture *oauthTokenFixture) start(t *testing.T) func(context.Context, string) (*oauth2.Token, error) {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sequence := fixture.requests.Add(1)
		if err := request.ParseForm(); err != nil || request.Form.Get("refresh_token") != fixtureOAuthInitialRefresh {
			t.Error("the exchange did not use the saved refresh grant")
		}
		outcome := "accept"
		if fixture.outcome != nil {
			outcome = fixture.outcome(sequence)
		}
		writer.Header().Set("Content-Type", "application/json")
		switch outcome {
		case "invalid_grant":
			writer.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(writer).Encode(map[string]string{"error": "invalid_grant"}); err != nil {
				t.Error(err)
			}
		case "uncertain":
			writer.WriteHeader(http.StatusInternalServerError)
		default:
			payload := map[string]any{"access_token": fmt.Sprintf("synthetic-access-%d", sequence), "token_type": "Bearer", "expires_in": 3600}
			if err := json.NewEncoder(writer).Encode(payload); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(server.Close)
	return fixtureOAuthExchange(server.URL, server.Client())
}

func newStoredAccessVault(t *testing.T) (statepaths.Paths, *countingStore, accounts.Account, Slot) {
	t.Helper()
	paths := fixtureOAuthPaths(t.TempDir())
	public, identity, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(identity, public)
	if err != nil {
		t.Fatal(err)
	}
	store := &countingStore{Store: NewVault(paths, keys)}
	profile, slot := fixtureBoundOAuthCredential(t, paths, store.Store, accounts.CredentialVault)
	return paths, store, profile, slot
}

// invokeOAuthRefresh runs one refresh in its own invocation cache, as one
// command does.
func invokeOAuthRefresh(t *testing.T, paths statepaths.Paths, store Store, profile accounts.Account, slot Slot,
	exchange func(context.Context, string) (*oauth2.Token, error)) (OAuthAccess, error) {
	t.Helper()
	ctx, clearAccess := WithOAuthAccessCache(t.Context())
	defer clearAccess()
	return refreshOAuth(ctx, paths, store, profile, slot, false, matchesOAuthFixture, exchange, fixtureMailScope)
}

func writeStoredGrant(t *testing.T, store Store, slot Slot, mutate func(*OAuthGrant)) {
	t.Helper()
	record, err := store.Read(t.Context(), slot, false)
	if err != nil {
		t.Fatal(err)
	}
	grant := *record.Value.OAuth
	mutate(&grant)
	if _, err := store.Replace(t.Context(), slot, record.Revision, Value{OAuth: &grant}, false); err != nil {
		t.Fatal(err)
	}
}

// Three invocations within the token lifetime contact the provider once and
// write the credential store only during that one refresh (the pending
// marker and the result); the later invocations neither exchange nor write.
func TestVaultOAuthStoredAccessServesLaterInvocations(t *testing.T) {
	paths, store, profile, slot := newStoredAccessVault(t)
	var fixture oauthTokenFixture
	exchange := fixture.start(t)
	for invocation := range 3 {
		access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange)
		if err != nil || access.Token != "synthetic-access-1" {
			t.Fatalf("invocation %d: token %q, %v", invocation, access.Token, err)
		}
	}
	if fixture.requests.Load() != 1 || store.replaces.Load() != 2 {
		t.Fatalf("three invocations made %d provider requests and %d credential writes, want 1 and 2", fixture.requests.Load(), store.replaces.Load())
	}
	record, err := store.Read(t.Context(), slot, false)
	if err != nil || record.Value.OAuth.Access == nil || record.Value.OAuth.Access.ProfileRevision != profile.Revision ||
		!record.Value.OAuth.Access.Expiry.After(time.Now().Add(50*time.Minute)) {
		t.Fatalf("the refresh did not store its access token with expiry and profile revision: %+v, %v", record.Value.OAuth, err)
	}
}

// A stored token inside the reuse margin, issued for other scopes or under
// another profile revision is refreshed instead; a changed registration is
// refused without returning the stored token.
func TestVaultOAuthStoredAccessIsNotReusedOutsideItsBinding(t *testing.T) {
	for _, test := range []struct {
		name   string
		stored OAuthStoredAccess
	}{
		{name: "inside the reuse margin", stored: OAuthStoredAccess{Expiry: time.Now().Add(30 * time.Second), Scopes: []string{fixtureMailScope}}},
		{name: "other scopes", stored: OAuthStoredAccess{Expiry: time.Now().Add(time.Hour), Scopes: []string{"fixture-other-scope"}}},
		{name: "other profile revision", stored: OAuthStoredAccess{Expiry: time.Now().Add(time.Hour), Scopes: []string{fixtureMailScope}, ProfileRevision: 99}},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths, store, profile, slot := newStoredAccessVault(t)
			stored := test.stored
			stored.Token = "synthetic-stale-access"
			if stored.ProfileRevision == 0 {
				stored.ProfileRevision = profile.Revision
			}
			writeStoredGrant(t, store, slot, func(grant *OAuthGrant) { grant.Access = &stored })
			var fixture oauthTokenFixture
			access, err := invokeOAuthRefresh(t, paths, store, profile, slot, fixture.start(t))
			if err != nil || access.Token != "synthetic-access-1" || fixture.requests.Load() != 1 {
				t.Fatalf("token %q after %d requests, %v; want a refresh", access.Token, fixture.requests.Load(), err)
			}
		})
	}
	t.Run("changed registration", func(t *testing.T) {
		paths, store, profile, slot := newStoredAccessVault(t)
		var fixture oauthTokenFixture
		exchange := fixture.start(t)
		if _, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange); err != nil {
			t.Fatal(err)
		}
		ctx, clearAccess := WithOAuthAccessCache(t.Context())
		defer clearAccess()
		access, err := refreshOAuth(ctx, paths, store, profile, slot, false, func(*OAuthGrant) bool { return false }, exchange, fixtureMailScope)
		var refused *mailoauth.Error
		if !errors.As(err, &refused) || refused.Code != mailoauth.CodeReauthorizationRequired || access.Token != "" || fixture.requests.Load() != 1 {
			t.Fatalf("another registration received %q, %v", access.Token, err)
		}
	})
}

// A new authorization writes a grant without a stored token, and removal
// deletes the credential, so neither can serve the old access token.
func TestVaultOAuthAuthorizeAndRemoveDropTheStoredAccess(t *testing.T) {
	paths, store, profile, slot := newStoredAccessVault(t)
	var fixture oauthTokenFixture
	exchange := fixture.start(t)
	if _, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange); err != nil {
		t.Fatal(err)
	}
	record, err := store.Read(t.Context(), slot, false)
	if err != nil {
		t.Fatal(err)
	}
	authorized := OAuthGrant{Provider: "google", ClientID: "fixture.apps.googleusercontent.com", Issuer: "https://accounts.google.com",
		RefreshToken: fixtureOAuthInitialRefresh, Scopes: []string{fixtureMailScope}}
	if _, err := store.Replace(t.Context(), slot, record.Revision, Value{OAuth: &authorized}, false); err != nil {
		t.Fatal(err)
	}
	access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange)
	if err != nil || access.Token != "synthetic-access-2" || fixture.requests.Load() != 2 {
		t.Fatalf("a new authorization served the old token: %q, %v", access.Token, err)
	}
	record, err = store.Read(t.Context(), slot, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), slot, record.Revision, false); err != nil {
		t.Fatal(err)
	}
	if access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange); err == nil || access.Token != "" || fixture.requests.Load() != 2 {
		t.Fatalf("a removed credential served %q, %v", access.Token, err)
	}
}

// A grant left pending by an exchange without a recorded outcome is
// exchanged again under the lock: an accepting provider makes it ready, a
// definitive rejection invalidates it, and a second uncertain outcome keeps
// it pending and retryable until a later attempt succeeds.
func TestVaultOAuthPendingGrantIsRetried(t *testing.T) {
	for _, test := range []struct {
		name      string
		outcomes  []string
		wantCode  string
		wantState oauthRefreshState
	}{
		{name: "provider accepts", outcomes: []string{"accept"}, wantState: oauthRefreshReady},
		{name: "provider rejects the grant", outcomes: []string{"invalid_grant"}, wantCode: mailoauth.CodeReauthorizationRequired, wantState: oauthRefreshInvalid},
		{name: "retry stays uncertain", outcomes: []string{"uncertain"}, wantCode: mailoauth.CodeUncertain, wantState: oauthRefreshPending},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths, store, profile, slot := newStoredAccessVault(t)
			writeStoredGrant(t, store, slot, func(grant *OAuthGrant) { grant.RefreshState = oauthRefreshPending })
			fixture := oauthTokenFixture{outcome: func(sequence int32) string {
				if int(sequence) <= len(test.outcomes) {
					return test.outcomes[sequence-1]
				}
				return "accept"
			}}
			exchange := fixture.start(t)
			access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange)
			var failure *mailoauth.Error
			if test.wantCode == "" && (err != nil || access.Token != "synthetic-access-1") ||
				test.wantCode != "" && (!errors.As(err, &failure) || failure.Code != test.wantCode || access.Token != "") {
				t.Fatalf("pending retry = %q, %v; want code %q", access.Token, err, test.wantCode)
			}
			if err != nil && strings.Contains(err.Error(), "synthetic-access") {
				t.Fatalf("the failure exposed an access token: %v", err)
			}
			record, readErr := store.Read(t.Context(), slot, false)
			if readErr != nil || record.Value.OAuth.RefreshState != test.wantState || fixture.requests.Load() != 1 {
				t.Fatalf("grant state %q after %d requests, %v; want %q after one", record.Value.OAuth.RefreshState, fixture.requests.Load(), readErr, test.wantState)
			}
			if test.wantState == oauthRefreshPending {
				access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange)
				if err != nil || access.Token != "synthetic-access-2" {
					t.Fatalf("a later attempt could not use the still pending grant: %q, %v", access.Token, err)
				}
			}
		})
	}
}

// The Secret Service backend stores and reuses the access token like the
// vault and drops it when it is discarded.
func TestSecretServiceNativeOAuthStoredAccess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_DATA") == "" || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("run the isolated Secret Service integration fixture")
	}
	paths := fixtureOAuthPaths(t.TempDir())
	service := NewSecretService(paths)
	defer func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	}()
	store := &countingStore{Store: service}
	profile, slot := fixtureBoundOAuthCredential(t, paths, service, accounts.CredentialSecretService)
	var fixture oauthTokenFixture
	exchange := fixture.start(t)
	for invocation := range 3 {
		if access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange); err != nil || access.Token != "synthetic-access-1" {
			t.Fatalf("invocation %d: token %q, %v", invocation, access.Token, err)
		}
	}
	if fixture.requests.Load() != 1 || store.replaces.Load() != 2 {
		t.Fatalf("three invocations made %d provider requests and %d credential writes, want 1 and 2", fixture.requests.Load(), store.replaces.Load())
	}
	if err := DiscardOAuthAccess(t.Context(), paths, store, profile, IMAP, "synthetic-access-1"); err != nil {
		t.Fatal(err)
	}
	if access, err := invokeOAuthRefresh(t, paths, store, profile, slot, exchange); err != nil || access.Token != "synthetic-access-2" {
		t.Fatalf("a discarded token was reused: %q, %v", access.Token, err)
	}
	record, err := store.Read(t.Context(), slot, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), slot, record.Revision, false); err != nil {
		t.Fatal(err)
	}
}

// Discarding a rejected token drops it from the invocation cache and the
// store, so the same invocation refreshes; a token another process already
// replaced is left untouched.
func TestVaultOAuthDiscardDropsOnlyTheRejectedToken(t *testing.T) {
	paths, store, profile, slot := newStoredAccessVault(t)
	var fixture oauthTokenFixture
	exchange := fixture.start(t)
	ctx, clearAccess := WithOAuthAccessCache(t.Context())
	defer clearAccess()
	refresh := func() OAuthAccess {
		t.Helper()
		access, err := refreshOAuth(ctx, paths, store, profile, slot, false, matchesOAuthFixture, exchange, fixtureMailScope)
		if err != nil {
			t.Fatal(err)
		}
		return access
	}
	if refresh().Token != "synthetic-access-1" {
		t.Fatal("first refresh did not return the first token")
	}
	if err := DiscardOAuthAccess(ctx, paths, store, profile, IMAP, "synthetic-replaced-access"); err != nil {
		t.Fatal(err)
	}
	if refresh().Token != "synthetic-access-1" || fixture.requests.Load() != 1 {
		t.Fatal("discarding another token dropped the current one")
	}
	if err := DiscardOAuthAccess(ctx, paths, store, profile, IMAP, "synthetic-access-1"); err != nil {
		t.Fatal(err)
	}
	record, err := store.Read(t.Context(), slot, false)
	if err != nil || record.Value.OAuth.Access != nil {
		t.Fatalf("the rejected token stayed stored: %v", err)
	}
	if refresh().Token != "synthetic-access-2" || fixture.requests.Load() != 2 {
		t.Fatal("the invocation reused a rejected token instead of refreshing once")
	}
}
