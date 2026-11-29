package credentials

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"mailcli/internal/accounts"
	"mailcli/internal/mailoauth"
	"mailcli/internal/statepaths"
)

const fixtureOAuthInitialRefresh = "synthetic-initial-refresh-value"

func TestVaultOAuthDeferralRetainsTheSameReadyGrant(t *testing.T) {
	paths := fixtureOAuthPaths(t.TempDir())
	recipient, identity, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(identity, recipient)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(paths, keys)
	profile, slot := fixtureBoundOAuthCredential(t, paths, vault, accounts.CredentialVault)
	_, err = refreshOAuth(t.Context(), paths, vault, profile, slot, false, matchesOAuthFixture,
		func(_ context.Context, token string) (*oauth2.Token, error) {
			if token != fixtureOAuthInitialRefresh {
				t.Fatal("the deferred exchange received the wrong grant")
			}
			return nil, &mailoauth.Error{Code: mailoauth.CodeRefreshDeferred, Message: "fixture definitive throttle"}
		})
	var deferred *mailoauth.Error
	if !errors.As(err, &deferred) || deferred.Code != mailoauth.CodeRefreshDeferred {
		t.Fatalf("credential store converted a definitive deferral into uncertainty: %v", err)
	}
	record, err := vault.Read(t.Context(), slot, false)
	if err != nil || record.Revision != 3 || record.Value.OAuth.RefreshState != oauthRefreshReady ||
		record.Value.OAuth.RefreshToken != fixtureOAuthInitialRefresh {
		t.Fatalf("the pending marker did not settle back to the same grant: %v", err)
	}
}

