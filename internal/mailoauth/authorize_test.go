package mailoauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGoogleOAuthLoopbackBindsStateIssuerAndPKCE(t *testing.T) {
	var requests atomic.Int32
	var challenge atomic.Pointer[string]
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if err := request.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		verifier := sha256.Sum256([]byte(request.Form.Get("code_verifier")))
		if request.Method != http.MethodPost || request.Form.Get("client_id") != "fixture.apps.googleusercontent.com" ||
			request.Form.Get("grant_type") != "authorization_code" || request.Form.Get("code") != "valid-one-time-code" ||
			challenge.Load() == nil || base64.RawURLEncoding.EncodeToString(verifier[:]) != *challenge.Load() ||
			!strings.HasPrefix(request.Form.Get("redirect_uri"), "http://127.0.0.1:") {
			t.Error("the provider did not receive the bound credential exchange")
		}
		fixtureOAuthToken(t, writer)
	}))
	t.Cleanup(server.Close)
	provider := fixtureGoogleOAuth(t, server)
	var callback string
	var browserResult chan error
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	token, err := provider.Authorize(ctx, AuthorizationRequest{LoginHint: "reader@example.invalid"}, func(action Challenge) error {
		authorization, err := url.Parse(action.URL)
		if err != nil {
			return err
		}
		values := authorization.Query()
		encodedChallenge := values.Get("code_challenge")
		challenge.Store(&encodedChallenge)
		callback = values.Get("redirect_uri")
		if values.Get("scope") != googleMailScope || values.Get("code_challenge_method") != "S256" ||
			values.Get("access_type") != "offline" || values.Get("login_hint") != "reader@example.invalid" || action.CallbackPort == 0 {
			return errors.New("the browser authorization omitted required parameters")
		}
		state := values.Get("state")
		for _, invalid := range []url.Values{
			{"state": {"wrong-state"}, "code": {"bad"}},
			{"state": {state}, "code": {"bad"}, "iss": {"https://other.example.invalid"}},
			{"state": {state, state}, "code": {"bad"}},
			{"state": {state}, "code": {"bad", "duplicate"}},
		} {
			if err := fixtureOAuthCallback(callback, invalid, http.StatusBadRequest); err != nil {
				return err
			}
		}
		if requests.Load() != 0 {
			return errors.New("an unverified callback sent the authorization code to the provider")
		}
		browserResult = make(chan error, 1)
		go func() {
			browserResult <- fixtureOAuthCallback(callback, url.Values{"state": {state}, "iss": {provider.Issuer()}, "code": {"valid-one-time-code"}}, http.StatusOK)
		}()
		return nil
	})
	if browserResult != nil {
		if err := <-browserResult; err != nil {
			t.Fatal(err)
		}
	}
	if err != nil || token == nil || token.AccessToken != "fixture-access-token" || token.RefreshToken != "fixture-refresh-token" || requests.Load() != 1 {
		t.Fatalf("expected one qualified token exchange: %v, requests=%d", err, requests.Load())
	}
	if err := fixtureOAuthCallback(callback, url.Values{}, 0); err != nil {
		t.Fatal(err)
	}
}

// TestOAuthCallbackSurvivesIdleExtraConnection covers a browser that opened a
// second callback socket without sending a request: the server cannot close
// gracefully within its budget, and the received code must still be exchanged.
func TestOAuthCallbackSurvivesIdleExtraConnection(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		fixtureOAuthToken(t, writer)
	}))
	t.Cleanup(server.Close)
	provider := fixtureGoogleOAuth(t, server)
	var idle net.Conn
	defer func() {
		if idle != nil {
			_ = idle.Close()
		}
	}()
	var browserResult chan error
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	token, err := provider.Authorize(ctx, AuthorizationRequest{LoginHint: "reader@example.invalid"}, func(action Challenge) error {
		authorization, err := url.Parse(action.URL)
		if err != nil {
			return err
		}
		values := authorization.Query()
		callback := values.Get("redirect_uri")
		idle, err = net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(action.CallbackPort)))
		if err != nil {
			return err
		}
		browserResult = make(chan error, 1)
		go func() {
			browserResult <- fixtureOAuthCallback(callback, url.Values{"state": {values.Get("state")}, "iss": {provider.Issuer()}, "code": {"valid-one-time-code"}}, http.StatusOK)
		}()
		return nil
	})
	if browserResult != nil {
		if callbackErr := <-browserResult; callbackErr != nil {
			t.Fatal(callbackErr)
		}
	}
	if err != nil || token == nil || token.AccessToken != "fixture-access-token" || requests.Load() != 1 {
		t.Fatalf("Authorize() with an idle extra socket = %v, %v, exchanges=%d; want one successful exchange", token, err, requests.Load())
	}
}

