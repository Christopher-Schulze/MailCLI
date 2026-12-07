package mailoauth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"
)

const callbackPath = "/oauth/callback"

type AuthorizationFlow string

const (
	FlowDevice   AuthorizationFlow = "device"
	FlowLoopback AuthorizationFlow = "loopback"
)

type AuthorizationRequest struct {
	LoginHint    string
	CallbackPort int
	Flow         AuthorizationFlow
}

// Challenge contains the short-lived, user-facing authorization instructions.
// The caller must only display them on a user-selected output channel.
type Challenge struct {
	URL          string
	UserCode     string
	CallbackPort int
	ExpiresAt    time.Time
}

func (provider Provider) ValidateAuthorizationRequest(request AuthorizationRequest) error {
	if provider.name != Google && provider.name != Microsoft {
		return &Error{Code: CodeInvalidBinding, Message: "unsupported OAuth mail provider"}
	}
	if request.Flow != "" && request.Flow != FlowLoopback && (request.Flow != FlowDevice || provider.name != Microsoft) {
		return &Error{Code: CodeInvalidBinding, Message: "select a supported OAuth authorization flow for the provider"}
	}
	if request.CallbackPort < 0 || request.CallbackPort > 65535 ||
		(request.CallbackPort != 0 && provider.name == Microsoft && request.Flow != FlowLoopback) {
		return &Error{Code: CodeInvalidBinding, Message: "the callback port requires loopback authorization and must be between 0 and 65535"}
	}
	return nil
}

func (provider Provider) Authorize(ctx context.Context, request AuthorizationRequest, show func(Challenge) error) (*oauth2.Token, error) {
	if show == nil {
		return nil, &Error{Code: CodeInvalidBinding, Message: "OAuth authorization requires a user-facing channel"}
	}
	if err := provider.ValidateAuthorizationRequest(request); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	var token *oauth2.Token
	var err error
	if provider.name == Google || request.Flow == FlowLoopback {
		token, err = provider.authorizeLoopback(ctx, request, show)
	} else {
		token, err = provider.authorizeDevice(ctx, show)
	}
	if err != nil {
		return nil, err
	}
	if err := provider.verifyToken(token); err != nil {
		return nil, err
	}
	if token.RefreshToken == "" || len(token.RefreshToken) > 32<<10 {
		return nil, &Error{Code: CodeDenied, Message: "the provider did not issue a usable offline grant"}
	}
	return token, nil
}

type oauthCallback struct {
	code   string
	denied bool
}

func (provider Provider) authorizeLoopback(ctx context.Context, request AuthorizationRequest, show func(Challenge) error) (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var listen net.ListenConfig
	listener, err := listen.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(request.CallbackPort)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, classifyProviderError(ctx.Err(), false)
		}
		return nil, &Error{Code: CodeUnavailable, Message: "could not listen on the requested Linux loopback callback port"}
	}
	endpoint := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	if provider.name == Microsoft {
		endpoint = net.JoinHostPort("localhost", strconv.Itoa(port))
	}
	configuration := provider.config
	configuration.RedirectURL = "http://" + endpoint + callbackPath
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	results := make(chan oauthCallback, 1)
	var accepted atomic.Bool
	server := &http.Server{
		ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 6 * time.Second, WriteTimeout: 6 * time.Second,
		IdleTimeout: 4 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, incoming *http.Request) {
			query, err := url.ParseQuery(incoming.URL.RawQuery)
			if incoming.Method != http.MethodGet || incoming.Host != endpoint || incoming.URL.EscapedPath() != callbackPath ||
				err != nil || len(query["state"]) != 1 || subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state)) != 1 ||
				(len(query["iss"]) != 0 && (len(query["iss"]) != 1 || !provider.acceptsCallbackIssuer(query.Get("iss")))) {
				http.Error(writer, "Unverified authorization response.", http.StatusBadRequest)
				return
			}
			code, denied := query.Get("code"), query.Get("error")
			validCode := len(query["code"]) == 1 && len(query["error"]) == 0 && code != "" && len(code) <= 4096
			validDenial := len(query["code"]) == 0 && len(query["error"]) == 1 && denied != ""
			if !validCode && !validDenial {
				http.Error(writer, "Invalid authorization response.", http.StatusBadRequest)
				return
			}
			if !accepted.CompareAndSwap(false, true) {
				http.Error(writer, "Authorization response already received.", http.StatusConflict)
				return
			}
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
			writer.Header().Set("Cache-Control", "no-store")
			writer.Header().Set("Referrer-Policy", "no-referrer")
			callback := oauthCallback{code: code, denied: denied != ""}
			if _, err := io.WriteString(writer, "Authorization response received. Return to MailCLI.\n"); err != nil {
				// Preserve the verified response if the browser disconnects.
				results <- callback
				return
			}
			results <- callback
		}),
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	deadline, _ := ctx.Deadline()
	options := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("login_hint", request.LoginHint)}
	if provider.name == Google {
		options = append(options, oauth2.AccessTypeOffline, oauth2.ApprovalForce)
	} else {
		options = append(options, oauth2.SetAuthURLParam("response_mode", "query"))
	}
	link := configuration.AuthCodeURL(state, options...)
	if err := show(Challenge{URL: link, CallbackPort: port, ExpiresAt: deadline}); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, classifyProviderError(ctx.Err(), false)
	case serveErr := <-served:
		if errors.Is(serveErr, http.ErrServerClosed) && ctx.Err() != nil {
			return nil, classifyProviderError(ctx.Err(), false)
		}
		return nil, &Error{Code: CodeUnavailable, Message: "the Linux OAuth callback stopped before authorization"}
	case result := <-results:
		// The handler answered the browser before sending the result. A
		// graceful shutdown only flushes; it can outlast its budget when the
		// browser opened a second socket without a request, so a late close
		// never discards the received result: the listener is force-closed.
		closeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer stop()
		if err := server.Shutdown(closeCtx); err != nil {
			_ = server.Close()
		}
		if result.denied {
			return nil, &Error{Code: CodeDenied, Message: "OAuth authorization was denied"}
		}
		token, err := configuration.Exchange(provider.tokenContext(ctx), result.code, oauth2.VerifierOption(verifier))
		if err != nil {
			return nil, classifyProviderError(err, false)
		}
		return token, nil
	}
}

