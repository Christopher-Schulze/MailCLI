package imapclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"

	"mailcli/internal/transport"
)

// Probe opens a verified authenticated read session without materializing mail
// or changing mailbox state. The caller owns the pool lifecycle.
func (c *Client) Probe(ctx context.Context, cfg transport.ImapConfig) error {
	_, release, err := c.acquireIndependent(ctx, cfg)
	if err != nil {
		return err
	}
	release()
	return nil
}

func (c *Client) startTLS(ctx context.Context, sess *session, host string) error {
	if err := c.refreshCapabilities(ctx, sess); err != nil {
		return err
	}
	if !sess.startTLSSupported {
		return wrapDialError(ctx, errors.New("IMAP server does not advertise required STARTTLS"))
	}
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return wrapDialError(ctx, err)
	}
	if err := c.writeLine(sess, tag+" STARTTLS"); err != nil {
		return wrapDialError(ctx, err)
	}
	status, _, err := c.readFinal(ctx, sess, tag, "STARTTLS", transport.CodeIMAPConnectFailed)
	if err != nil {
		return wrapDialError(ctx, err)
	}
	if status != "OK" || sess.br.Buffered() != 0 {
		return wrapDialError(ctx, errors.New("IMAP server did not complete a clean STARTTLS upgrade"))
	}
	secure := tls.Client(sess.conn, c.tlsConfig(host))
	if err := secure.HandshakeContext(ctx); err != nil {
		return wrapDialError(ctx, err)
	}
	// Discard all observations from before the verified handshake.
	*sess = session{
		conn: secure, br: bufio.NewReader(secure), bw: bufio.NewWriter(secure), nextTag: sess.nextTag,
		mailboxEncoding: transport.MailboxEncodingModifiedUTF7,
	}
	return c.refreshCapabilities(ctx, sess)
}