func TestGoogleOAuthDenialCancellationAndRedirect(t *testing.T) {
	for _, test := range []struct {
		name     string
		callback string
		cancel   bool
		redirect bool
		want     string
	}{
		{"denied", "denied", false, false, CodeDenied},
		{"canceled", "", true, false, ""},
		{"expired or used", "valid", false, false, CodeReauthorizationRequired},
		{"redirect", "valid", false, true, CodeUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests, redirected atomic.Int32
			sink := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
			t.Cleanup(sink.Close)
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if test.redirect {
					http.Redirect(writer, request, sink.URL, http.StatusTemporaryRedirect)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusBadRequest)
				if err := json.NewEncoder(writer).Encode(map[string]string{"error": "invalid_grant", "error_description": "secret-visible-only-to-provider"}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			provider := fixtureGoogleOAuth(t, server)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := provider.Authorize(ctx, AuthorizationRequest{}, func(action Challenge) error {
				if test.cancel {
					cancel()
					return nil
				}
				address, err := url.Parse(action.URL)
				if err != nil {
					return err
				}
				values := url.Values{"state": {address.Query().Get("state")}}
				if test.callback == "denied" {
					values.Set("error", "access_denied")
				} else {
					values.Set("code", "valid")
				}
				return fixtureOAuthCallback(address.Query().Get("redirect_uri"), values, http.StatusOK)
			})
			var outcome *Error
			if test.cancel {
				if !errors.Is(err, context.Canceled) || requests.Load() != 0 {
					t.Fatalf("canceled consent reached the provider: %v", err)
				}
			} else if !errors.As(err, &outcome) || outcome.Code != test.want {
				t.Fatalf("OAuth result has wrong error code: %v, want %s", err, test.want)
			}
			if redirected.Load() != 0 || (test.callback == "denied" && requests.Load() != 0) || strings.Contains(err.Error(), "secret-visible-only-to-provider") {
				t.Fatalf("authorization crossed an untrusted boundary, leaked a provider response, or exchanged a denied code: %v", err)
			}
		})
	}
}

