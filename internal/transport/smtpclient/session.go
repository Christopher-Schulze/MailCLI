package smtpclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"

	"mailcli/internal/transport"
)

// ehloAddressLiteral is the EHLO argument: a syntactically valid RFC 5321
// address literal that names no real host. The local interface address would
// leak the private network address into every Received header, and
// "localhost" is not a fully qualified domain.
const ehloAddressLiteral = "[127.0.0.1]"

// Probe verifies the SMTP submission endpoint and credentials without issuing
// MAIL, RCPT, or DATA.
func (c *Client) Probe(ctx context.Context, cfg transport.SubmitConfig) error {
	client, replies, closeSession, err := c.openSession(ctx, cfg, false)
	if err != nil {
		return err
	}
	defer closeSession()
	if err := bumpDeadline(replies, ctx); err != nil {
		return sessionError(ctx, "QUIT", err)
	}
	if err := client.Quit(); err != nil {
		if cfg.AccessToken != "" {
			return &transport.TransportError{Code: transport.ErrorCode(sessionError(ctx, "QUIT", err)), Message: "SMTP verification could not close the authenticated session", Err: ctx.Err()}
		}
		return sessionError(ctx, "QUIT", err)
	}
	return nil
}

// openSession dials and authenticates. When the server rejects the OAuth
// access token and the configuration carries a renewer, it renews the token
// once and dials once more; a second rejection is returned.
func (c *Client) openSession(ctx context.Context, cfg transport.SubmitConfig, requiresUTF8 bool) (
	*smtp.Client, *replyBudgetConn, func(), error,
) {
	client, conn, closeSession, err := c.openSessionOnce(ctx, cfg, requiresUTF8)
	if err == nil || cfg.OAuthRenewer == nil || cfg.AccessToken == "" || !errors.Is(err, transport.ErrOAuthAccessRejected) {
		return client, conn, closeSession, err
	}
	token, renewErr := cfg.OAuthRenewer.Renew(ctx, cfg.AccessToken)
	if renewErr != nil {
		return nil, nil, nil, renewErr
	}
	if token == "" || token == cfg.AccessToken {
		return nil, nil, nil, err
	}
	cfg.AccessToken = token
	return c.openSessionOnce(ctx, cfg, requiresUTF8)
}

