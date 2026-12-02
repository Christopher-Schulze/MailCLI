package mailoauth

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"mailcli/internal/accounts"
)

type ProviderName string

const (
	Google             ProviderName = "google"
	Microsoft          ProviderName = "microsoft"
	googleMailScope                 = "https://mail.google.com/"
	microsoftAuthority              = "https://login.microsoftonline.com/"
	microsoftIMAPScope              = "https://outlook.office.com/IMAP.AccessAsUser.All"
	microsoftSMTPScope              = "https://outlook.office.com/SMTP.Send"
)

const (
	CodeRegistrationUnavailable = "oauth_registration_unavailable"
	CodeDenied                  = "oauth_denied"
	CodeReauthorizationRequired = "oauth_reauthorization_required"
	CodeUncertain               = "oauth_refresh_uncertain"
	CodeUnavailable             = "oauth_provider_unavailable"
	CodeExpired                 = "oauth_authorization_expired"
	CodeInvalidBinding          = "oauth_invalid_binding"
	CodeRefreshDeferred         = "oauth_refresh_deferred"
	CodeRefreshUnsent           = "oauth_refresh_unsent"
)

type Error struct {
	Code       string
	Message    string
	retryAfter time.Duration
}

func (failure *Error) Error() string             { return failure.Message }
func (failure *Error) ErrorCode() string         { return failure.Code }
func (failure *Error) RetryAfter() time.Duration { return failure.retryAfter }

type Registration struct {
	ClientID  string
	Directory string
}

type Provider struct {
	name       ProviderName
	issuer     string
	config     oauth2.Config
	httpClient *http.Client
}

// New binds one public-client registration to the provider's fixed issuer,
// endpoints and mail scopes. IMAP and SMTP may be authorized independently.
func New(name ProviderName, registration Registration, imap, smtp bool) (Provider, error) {
	provider := Provider{name: name}
	provider.config.ClientID = registration.ClientID
	provider.config.Endpoint.AuthStyle = oauth2.AuthStyleInParams
	if !imap && !smtp {
		return Provider{}, &Error{Code: CodeInvalidBinding, Message: "select at least one mail protocol for OAuth"}
	}
	switch name {
	case Google:
		prefix, registered := strings.CutSuffix(registration.ClientID, ".apps.googleusercontent.com")
		if !registered || prefix == "" || len(registration.ClientID) > 253 || strings.ContainsFunc(prefix, func(r rune) bool {
			return r != '-' && r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
		}) {
			return Provider{}, unregistered(name)
		}
		provider.issuer = "https://accounts.google.com"
		provider.config.Endpoint.AuthURL = provider.issuer + "/o/oauth2/v2/auth"
		provider.config.Endpoint.TokenURL = "https://oauth2.googleapis.com/token"
		provider.config.Scopes = []string{googleMailScope}
	case Microsoft:
		if !validExternalUUID(registration.ClientID) {
			return Provider{}, unregistered(name)
		}
		directory := registration.Directory
		if directory == "" {
			directory = "common"
		}
		if directory != "common" && directory != "consumers" && directory != "organizations" && !validExternalUUID(directory) {
			return Provider{}, unregistered(name)
		}
		provider.issuer = microsoftAuthority + directory
		provider.config.Endpoint.AuthURL = provider.issuer + "/oauth2/v2.0/authorize"
		provider.config.Endpoint.DeviceAuthURL = provider.issuer + "/oauth2/v2.0/devicecode"
		provider.config.Endpoint.TokenURL = provider.issuer + "/oauth2/v2.0/token"
		provider.config.Scopes = []string{"offline_access"}
		if imap {
			provider.config.Scopes = append(provider.config.Scopes, microsoftIMAPScope)
		}
		if smtp {
			provider.config.Scopes = append(provider.config.Scopes, microsoftSMTPScope)
		}
	default:
		return Provider{}, &Error{Code: CodeInvalidBinding, Message: "unsupported OAuth mail provider"}
	}
	return provider, nil
}

func unregistered(provider ProviderName) error {
	return &Error{Code: CodeRegistrationUnavailable, Message: "the selected " + string(provider) + " public OAuth registration is missing or invalid"}
}

// validExternalUUID reports whether value is an RFC 4122 36-character ASCII
// UUID in lowercase, uppercase or mixed hex case. Unlike mailref.ValidUUID,
// which enforces the canonical uppercase encoding of internal references,
// external provider parameters keep the issuer's own casing.
func validExternalUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index := 0; index < len(value); index++ {
		switch index {
		case 8, 13, 18, 23:
			if value[index] != '-' {
				return false
			}
		default:
			if digit := value[index]; (digit < '0' || digit > '9') && (digit < 'a' || digit > 'f') && (digit < 'A' || digit > 'F') {
				return false
			}
		}
	}
	return true
}

func (provider Provider) Name() ProviderName { return provider.name }
func (provider Provider) Issuer() string     { return provider.issuer }
func (provider Provider) ClientID() string   { return provider.config.ClientID }
func (provider Provider) Scopes() []string   { return slices.Clone(provider.config.Scopes) }

// MatchesGrantBinding checks whether a stored grant belongs to this registration.
// Microsoft permits case differences only in its external client and tenant UUIDs.
func (provider Provider) MatchesGrantBinding(name, issuer, clientID string) bool {
	if name != string(provider.name) {
		return false
	}
	switch provider.name {
	case Google:
		return issuer == provider.issuer && clientID == provider.config.ClientID
	case Microsoft:
		if !validExternalUUID(clientID) || !strings.EqualFold(clientID, provider.config.ClientID) {
			return false
		}
		if issuer == provider.issuer {
			return true
		}
		directory, ok := strings.CutPrefix(issuer, microsoftAuthority)
		return ok && validExternalUUID(directory) &&
			strings.EqualFold(directory, strings.TrimPrefix(provider.issuer, microsoftAuthority))
	default:
		return false
	}
}