func TestVaultOAuthRefreshRearmsBeforeDispatchAndCommitsAfterCancellation(t *testing.T) {
	root := t.TempDir()
	paths := fixtureOAuthPaths(root)
	public, identity, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(identity, public)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(paths, keys)
	profile, slot := fixtureBoundOAuthCredential(t, paths, vault, accounts.CredentialVault)
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if err := request.ParseForm(); err != nil || request.Form.Get("refresh_token") != fixtureOAuthInitialRefresh {
			t.Error("the live fixture received the wrong saved grant")
		}
		if err := writeOAuthRefreshFixture(writer, "synthetic-after-cancellation"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "127.0.0.1"
	var available atomic.Bool
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "oauth2.googleapis.com:443" {
			return nil, fmt.Errorf("unexpected OAuth fixture address %q", address)
		}
		dialer := &net.Dialer{}
		if !available.Load() {
			return dialer.DialContext(ctx, "unix", filepath.Join(root, "offline.sock"))
		}
		return dialer.DialContext(ctx, network, server.Listener.Addr().String())
	}
	defaultTransport := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = defaultTransport
		transport.CloseIdleConnections()
	})
	provider, err := mailoauth.New(mailoauth.Google, mailoauth.Registration{ClientID: "fixture.apps.googleusercontent.com"}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = refreshOAuth(t.Context(), paths, vault, profile, slot, false, matchesOAuthFixture, provider.Refresh)
	var unsent *mailoauth.Error
	if !errors.As(err, &unsent) || unsent.Code != mailoauth.CodeRefreshUnsent || requests.Load() != 0 {
		t.Fatalf("a failed real dial stranded or dispatched the OAuth grant: %v", err)
	}
	ready, err := vault.Read(t.Context(), slot, false)
	if err != nil || ready.Revision != 3 || ready.Value.OAuth.RefreshState != oauthRefreshReady ||
		ready.Value.OAuth.RefreshToken != fixtureOAuthInitialRefresh {
		t.Fatal("the unsent exchange did not restore the original ready grant")
	}
	available.Store(true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	access, err := refreshOAuth(ctx, paths, vault, profile, slot, false, matchesOAuthFixture,
		func(ctx context.Context, grant string) (*oauth2.Token, error) {
			token, err := provider.Refresh(ctx, grant)
			if err == nil {
				cancel()
			}
			return token, err
		})
	if !errors.Is(err, context.Canceled) || requests.Load() != 1 || access.Token != "" {
		t.Fatalf("cancellation and the observed exchange were not separated: %v", err)
	}
	reopened := NewVault(paths, keys)
	record, err := reopened.Read(t.Context(), slot, false)
	if err != nil || record.Revision != 5 || record.Value.OAuth.RefreshState != oauthRefreshReady ||
		record.Value.OAuth.RefreshToken != "synthetic-after-cancellation" {
		t.Fatalf("the provider rotation was not committed after caller cancellation: %v", err)
	}
}

func TestVaultOAuthRefreshRejectsUnapprovedEndpointBeforeRequest(t *testing.T) {
	profile := testAccount(t)
	profile.IMAP.AuthMethod = accounts.AuthOAuth
	provider, err := mailoauth.New(mailoauth.Google, mailoauth.Registration{ClientID: "fixture.apps.googleusercontent.com"}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	// An unapproved mail host is rejected before opening the backend or
	// attempting to read or exchange the stored credential.
	if _, err := RefreshOAuth(t.Context(), fixtureOAuthPaths(t.TempDir()), nil, profile, IMAP, provider, false); !errors.Is(err, ErrBinding) {
		t.Fatalf("unapproved IMAP endpoint reached credential resolution: %v", err)
	}
}

func TestVaultOAuthAccessReuseFollowsScopeSlotAndGeneration(t *testing.T) {
	paths := fixtureOAuthPaths(t.TempDir())
	public, identity, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(identity, public)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(paths, keys)
	profile := testAccount(t)
	profile.CredentialBackend = accounts.CredentialVault
	profile.IMAP.AuthMethod, profile.SMTP.AuthMethod = accounts.AuthOAuth, accounts.AuthOAuth
	profile.SMTP.CredentialID = "second-slot"
	profiles := accounts.NewStore(paths)
	profile, err = profiles.Upsert(t.Context(), profile, 0)
	if err != nil {
		t.Fatal(err)
	}
	const primary = "https://mail.google.com/"
	const secondary = "fixture-secondary-scope"
	slots := make(map[Protocol]Slot)
	for _, protocol := range []Protocol{IMAP, SMTP} {
		slot, err := SlotFor(profile, protocol)
		if err != nil {
			t.Fatal(err)
		}
		grant := OAuthGrant{Provider: "google", ClientID: "fixture.apps.googleusercontent.com", Issuer: "https://accounts.google.com",
			RefreshToken: fixtureOAuthInitialRefresh, Scopes: []string{primary, secondary}}
		if _, err := vault.Replace(t.Context(), slot, 0, Value{OAuth: &grant}, false); err != nil {
			t.Fatal(err)
		}
		slots[protocol] = slot
	}
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sequence := requests.Add(1)
		if err := request.ParseForm(); err != nil || request.Form.Get("refresh_token") == "" {
			t.Error("the fixture did not receive a saved refresh grant")
		}
		expires := 3600
		if sequence == 5 {
			expires = 45
		}
		payload := map[string]any{"access_token": fmt.Sprintf("synthetic-access-%d", sequence), "token_type": "Bearer", "expires_in": expires}
		if sequence == 1 {
			payload["scope"] = primary
		}
		writer.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(writer).Encode(payload); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	ctx, clearAccess := WithOAuthAccessCache(t.Context())
	defer clearAccess()
	exchange := fixtureOAuthExchange(server.URL, server.Client())
	assertRefresh := func(ctx context.Context, protocol Protocol, scope string, count int32) {
		t.Helper()
		access, err := refreshOAuth(ctx, paths, vault, profile, slots[protocol], false, matchesOAuthFixture, exchange, scope)
		if err != nil || access.Token != fmt.Sprintf("synthetic-access-%d", count) || requests.Load() != count {
			t.Fatalf("unexpected slot reuse for %s at provider request %d: %v", protocol, count, err)
		}
	}
	assertRefresh(ctx, IMAP, primary, 1)
	assertRefresh(ctx, IMAP, primary, 1)
	assertRefresh(ctx, IMAP, secondary, 2)
	assertRefresh(ctx, IMAP, primary, 2)
	assertRefresh(ctx, SMTP, primary, 3)
	record, err := vault.Read(ctx, slots[IMAP], false)
	if err != nil {
		t.Fatal(err)
	}
	grant := *record.Value.OAuth
	grant.RefreshToken = "synthetic-other-generation"
	if _, err := vault.Replace(ctx, slots[IMAP], record.Revision, Value{OAuth: &grant}, false); err != nil {
		t.Fatal(err)
	}
	assertRefresh(ctx, IMAP, primary, 4)
	profile.DisplayName = "Updated fixture profile"
	profile, err = profiles.Upsert(t.Context(), profile, profile.Revision)
	if err != nil {
		t.Fatal(err)
	}
	assertRefresh(ctx, IMAP, primary, 5)
	assertRefresh(ctx, IMAP, primary, 6)
	assertRefresh(ctx, IMAP, primary, 6)
	other, clearOther := WithOAuthAccessCache(t.Context())
	defer clearOther()
	assertRefresh(other, IMAP, primary, 7)
}

func TestVaultOAuthRefreshSerializesProcessesAndPersistsUncertainty(t *testing.T) {
	root := t.TempDir()
	paths := fixtureOAuthPaths(root)
	recipient, identity, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(identity, recipient)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(paths, keys)
	profile, slot := fixtureBoundOAuthCredential(t, paths, vault, accounts.CredentialVault)
	var count, active atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if active.Add(1) != 1 {
			t.Error("two OAuth refresh requests were in flight for one credential")
		}
		defer active.Add(-1)
		sequence := count.Add(1)
		want := fixtureOAuthInitialRefresh
		if sequence > 1 {
			want = fmt.Sprintf("synthetic-rotated-refresh-%d", sequence-1)
		}
		if err := request.ParseForm(); err != nil || request.Form.Get("refresh_token") != want {
			t.Error("the refresh exchange did not use the current credential generation")
		}
		if err := writeOAuthRefreshFixture(writer, fmt.Sprintf("synthetic-rotated-refresh-%d", sequence)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	certificate := filepath.Join(root, "oauth-ca.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	start := func(crash bool) (*exec.Cmd, *bytes.Buffer) {
		t.Helper()
		command := exec.CommandContext(ctx, executable, "-test.run=^TestVaultOAuthRefreshProcess$")
		command.Env = append(os.Environ(), "MAILCLI_TEST_OAUTH_ROOT="+root, "MAILCLI_TEST_OAUTH_RECIPIENT="+recipient,
			"MAILCLI_TEST_OAUTH_ENDPOINT="+server.URL, fmt.Sprintf("MAILCLI_TEST_OAUTH_CRASH=%t", crash))
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, identity+"\n"); err != nil {
			t.Fatal(errors.Join(err, reader.Close(), writer.Close()))
		}
		if err := writer.Close(); err != nil {
			t.Fatal(errors.Join(err, reader.Close()))
		}
		command.ExtraFiles = []*os.File{reader}
		var diagnostics bytes.Buffer
		command.Stdout, command.Stderr = &diagnostics, &diagnostics
		if err := errors.Join(command.Start(), reader.Close()); err != nil {
			t.Fatal(err)
		}
		return command, &diagnostics
	}
	first, firstOutput := start(false)
	second, secondOutput := start(false)
	if err := errors.Join(first.Wait(), second.Wait()); err != nil || count.Load() != 2 {
		t.Fatalf("concurrent vault refresh failed: exchanges=%d, %v, %s %s", count.Load(), err, firstOutput, secondOutput)
	}
	crashing, diagnostics := start(true)
	if err := crashing.Wait(); crashing.ProcessState == nil || crashing.ProcessState.ExitCode() != 113 || count.Load() != 3 {
		t.Fatalf("refresh process did not exit after receiving a rotation: %v, %s", err, diagnostics)
	}
	record, err := vault.Read(t.Context(), slot, false)
	if err != nil || record.Value.OAuth.RefreshState != oauthRefreshPending || record.Value.OAuth.RefreshToken != "synthetic-rotated-refresh-2" {
		t.Fatalf("crashed refresh published an unproven generation: %v", err)
	}
	_, err = refreshOAuth(t.Context(), paths, vault, profile, slot, false, matchesOAuthFixture, fixtureOAuthExchange(server.URL, server.Client()))
	var uncertain *mailoauth.Error
	if !errors.As(err, &uncertain) || uncertain.Code != mailoauth.CodeUncertain || count.Load() != 3 {
		t.Fatalf("credential crash replayed a possibly rotated grant: %v", err)
	}
	name, err := vault.filename(slot)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := os.ReadFile(filepath.Join(vault.root, name))
	if err != nil || bytes.Contains(ciphertext, []byte("synthetic-")) || bytes.Contains(ciphertext, []byte(identity)) {
		t.Fatal("vault publication did not remain encrypted")
	}
}

func TestVaultOAuthRefreshProcess(t *testing.T) {
	root := os.Getenv("MAILCLI_TEST_OAUTH_ROOT")
	if root == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	paths := fixtureOAuthPaths(root)
	var inputs InheritedInputs
	if err := inputs.Capture(3); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := inputs.Close(); err != nil {
			t.Error(err)
		}
	})
	keys, err := inputs.ServiceKeys(ctx, 3, os.Getenv("MAILCLI_TEST_OAUTH_RECIPIENT"))
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil || len(catalog.Accounts) != 1 {
		t.Fatalf("load fixture profile: %v", err)
	}
	profile := catalog.Accounts[0]
	slot, err := SlotFor(profile, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := os.ReadFile(filepath.Join(root, "oauth-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	trust := x509.NewCertPool()
	if !trust.AppendCertsFromPEM(certificate) {
		t.Fatal("invalid fixture certificate")
	}
	exchange := fixtureOAuthExchange(os.Getenv("MAILCLI_TEST_OAUTH_ENDPOINT"), &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: trust, MinVersion: tls.VersionTLS12},
	}})
	access, err := refreshOAuth(ctx, paths, NewVault(paths, keys), profile, slot, false, matchesOAuthFixture,
		func(ctx context.Context, refresh string) (*oauth2.Token, error) {
			token, err := exchange(ctx, refresh)
			if err == nil && os.Getenv("MAILCLI_TEST_OAUTH_CRASH") == "true" {
				os.Exit(113)
			}
			return token, err
		})
	if err != nil || access.Token != "synthetic-access-value" || access.Revision < 3 {
		t.Fatalf("the durable refresh did not publish an access generation: %v", err)
	}
}