func TestMicrosoftOAuthLoopbackBindsPublicTenantAndCallback(t *testing.T) {
	const clientID = "11111111-1111-4111-8111-111111111111"
	const tenant = "22222222-2222-4222-8222-222222222222"
	const otherTenant = "33333333-3333-4333-8333-333333333333"
	for _, test := range []struct {
		name, granted, code string
	}{
		{name: "authorized Outlook IMAP", granted: microsoftIMAPScope},
		{name: "wrong granted scope", granted: microsoftSMTPScope, code: CodeDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			var challenge atomic.Pointer[string]
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				if err := request.ParseForm(); err != nil {
					t.Error(err)
					return
				}
				verifier := sha256.Sum256([]byte(request.Form.Get("code_verifier")))
				if request.Method != http.MethodPost || request.Form.Get("client_id") != clientID || request.Form.Has("client_secret") ||
					request.Form.Get("grant_type") != "authorization_code" || request.Form.Get("code") != "fixture-entra-code" ||
					!strings.HasPrefix(request.Form.Get("redirect_uri"), "http://localhost:") ||
					!strings.HasSuffix(request.Form.Get("redirect_uri"), callbackPath) ||
					challenge.Load() == nil || base64.RawURLEncoding.EncodeToString(verifier[:]) != *challenge.Load() {
					t.Error("the public Entra code exchange was not bound to the callback and verifier")
				}
				writer.Header().Set("Content-Type", "application/json")
				err := json.NewEncoder(writer).Encode(map[string]any{"access_token": "fixture-access-token", "refresh_token": "fixture-refresh-token",
					"token_type": "Bearer", "expires_in": 3600, "scope": test.granted})
				if err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			provider, err := New(Microsoft, Registration{ClientID: clientID, Directory: tenant}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			provider.config.Endpoint.TokenURL = server.URL
			provider.httpClient = server.Client()
			var callback string
			token, err := provider.Authorize(t.Context(), AuthorizationRequest{Flow: FlowLoopback}, func(action Challenge) error {
				address, err := url.Parse(action.URL)
				if err != nil {
					return err
				}
				values := address.Query()
				callback = values.Get("redirect_uri")
				pkce := values.Get("code_challenge")
				challenge.Store(&pkce)
				if address.Scheme != "https" || address.Host != "login.microsoftonline.com" || address.Path != "/"+tenant+"/oauth2/v2.0/authorize" ||
					values.Get("scope") != "offline_access "+microsoftIMAPScope || values.Get("response_mode") != "query" ||
					values.Get("code_challenge_method") != "S256" || values.Has("access_type") || pkce == "" || action.UserCode != "" {
					return errors.New("the Entra loopback challenge did not use its fixed public-client policy")
				}
				valid := url.Values{"state": {values.Get("state")}, "code": {"fixture-entra-code"}, "iss": {microsoftAuthority + tenant + "/v2.0"}}
				if err := fixtureOAuthCallback(strings.Replace(callback, "localhost", "127.0.0.1", 1), valid, http.StatusBadRequest); err != nil {
					return err
				}
				wrongTenant := url.Values{"state": {values.Get("state")}, "code": {"wrong-bound-tenant"}, "iss": {microsoftAuthority + otherTenant + "/v2.0"}}
				if err := fixtureOAuthCallback(callback, wrongTenant, http.StatusBadRequest); err != nil {
					return err
				}
				if requests.Load() != 0 {
					return errors.New("an invalid Entra callback reached the token endpoint")
				}
				return fixtureOAuthCallback(callback, valid, http.StatusOK)
			})
			if requests.Load() != 1 {
				t.Fatalf("expected one Entra token request, got %d: %v", requests.Load(), err)
			}
			if test.code == "" {
				if err != nil || token == nil || token.RefreshToken != "fixture-refresh-token" {
					t.Fatalf("Entra loopback did not return a qualified grant: %v", err)
				}
			} else {
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != test.code || token != nil {
					t.Fatalf("wrongly scoped Entra grant was accepted: %v", err)
				}
			}
			if err := fixtureOAuthCallback(callback, url.Values{}, 0); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMicrosoftOAuthDeviceHonorsSlowDown(t *testing.T) {
	var polls atomic.Int32
	var first atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if err := request.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/device" {
			if request.Form.Get("scope") != "offline_access "+microsoftIMAPScope+" "+microsoftSMTPScope {
				t.Error("device authorization scopes differ from the selected protocols")
			}
			if err := json.NewEncoder(writer).Encode(map[string]any{"device_code": "device-fixture", "user_code": "ABCD-EFGH",
				"verification_uri": "https://www.microsoft.com/devicelogin", "expires_in": 30, "interval": 1}); err != nil {
				t.Error(err)
			}
			return
		}
		if request.Form.Get("device_code") != "device-fixture" || request.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
			t.Error("polling was not bound to the original device challenge")
		}
		if polls.Add(1) == 1 {
			first.Store(time.Now().UnixNano())
			writer.WriteHeader(http.StatusBadRequest)
			if err := json.NewEncoder(writer).Encode(map[string]string{"error": "slow_down"}); err != nil {
				t.Error(err)
			}
			return
		}
		if elapsed := time.Since(time.Unix(0, first.Load())); elapsed < 5500*time.Millisecond {
			t.Errorf("provider slow_down did not extend the poll interval: %v", elapsed)
		}
		fixtureOAuthToken(t, writer)
	}))
	t.Cleanup(server.Close)
	provider, err := New(Microsoft, Registration{ClientID: "11111111-1111-4111-8111-111111111111"}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	provider.config.Endpoint.DeviceAuthURL = server.URL + "/device"
	provider.config.Endpoint.TokenURL = server.URL + "/token"
	provider.httpClient = server.Client()
	token, err := provider.Authorize(t.Context(), AuthorizationRequest{}, func(action Challenge) error {
		if action.UserCode != "ABCD-EFGH" || action.URL != "https://www.microsoft.com/devicelogin" || action.CallbackPort != 0 {
			return errors.New("device challenge did not preserve its bounded user instructions")
		}
		return nil
	})
	if err != nil || token == nil || token.RefreshToken != "fixture-refresh-token" || polls.Load() != 2 {
		t.Fatalf("device authorization failed: %v; polls=%d", err, polls.Load())
	}
}