func (c *Client) openSessionOnce(ctx context.Context, cfg transport.SubmitConfig, requiresUTF8 bool) (
	client *smtp.Client, conn *replyBudgetConn, closeSession func(), resultErr error,
) {
	stopNotice := transport.StartPhaseNotice(ctx, "the SMTP server", cfg.Host)
	defer func() {
		if resultErr != nil {
			stopNotice()
		}
	}()
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	raw, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, nil, dialError(ctx, addr, err)
	}
	replies := &replyBudgetConn{Conn: raw}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	var wire net.Conn = replies
	cleanup := func() {
		stop()
		_ = wire.Close()
	}
	defer func() {
		if resultErr != nil {
			cleanup()
		}
	}()
	tlsConfig := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
	if c.tlsConfig != nil {
		tlsConfig = c.tlsConfig.Clone()
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = cfg.Host
		}
	}
	if err := bumpDeadline(replies, ctx); err != nil {
		return nil, nil, nil, sessionError(ctx, "greeting", err)
	}
	if cfg.ImplicitTLS {
		replies.remaining = maxStartTLSReplyBytes
		secure := tls.Client(replies, tlsConfig)
		if err := secure.HandshakeContext(ctx); err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, timeoutError(ctx, "TLS handshake")
			}
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPTLSFailed, Message: "implicit SMTP TLS handshake failed", Err: err}
		}
		wire = secure
		if err := bumpDeadline(replies, ctx); err != nil {
			return nil, nil, nil, sessionError(ctx, "greeting", err)
		}
	}
	opened, err := smtp.NewClient(wire, cfg.Host)
	if err != nil {
		return nil, nil, nil, sessionError(ctx, "greeting", err)
	}
	cleanup = func() {
		stop()
		_ = opened.Close()
	}
	if err := bumpDeadline(replies, ctx); err != nil {
		return nil, nil, nil, sessionError(ctx, "EHLO", err)
	}
	if err := opened.Hello(ehloAddressLiteral); err != nil {
		return nil, nil, nil, sessionError(ctx, "EHLO", err)
	}
	if !cfg.ImplicitTLS {
		if ok, _ := opened.Extension("STARTTLS"); !ok {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPTLSFailed, Message: "server does not advertise STARTTLS"}
		}
		if err := bumpDeadline(replies, ctx); err != nil {
			return nil, nil, nil, sessionError(ctx, "STARTTLS", err)
		}
		replies.remaining = maxStartTLSReplyBytes
		if err := opened.StartTLS(tlsConfig); err != nil {
			return nil, nil, nil, startTLSError(ctx, err)
		}
	}
	if requiresUTF8 {
		utf8Supported, _ := opened.Extension("SMTPUTF8")
		eightBitSupported, _ := opened.Extension("8BITMIME")
		if !utf8Supported || !eightBitSupported {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPUTF8Unsupported, Message: "internationalized envelope or MIME headers require SMTPUTF8 and 8BITMIME on the verified session"}
		}
	}
	if err := bumpDeadline(replies, ctx); err != nil {
		return nil, nil, nil, sessionError(ctx, "AUTH", err)
	}
	_, mechanisms := opened.Extension("AUTH")
	mechanism := "PLAIN"
	state, tlsActive := opened.TLSConnectionState()
	verified := tlsActive && len(state.VerifiedChains) > 0
	var auth smtp.Auth
	if cfg.AccessToken != "" {
		if !verified || cfg.Password != "" {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "SMTP XOAUTH2 requires verified TLS and one access token"}
		}
		response, err := transport.XOAUTH2Response(cfg.Username, cfg.AccessToken)
		if err != nil {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "invalid SMTP XOAUTH2 credentials"}
		}
		defer clear(response)
		if !hasSMTPMechanism(mechanisms, "XOAUTH2") {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "verified SMTP session does not advertise AUTH XOAUTH2"}
		}
		mechanism, auth = "XOAUTH2", &smtpXOAUTH2{host: cfg.Host, response: response}
	} else {
		if !verified {
			return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPTLSFailed, Message: "SMTP password authentication requires verified TLS"}
		}
		legacyPlain, _ := opened.Extension("AUTH=PLAIN")
		legacyLogin, legacyLoginMechanisms := opened.Extension("AUTH=LOGIN")
		plainOffered := legacyPlain || hasSMTPMechanism(mechanisms, "PLAIN") || hasSMTPMechanism(legacyLoginMechanisms, "PLAIN")
		loginOffered := legacyLogin || hasSMTPMechanism(mechanisms, "LOGIN")
		if loginOffered && !plainOffered {
			mechanism, auth = "LOGIN", &smtpLOGIN{host: cfg.Host, username: cfg.Username, password: cfg.Password}
		} else {
			auth = smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
		}
	}
	if err := opened.Auth(auth); err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, timeoutError(ctx, "AUTH")
		}
		failure := &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "AUTH " + mechanism + " rejected"}
		if boundedReply, ok := errors.AsType[*transport.TransportError](err); ok {
			failure.Err = boundedReply
		} else if reply, ok := errors.AsType[*textproto.Error](err); ok {
			if reply.Code >= 400 && reply.Code < 500 {
				// RFC 4954 454: a temporary authentication failure, not a
				// rejected credential.
				failure.Code = transport.CodeSMTPAuthUnavailable
			}
			safe := &textproto.Error{Code: reply.Code}
			status, _, _ := strings.Cut(reply.Msg, " ")
			switch status {
			case "5.7.139":
				safe.Msg = "5.7.139 policy rejected authenticated submission"
			case "5.7.8":
				safe.Msg = "5.7.8 invalid authentication credentials"
			}
			failure.Err = safe
			if mechanism == "XOAUTH2" && failure.Code == transport.CodeSMTPAuthFailed {
				failure.Err = errors.Join(transport.ErrOAuthAccessRejected, safe)
			}
		}
		return nil, nil, nil, failure
	}
	return opened, replies, func() {
		stopNotice()
		cleanup()
	}, nil
}

func hasSMTPMechanism(list, mechanism string) bool {
	for advertised := range strings.FieldsSeq(list) {
		if strings.EqualFold(advertised, mechanism) {
			return true
		}
	}
	return false
}