func TestSecretServiceNativeOAuthRefreshRetainsOmittedRotationAndStopsInvalidGrant(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_DATA") == "" || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Skip("run the isolated Secret Service integration fixture")
	}
	paths := fixtureOAuthPaths(t.TempDir())
	backend := NewSecretService(paths)
	profile, slot := fixtureBoundOAuthCredential(t, paths, backend, accounts.CredentialSecretService)
	var count atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sequence := count.Add(1)
		if err := request.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		want := fixtureOAuthInitialRefresh
		if sequence != 1 {
			want = "synthetic-rotated-refresh"
		}
		if request.Form.Get("refresh_token") != want {
			t.Error("provider observed an obsolete grant")
		}
		if sequence == 3 {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(writer).Encode(map[string]string{"error": "invalid_grant"}); err != nil {
				t.Error(err)
			}
			return
		}
		replacement := ""
		if sequence == 1 {
			replacement = "synthetic-rotated-refresh"
		}
		if err := writeOAuthRefreshFixture(writer, replacement); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	exchange := fixtureOAuthExchange(server.URL, server.Client())
	for range 2 {
		if access, err := refreshOAuth(t.Context(), paths, backend, profile, slot, false, matchesOAuthFixture, exchange); err != nil || access.Token == "" {
			t.Fatalf("Secret Service did not publish the refresh result: %v", err)
		}
	}
	for range 2 {
		_, err := refreshOAuth(t.Context(), paths, backend, profile, slot, false, matchesOAuthFixture, exchange)
		var invalid *mailoauth.Error
		if !errors.As(err, &invalid) || invalid.Code != mailoauth.CodeReauthorizationRequired {
			t.Fatalf("invalid grant did not stop background refresh: %v", err)
		}
	}
	record, err := backend.Read(t.Context(), slot, false)
	if err != nil || count.Load() != 3 || record.Value.OAuth.RefreshToken != "synthetic-rotated-refresh" || record.Value.OAuth.RefreshState != oauthRefreshInvalid {
		t.Fatalf("stored grant did not retain the last rotation and refusal: %v", err)
	}
	if err := backend.Delete(t.Context(), slot, record.Revision, false); err != nil {
		t.Fatal(err)
	}
}