func TestMicrosoftOAuthDeviceRejectsUntrustedLinksAndStopsOnExpiry(t *testing.T) {
	for _, test := range []struct {
		name, verification, want string
		shown                    bool
	}{
		{"untrusted verification origin", "https://www.microsoft.com.example.invalid/devicelogin", CodeUnavailable, false},
		{"valid challenge expires before a poll", "https://www.microsoft.com/devicelogin", CodeExpired, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var polls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/token" {
					polls.Add(1)
					fixtureOAuthToken(t, writer)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(writer).Encode(map[string]any{"device_code": "short-lived-device-fixture", "user_code": "ABCD",
					"verification_uri": test.verification, "expires_in": 1, "interval": 5}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			provider, err := New(Microsoft, Registration{ClientID: "11111111-1111-4111-8111-111111111111"}, true, false)
			if err != nil {
				t.Fatal(err)
			}
			provider.config.Endpoint.DeviceAuthURL = server.URL + "/device"
			provider.config.Endpoint.TokenURL = server.URL + "/token"
			provider.httpClient = server.Client()
			var shown bool
			_, err = provider.Authorize(t.Context(), AuthorizationRequest{}, func(Challenge) error {
				shown = true
				return nil
			})
			var outcome *Error
			if !errors.As(err, &outcome) || outcome.Code != test.want || shown != test.shown || polls.Load() != 0 {
				t.Fatalf("unexpected device outcome: %v, shown=%t, polls=%d", err, shown, polls.Load())
			}
		})
	}
}