// MailEndpoint accepts the provider's published mail services and TLS ports.
// Receiving identity remains independent of the selected authentication method.
func MailEndpoint(provider ProviderName, endpoint *accounts.Endpoint, smtp bool) bool {
	if endpoint == nil {
		return false
	}
	host := strings.ToLower(endpoint.Host)
	switch provider {
	case Google:
		if smtp {
			return host == "smtp.gmail.com" && (endpoint.Port == 587 && endpoint.TLSMode == accounts.TLSStart ||
				endpoint.Port == 465 && endpoint.TLSMode == accounts.TLSImplicit)
		}
		return host == "imap.gmail.com" && endpoint.Port == 993 && endpoint.TLSMode == accounts.TLSImplicit
	case Microsoft:
		if smtp {
			return (host == "smtp.office365.com" || host == "smtp-mail.outlook.com") && endpoint.Port == 587 && endpoint.TLSMode == accounts.TLSStart
		}
		return host == "outlook.office365.com" && endpoint.Port == 993 && endpoint.TLSMode == accounts.TLSImplicit
	}
	return false
}

func (provider Provider) exchangeClient() *http.Client {
	client := http.Client{Timeout: 12 * time.Second}
	if provider.httpClient != nil {
		client = *provider.httpClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func (provider Provider) tokenContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, provider.exchangeClient())
}

func (provider Provider) Refresh(ctx context.Context, refresh string) (*oauth2.Token, error) {
	if ctx.Err() != nil {
		return nil, refreshUnsent()
	}
	client := provider.exchangeClient()
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	_, standardTransport := transport.(*http.Transport)
	var acquired atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { acquired.Store(true) },
	})
	ctx = context.WithValue(ctx, oauth2.HTTPClient, client)
	token, err := provider.config.TokenSource(ctx, &oauth2.Token{RefreshToken: refresh}).Token()
	if err != nil {
		// The standard HTTP transport reports every acquired HTTP/1 or HTTP/2
		// connection before sending the request. Require a dial error as well.
		var dialError *net.OpError
		if standardTransport && !acquired.Load() && errors.As(err, &dialError) && dialError.Op == "dial" {
			return nil, refreshUnsent()
		}
		return nil, classifyProviderError(err, true)
	}
	if err := provider.verifyToken(token); err != nil {
		return nil, err
	}
	return token, nil
}

func refreshUnsent() error {
	return &Error{Code: CodeRefreshUnsent, Message: "OAuth refresh stopped before dispatch. Retry after restoring connectivity."}
}

func (provider Provider) verifyToken(token *oauth2.Token) error {
	if token == nil || token.AccessToken == "" || len(token.AccessToken) > 32<<10 || token.Expiry.IsZero() ||
		!token.Expiry.After(time.Now().Add(10*time.Second)) || !strings.EqualFold(token.TokenType, "Bearer") {
		return &Error{Code: CodeUnavailable, Message: "OAuth provider returned an unusable access token"}
	}
	if raw := token.Extra("scope"); raw != nil {
		scopes, ok := raw.(string)
		if !ok {
			return &Error{Code: CodeUnavailable, Message: "OAuth provider returned invalid scope information"}
		}
		granted := strings.Fields(scopes)
		for _, expected := range provider.config.Scopes {
			if expected != "offline_access" && !slices.Contains(granted, expected) {
				return &Error{Code: CodeDenied, Message: "OAuth authorization did not grant the requested mail permissions"}
			}
		}
	}
	return nil
}

func classifyProviderError(err error, refresh bool) error {
	var rejected *oauth2.RetrieveError
	if errors.As(err, &rejected) {
		switch rejected.ErrorCode {
		case "temporarily_unavailable":
			if refresh && rejected.Response != nil && (rejected.Response.StatusCode == http.StatusTooManyRequests ||
				rejected.Response.StatusCode == http.StatusServiceUnavailable) {
				return &Error{Code: CodeRefreshDeferred, Message: "the OAuth provider deferred the token refresh",
					retryAfter: providerRetryAfter(rejected.Response.Header.Get("Retry-After"), time.Now())}
			}
		case "access_denied", "unauthorized_client", "invalid_scope", "interaction_required", "consent_required":
			return &Error{Code: CodeDenied, Message: "OAuth authorization was denied by the provider or its policy"}
		case "invalid_grant":
			return &Error{Code: CodeReauthorizationRequired, Message: "OAuth grant is invalid or revoked. Authorize the account again."}
		case "expired_token":
			return &Error{Code: CodeExpired, Message: "OAuth authorization expired. Restart authorization."}
		}
	}
	if refresh {
		return &Error{Code: CodeUncertain, Message: "OAuth refresh outcome is uncertain. Authorize the account again."}
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Code: CodeExpired, Message: "OAuth authorization expired. Restart authorization."}
	}
	return &Error{Code: CodeUnavailable, Message: "OAuth provider exchange failed"}
}

func providerRetryAfter(value string, now time.Time) time.Duration {
	seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err == nil && seconds > 0 {
		return time.Duration(min(seconds, math.MaxInt64/int64(time.Second))) * time.Second
	}
	if retry, err := http.ParseTime(value); err == nil && retry.After(now) {
		return retry.Sub(now)
	}
	return 0
}