func fixtureOAuthPaths(root string) statepaths.Paths {
	return statepaths.Paths{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
}

func fixtureBoundOAuthCredential(t *testing.T, paths statepaths.Paths, backend Store, kind accounts.CredentialBackend) (accounts.Account, Slot) {
	t.Helper()
	profile := testAccount(t)
	profile.IMAP.AuthMethod = accounts.AuthOAuth
	profile.SMTP, profile.Readiness, profile.Vault = nil, nil, nil
	profile.CredentialBackend = kind
	profile, err := accounts.NewStore(paths).Upsert(t.Context(), profile, 0)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := SlotFor(profile, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	grant := OAuthGrant{Provider: "google", ClientID: "fixture.apps.googleusercontent.com", Issuer: "https://accounts.google.com",
		RefreshToken: fixtureOAuthInitialRefresh, Scopes: []string{"https://mail.google.com/"}}
	if _, err := backend.Replace(t.Context(), slot, 0, Value{OAuth: &grant}, false); err != nil {
		t.Fatal(err)
	}
	return profile, slot
}

func matchesOAuthFixture(grant *OAuthGrant) bool {
	return grant != nil && grant.Provider == "google" && grant.ClientID == "fixture.apps.googleusercontent.com" && grant.Issuer == "https://accounts.google.com"
}

func fixtureOAuthExchange(address string, client *http.Client) func(context.Context, string) (*oauth2.Token, error) {
	config := oauth2.Config{ClientID: "fixture.apps.googleusercontent.com", Endpoint: oauth2.Endpoint{TokenURL: address, AuthStyle: oauth2.AuthStyleInParams}}
	return func(ctx context.Context, refresh string) (*oauth2.Token, error) {
		token, err := config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, client), &oauth2.Token{RefreshToken: refresh}).Token()
		var rejected *oauth2.RetrieveError
		if errors.As(err, &rejected) && rejected.ErrorCode == "invalid_grant" {
			return nil, &mailoauth.Error{Code: mailoauth.CodeReauthorizationRequired, Message: "fixture rejected grant"}
		}
		return token, err
	}
}

func writeOAuthRefreshFixture(writer http.ResponseWriter, replacement string) error {
	writer.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"access_token": "synthetic-access-value", "token_type": "Bearer", "expires_in": 3600}
	if replacement != "" {
		payload["refresh_token"] = replacement
	}
	return json.NewEncoder(writer).Encode(payload)
}
