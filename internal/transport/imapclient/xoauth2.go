package imapclient

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"strings"

	"mailcli/internal/transport"
)

func (c *Client) authenticateXOAUTH2(ctx context.Context, sess *session, cfg transport.ImapConfig) error {
	secure, ok := sess.conn.(*tls.Conn)
	if !ok || len(secure.ConnectionState().VerifiedChains) == 0 || cfg.Password != "" {
		return imapXOAUTH2Error("XOAUTH2 requires verified TLS and one access token")
	}
	if !sess.xoauth2 {
		return imapXOAUTH2Error("verified IMAP session does not advertise XOAUTH2")
	}
	response, err := transport.XOAUTH2Response(cfg.Username, cfg.AccessToken)
	if err != nil {
		return imapXOAUTH2Error("invalid XOAUTH2 credentials")
	}
	defer wipeBytes(response)
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPTimeout, "IMAP XOAUTH2 deadline")
	}
	command := []byte(tag + " AUTHENTICATE XOAUTH2")
	sent := sess.saslInitial
	if sent {
		command = base64.StdEncoding.AppendEncode(append(command, ' '), response)
	}
	defer wipeBytes(command)
	if err := c.writeLineBytes(sess, command); err != nil {
		return imapXOAUTH2IOError(ctx)
	}
	var failed bool
	var budget responseBudget
	for range maxFlagResponseCount {
		line, size, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return imapXOAUTH2IOError(ctx)
		}
		if err := budget.consume(sess, size, false); err != nil {
			return err
		}
		switch {
		case line == "+" || strings.HasPrefix(line, "+ "):
			if failed || (!sent && strings.TrimSpace(line[1:]) != "") {
				return imapXOAUTH2Error("IMAP sent an unexpected XOAUTH2 challenge")
			}
			if !sent {
				encoded := base64.StdEncoding.AppendEncode(nil, response)
				err := c.writeLineBytes(sess, encoded)
				wipeBytes(encoded)
				if err != nil {
					return imapXOAUTH2IOError(ctx)
				}
				sent = true
			} else {
				// A server can return a SASL error challenge before the tagged
				// rejection. Acknowledge it without retaining its contents.
				if err := c.writeLine(sess, ""); err != nil {
					return imapXOAUTH2IOError(ctx)
				}
				failed = true
			}
		case strings.HasPrefix(line, tag+" "):
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil || !sent {
				return imapXOAUTH2Error("IMAP XOAUTH2 was rejected")
			}
			if status != "OK" || failed {
				rejection := imapAuthenticateRejection(line, tag, status, "IMAP XOAUTH2 was rejected")
				if failure, ok := errors.AsType[*transport.TransportError](rejection); ok && failure.Code == transport.CodeIMAPAuthFailed {
					failure.Err = transport.ErrOAuthAccessRejected
				}
				return rejection
			}
			if err := sess.readStatusCapabilities(line, tag, "AUTHENTICATE"); err != nil {
				return imapXOAUTH2Error("invalid authenticated IMAP capabilities")
			}
			return nil
		case strings.HasPrefix(strings.ToUpper(line), "* BYE"):
			return imapXOAUTH2Error("IMAP ended the authentication session")
		}
	}
	return imapXOAUTH2Error("IMAP XOAUTH2 exceeded its response budget")
}

func imapXOAUTH2Error(message string) error {
	return &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: message}
}

func imapXOAUTH2IOError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return wrapIOError(ctx, err, transport.CodeIMAPAuthFailed, "IMAP XOAUTH2 I/O")
	}
	return imapXOAUTH2Error("IMAP XOAUTH2 I/O failed")
}