func fixtureGoogleOAuth(t *testing.T, server *httptest.Server) Provider {
	t.Helper()
	provider, err := New(Google, Registration{ClientID: "fixture.apps.googleusercontent.com"}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	provider.config.Endpoint.TokenURL = server.URL
	provider.httpClient = server.Client()
	return provider
}

func TestRefreshRetainsDefinitiveProviderDeferral(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Retry-After", "600")
		writer.WriteHeader(http.StatusTooManyRequests)
		if _, err := io.WriteString(writer, `{"error":"temporarily_unavailable"}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	provider := fixtureGoogleOAuth(t, server)
	_, err := provider.Refresh(t.Context(), "fixture-refresh-value")
	var deferred *Error
	if !errors.As(err, &deferred) || deferred.Code != CodeRefreshDeferred || deferred.RetryAfter() != 10*time.Minute {
		t.Fatalf("provider deferral and retry time were lost: %v", err)
	}
}

func TestRefreshKeepsPostDispatchFailureUncertain(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.WriteHeader(http.StatusBadGateway)
		if _, err := io.WriteString(writer, "fixture response detail"); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)
	provider := fixtureGoogleOAuth(t, server)
	token, err := provider.Refresh(t.Context(), "fixture-refresh-value")
	var failure *Error
	if token != nil || !errors.As(err, &failure) || failure.Code != CodeUncertain || requests.Load() != 1 || strings.Contains(err.Error(), "fixture response detail") {
		t.Fatalf("an observed provider request lost its uncertain outcome: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if token, err := provider.Refresh(ctx, "fixture-refresh-value"); token != nil ||
		!errors.As(err, &failure) || failure.Code != CodeRefreshUnsent || requests.Load() != 1 {
		t.Fatalf("pre-dispatch cancellation contacted the provider: %v", err)
	}
}

func fixtureOAuthToken(t *testing.T, writer http.ResponseWriter) {
	t.Helper()
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(map[string]any{"access_token": "fixture-access-token", "refresh_token": "fixture-refresh-token",
		"token_type": "Bearer", "expires_in": 3600}); err != nil {
		t.Error(err)
	}
}

func TestProviderMatchesGrantBinding(t *testing.T) {
	const client = "aa11bb22-cc33-4dd4-8e5e-ff00aa11bb22"
	const tenant = "bb22cc33-dd44-4ee5-8f6a-001122aabbcc"
	const googleClient = "fixture.apps.googleusercontent.com"
	const googleIssuer = "https://accounts.google.com"
	microsoft, err := New(Microsoft, Registration{ClientID: client, Directory: tenant}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	google, err := New(Google, Registration{ClientID: googleClient}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name             string
		provider         Provider
		grantProvider    ProviderName
		issuer, clientID string
		want             bool
	}{
		{"zero provider", Provider{}, "", "", "", false},
		{"wrong provider", microsoft, Google, microsoft.Issuer(), client, false},
		{"exact Microsoft registration", microsoft, Microsoft, microsoft.Issuer(), client, true},
		{"Microsoft UUID casing", microsoft, Microsoft, microsoftAuthority + strings.ToUpper(tenant), strings.ToUpper(client), true},
		{"empty client", microsoft, Microsoft, microsoft.Issuer(), "", false},
		{"malformed client", microsoft, Microsoft, microsoft.Issuer(), "g" + client[1:], false},
		{"uppercase authority", microsoft, Microsoft, strings.ToUpper(microsoftAuthority) + tenant, client, false},
		{"non-ASCII authority", microsoft, Microsoft, "https://login.micro\u017Foftonline.com/" + tenant, client, false},
		{"exact Google registration", google, Google, googleIssuer, googleClient, true},
		{"Google client casing", google, Google, googleIssuer, strings.ToUpper(googleClient), false},
		{"Google issuer casing", google, Google, strings.ToUpper(googleIssuer), googleClient, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.provider.MatchesGrantBinding(string(test.grantProvider), test.issuer, test.clientID); got != test.want {
				t.Fatalf("MatchesGrantBinding returned %t, want %t", got, test.want)
			}
		})
	}
}

func TestMicrosoftExternalUUIDCasing(t *testing.T) {
	const clientLower = "aa11bb22-cc33-4dd4-8e5e-ff00aa11bb22"
	clientUpper := strings.ToUpper(clientLower)
	const clientMixed = "Aa11bB22-cC33-4dD4-8e5E-Ff00Aa11Bb22"
	const tenantLower = "bb22cc33-dd44-4ee5-8f6a-001122aabbcc"
	tenantUpper := strings.ToUpper(tenantLower)
	const otherTenant = "cc33dd44-ee55-4ff6-8a7b-112233bbccdd"
	const personalLower = "9188040d-6c67-4c5b-b112-36a304b66dad"
	personalUpper := strings.ToUpper(personalLower)

	t.Run("registration casing accepted and preserved", func(t *testing.T) {
		for _, test := range []struct{ name, client, directory string }{
			{name: "lowercase", client: clientLower, directory: tenantLower},
			{name: "uppercase", client: clientUpper, directory: tenantUpper},
			{name: "mixed case client", client: clientMixed, directory: tenantLower},
			{name: "mixed case directory", client: clientLower, directory: "Bb22cC33-dD44-4eE5-8f6A-001122AaBbCc"},
		} {
			t.Run(test.name, func(t *testing.T) {
				provider, err := New(Microsoft, Registration{ClientID: test.client, Directory: test.directory}, true, false)
				if err != nil {
					t.Fatalf("valid %s Microsoft registration was rejected: %v", test.name, err)
				}
				if provider.ClientID() != test.client {
					t.Fatalf("configured client id casing was rewritten: got %q, want %q", provider.ClientID(), test.client)
				}
				if provider.Issuer() != microsoftAuthority+test.directory {
					t.Fatalf("configured tenant casing was rewritten: got %q", provider.Issuer())
				}
			})
		}
	})

	t.Run("registration malformed rejected", func(t *testing.T) {
		badHyphen := clientLower[:8] + "c" + "-" + clientLower[10:]
		nonASCII := strings.TrimSuffix(clientLower, "22") + "é"
		if len(nonASCII) != 36 {
			t.Fatalf("non-ASCII fixture must stay 36 bytes, got %d", len(nonASCII))
		}
		for _, test := range []struct {
			name, value string
			directory   bool
		}{
			{name: "empty", value: "", directory: false},
			{name: "too short", value: clientLower[:35], directory: true},
			{name: "too long", value: clientLower + "0", directory: true},
			{name: "hyphen position", value: badHyphen, directory: true},
			{name: "lowercase non-hex", value: "g" + clientLower[1:], directory: true},
			{name: "uppercase non-hex", value: "G" + clientLower[1:], directory: true},
			{name: "non-ASCII rune", value: nonASCII, directory: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				if len(test.value) == 36 && validExternalUUID(test.value) {
					t.Fatalf("malformed UUID %q passed the external validator", test.value)
				}
				var failure *Error
				if _, err := New(Microsoft, Registration{ClientID: test.value, Directory: tenantLower}, true, false); !errors.As(err, &failure) || failure.Code != CodeRegistrationUnavailable {
					t.Fatalf("malformed client id %q was not rejected as unavailable: %v", test.value, err)
				}
				if !test.directory {
					return
				}
				if _, err := New(Microsoft, Registration{ClientID: clientLower, Directory: test.value}, true, false); !errors.As(err, &failure) || failure.Code != CodeRegistrationUnavailable {
					t.Fatalf("malformed directory %q was not rejected as unavailable: %v", test.value, err)
				}
			})
		}
	})

	t.Run("callback issuer casing", func(t *testing.T) {
		iss := func(tenant string) string { return microsoftAuthority + tenant + "/v2.0" }
		nonASCIITenant := strings.TrimSuffix(tenantLower, "cc") + "é"
		if len(nonASCIITenant) != 36 {
			t.Fatalf("non-ASCII tenant fixture must stay 36 bytes, got %d", len(nonASCIITenant))
		}
		bound, err := New(Microsoft, Registration{ClientID: clientUpper, Directory: tenantUpper}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			name     string
			issuer   string
			expected bool
		}{
			{name: "lowercase issuer matches uppercase tenant", issuer: iss(tenantLower), expected: true},
			{name: "uppercase issuer matches uppercase tenant", issuer: iss(tenantUpper), expected: true},
			{name: "wrong tenant", issuer: iss(otherTenant), expected: false},
			{name: "malformed issuer tenant", issuer: iss("g" + tenantLower[1:]), expected: false},
			{name: "non-ASCII issuer tenant", issuer: iss(nonASCIITenant), expected: false},
		} {
			t.Run(test.name, func(t *testing.T) {
				if accepted := bound.acceptsCallbackIssuer(test.issuer); accepted != test.expected {
					t.Fatalf("callback issuer %q accepted=%v, want %v", test.issuer, accepted, test.expected)
				}
			})
		}
	})

	t.Run("tenant class boundaries keep casing tolerance", func(t *testing.T) {
		iss := func(tenant string) string { return microsoftAuthority + tenant + "/v2.0" }
		for _, test := range []struct {
			name      string
			directory string
			issuer    string
			expected  bool
		}{
			{name: "common accepts lowercase tenant", directory: "common", issuer: iss(tenantLower), expected: true},
			{name: "common accepts uppercase tenant", directory: "common", issuer: iss(tenantUpper), expected: true},
			{name: "common rejects malformed tenant", directory: "common", issuer: iss(tenantLower[:35]), expected: false},
			{name: "consumers accepts lowercase personal", directory: "consumers", issuer: iss(personalLower), expected: true},
			{name: "consumers accepts uppercase personal", directory: "consumers", issuer: iss(personalUpper), expected: true},
			{name: "consumers rejects organizational tenant", directory: "consumers", issuer: iss(tenantLower), expected: false},
			{name: "organizations accepts lowercase tenant", directory: "organizations", issuer: iss(tenantLower), expected: true},
			{name: "organizations accepts uppercase tenant", directory: "organizations", issuer: iss(tenantUpper), expected: true},
			{name: "organizations rejects personal tenant", directory: "organizations", issuer: iss(personalLower), expected: false},
		} {
			t.Run(test.name, func(t *testing.T) {
				provider, err := New(Microsoft, Registration{ClientID: clientLower, Directory: test.directory}, true, false)
				if err != nil {
					t.Fatal(err)
				}
				if accepted := provider.acceptsCallbackIssuer(test.issuer); accepted != test.expected {
					t.Fatalf("%s: accepted=%v, want %v", test.name, accepted, test.expected)
				}
			})
		}
	})

	t.Run("loopback preserves lowercase registration and accepts mixed-case issuer", func(t *testing.T) {
		tenantMixed := "BB22cc33-dd44-4EE5-8f6a-001122AABBCC"
		if !strings.EqualFold(tenantMixed, tenantLower) || tenantMixed == tenantLower {
			t.Fatal("mixed-case issuer fixture must differ in casing only")
		}
		var challenge atomic.Pointer[string]
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if err := request.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			verifier := sha256.Sum256([]byte(request.Form.Get("code_verifier")))
			if request.Form.Get("client_id") != clientLower ||
				challenge.Load() == nil || base64.RawURLEncoding.EncodeToString(verifier[:]) != *challenge.Load() {
				t.Error("the lowercase client id was not preserved verbatim in the token exchange")
			}
			writer.Header().Set("Content-Type", "application/json")
			err := json.NewEncoder(writer).Encode(map[string]any{"access_token": "fixture-access-token", "refresh_token": "fixture-refresh-token",
				"token_type": "Bearer", "expires_in": 3600, "scope": microsoftIMAPScope})
			if err != nil {
				t.Error(err)
			}
		}))
		defer server.Close()
		provider, err := New(Microsoft, Registration{ClientID: clientLower, Directory: tenantLower}, true, false)
		if err != nil {
			t.Fatal(err)
		}
		provider.config.Endpoint.TokenURL = server.URL
		provider.httpClient = server.Client()
		var callback string
		token, err := provider.Authorize(t.Context(), AuthorizationRequest{Flow: FlowLoopback}, func(action Challenge) error {
			address, err := url.Parse(action.URL)
			if err != nil {
				return err
			}
			values := address.Query()
			callback = values.Get("redirect_uri")
			pkce := values.Get("code_challenge")
			challenge.Store(&pkce)
			if address.Path != "/"+tenantLower+"/oauth2/v2.0/authorize" {
				return errors.New("the lowercase tenant was not preserved verbatim in the authority path")
			}
			mixed := url.Values{"state": {values.Get("state")}, "code": {"fixture-entra-code"}, "iss": {microsoftAuthority + tenantMixed + "/v2.0"}}
			return fixtureOAuthCallback(callback, mixed, http.StatusOK)
		})
		if err != nil || token == nil || token.RefreshToken != "fixture-refresh-token" {
			t.Fatalf("lowercase Entra registration with mixed-case issuer did not complete: %v", err)
		}
		if err := fixtureOAuthCallback(callback, url.Values{}, 0); err != nil {
			t.Fatal(err)
		}
	})
}

func fixtureOAuthCallback(address string, values url.Values, expected int) error {
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(address + "?" + values.Encode())
	if expected == 0 && err != nil {
		return nil
	}
	if err != nil {
		return err
	}
	if response.StatusCode != expected {
		return errors.Join(fmt.Errorf("callback status %d, want %d", response.StatusCode, expected), response.Body.Close())
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err := errors.Join(err, response.Body.Close()); err != nil {
		return err
	}
	if expected == http.StatusOK && string(body) != "Authorization response received. Return to MailCLI.\n" {
		return errors.New("the callback returned an incomplete browser confirmation")
	}
	return nil
}
