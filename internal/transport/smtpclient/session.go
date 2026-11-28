package smtpclient

import (
	"context"
	"crypto/tls"
	"net"
	"net/smtp"
	"strconv"
	"strings"

	"mailcli/internal/transport"
)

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
		return sessionError(ctx, "QUIT", err)
	}
	return nil
}

func (c *Client) openSession(ctx context.Context, cfg transport.SubmitConfig, requiresUTF8 bool) (
	client *smtp.Client, conn *replyBudgetConn, closeSession func(), resultErr error,
) {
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
	if err := opened.Hello("localhost"); err != nil {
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
	plainOffered := false
	for mechanism := range strings.FieldsSeq(mechanisms) {
		if strings.EqualFold(mechanism, "PLAIN") {
			plainOffered = true
			break
		}
	}
	if !plainOffered {
		return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "verified SMTP session does not advertise AUTH PLAIN"}
	}
	if err := opened.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
		if ctx.Err() != nil {
			return nil, nil, nil, timeoutError(ctx, "AUTH")
		}
		return nil, nil, nil, &transport.TransportError{Code: transport.CodeSMTPAuthFailed, Message: "AUTH PLAIN rejected", Err: err}
	}
	return opened, replies, cleanup, nil
}