func (provider Provider) acceptsCallbackIssuer(issuer string) bool {
	if provider.name == Google {
		return issuer == provider.issuer
	}
	const personalDirectory = "9188040d-6c67-4c5b-b112-36a304b66dad"
	path, valid := strings.CutPrefix(issuer, microsoftAuthority)
	directory, versioned := strings.CutSuffix(path, "/v2.0")
	if !valid || !versioned || !validExternalUUID(directory) {
		return false
	}
	switch strings.TrimPrefix(provider.issuer, microsoftAuthority) {
	case "common":
		return true
	case "consumers":
		return strings.EqualFold(directory, personalDirectory)
	case "organizations":
		return !strings.EqualFold(directory, personalDirectory)
	default:
		return strings.EqualFold(issuer, provider.issuer+"/v2.0")
	}
}

func (provider Provider) authorizeDevice(ctx context.Context, show func(Challenge) error) (*oauth2.Token, error) {
	challenge, err := provider.requestDeviceChallenge(ctx)
	if err != nil {
		return nil, err
	}
	verification, err := url.Parse(challenge.VerificationURI)
	if err != nil || verification.Scheme != "https" || verification.User != nil || verification.Port() != "" ||
		verification.RawQuery != "" || verification.Fragment != "" || !microsoftVerificationURL(verification) ||
		challenge.DeviceCode == "" || len(challenge.DeviceCode) > 4096 || challenge.UserCode == "" || len(challenge.UserCode) > 64 ||
		strings.ContainsFunc(challenge.UserCode, func(r rune) bool { return r < '!' || r > '~' }) ||
		!challenge.Expiry.After(time.Now()) || challenge.Interval < 0 || challenge.Interval > 60 {
		return nil, &Error{Code: CodeUnavailable, Message: "Microsoft returned invalid device authorization instructions"}
	}
	if err := show(Challenge{URL: verification.String(), UserCode: challenge.UserCode, ExpiresAt: challenge.Expiry}); err != nil {
		return nil, err
	}
	token, err := provider.config.DeviceAccessToken(provider.tokenContext(ctx), &challenge)
	if err != nil {
		return nil, classifyProviderError(err, false)
	}
	return token, nil
}

func microsoftVerificationURL(destination *url.URL) bool {
	switch destination.Hostname() {
	case "microsoft.com", "www.microsoft.com", "login.microsoftonline.com":
		return destination.Path == "/devicelogin" || destination.Path == "/link"
	}
	return false
}

func (provider Provider) requestDeviceChallenge(ctx context.Context) (_ oauth2.DeviceAuthResponse, resultErr error) {
	form := url.Values{"client_id": {provider.config.ClientID}, "scope": {strings.Join(provider.config.Scopes, " ")}}
	// The OAuth library's device request does not attach its context. Bind the
	// initial request here, then use its RFC 8628 polling and slow-down logic.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.config.Endpoint.DeviceAuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return oauth2.DeviceAuthResponse{}, classifyProviderError(err, false)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	response, err := provider.exchangeClient().Do(request)
	if err != nil {
		return oauth2.DeviceAuthResponse{}, classifyProviderError(err, false)
	}
	defer func() {
		if err := response.Body.Close(); err != nil && resultErr == nil {
			resultErr = classifyProviderError(err, false)
		}
	}()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || len(data) > limit {
		return oauth2.DeviceAuthResponse{}, classifyProviderError(errors.Join(ctx.Err(), err), false)
	}
	if response.StatusCode != http.StatusOK {
		var providerError struct {
			Code string `json:"error"`
		}
		if err := json.Unmarshal(data, &providerError); err != nil {
			return oauth2.DeviceAuthResponse{}, classifyProviderError(errors.New("invalid device response"), false)
		}
		return oauth2.DeviceAuthResponse{}, classifyProviderError(&oauth2.RetrieveError{ErrorCode: providerError.Code}, false)
	}
	var challenge oauth2.DeviceAuthResponse
	if err := json.Unmarshal(data, &challenge); err != nil {
		return oauth2.DeviceAuthResponse{}, classifyProviderError(err, false)
	}
	return challenge, nil
}
