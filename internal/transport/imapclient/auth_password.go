package imapclient

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"strings"
	"unicode/utf8"

	"mailcli/internal/transport"
)

func (c *Client) authenticatePassword(ctx context.Context, sess *session, cfg transport.ImapConfig) error {
	// A greeting without CAPABILITY leaves LOGINDISABLED unknown; ask once
	// before choosing between LOGIN and SASL PLAIN.
	if !sess.capabilitiesKnown {
		if err := c.refreshCapabilities(ctx, sess); err != nil {
			return err
		}
	}
	nonASCII := func(r rune) bool { return r >= utf8.RuneSelf }
	if !sess.loginDisabled && !strings.ContainsFunc(cfg.Username, nonASCII) && !strings.ContainsFunc(cfg.Password, nonASCII) {
		return c.doLogin(ctx, sess, sess.nextTag(), cfg)
	}
	secure, ok := sess.conn.(*tls.Conn)
	if !ok || len(secure.ConnectionState().VerifiedChains) == 0 {
		return &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "IMAP SASL PLAIN requires verified TLS"}
	}
	if !sess.plainAuth {
		return &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "the verified IMAP server does not advertise AUTH=PLAIN for these credentials"}
	}
	control := func(r rune) bool { return r < 0x20 || r == 0x7f }
	if cfg.Username == "" || cfg.Password == "" || !utf8.ValidString(cfg.Username) || !utf8.ValidString(cfg.Password) ||
		strings.ContainsFunc(cfg.Username, control) || strings.ContainsFunc(cfg.Password, control) ||
		len(cfg.Username) > maxIMAPResponseLineBytes/4 || len(cfg.Password) > maxIMAPResponseLineBytes/4 {
		return &transport.TransportError{Code: transport.CodeIMAPInvalidValue, Message: "invalid IMAP SASL PLAIN credential input"}
	}
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP AUTHENTICATE deadline")
	}
	if err := c.writeLine(sess, tag+" AUTHENTICATE PLAIN"); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPAuthFailed, "IMAP AUTHENTICATE write")
	}
	var budget responseBudget
	sent := false
	for range maxFlagResponseCount {
		line, wireBytes, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return wrapIOError(ctx, err, transport.CodeIMAPAuthFailed, "IMAP AUTHENTICATE read")
		}
		if err := budget.consume(sess, wireBytes, false); err != nil {
			return err
		}
		switch {
		case line == "+" || strings.HasPrefix(line, "+ "):
			if sent || strings.TrimSpace(line[1:]) != "" {
				return malformedTaggedCommandResponse(sess, "AUTHENTICATE", errors.New("unexpected SASL PLAIN continuation"))
			}
			raw := make([]byte, 0, len(cfg.Username)+len(cfg.Password)+2)
			raw = append(raw, 0)
			raw = append(raw, cfg.Username...)
			raw = append(raw, 0)
			raw = append(raw, cfg.Password...)
			encoded := base64.StdEncoding.AppendEncode(nil, raw)
			wipeBytes(raw)
			sendErr := c.writeLineBytes(sess, encoded)
			wipeBytes(encoded)
			if sendErr != nil {
				return wrapIOError(ctx, sendErr, transport.CodeIMAPAuthFailed, "IMAP AUTHENTICATE response")
			}
			sent = true
		case line == tag || strings.HasPrefix(line, tag+" "):
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil {
				return malformedTaggedCommandResponse(sess, "AUTHENTICATE", err)
			}
			if status != "OK" {
				return &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "IMAP SASL PLAIN authentication was rejected"}
			}
			if !sent {
				return malformedTaggedCommandResponse(sess, "AUTHENTICATE", errors.New("authentication completed before the SASL response"))
			}
			return sess.readStatusCapabilities(line, tag, "AUTHENTICATE")
		case strings.HasPrefix(strings.ToUpper(line), "* BYE"):
			return &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "IMAP ended the authentication session"}
		}
	}
	return completionResponseLimitExceeded(sess, "AUTHENTICATE response lines", maxFlagResponseCount)
}
