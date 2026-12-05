package imapclient

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"mailcli/internal/transport"
)

// WaitForMirrorIdle treats IMAP IDLE updates as hints to run the normal
// inventory. It owns a read session and never acquires the mutation lock.
func (c *Client) WaitForMirrorIdle(ctx context.Context, config transport.ImapConfig, mailbox string, interval time.Duration, onArmed func()) (bool, bool, error) {
	ps, release, err := c.acquire(ctx, config)
	if err != nil {
		return false, false, err
	}
	defer release()
	session := ps.sess
	if !session.capabilitiesKnown {
		if err := c.refreshCapabilities(ctx, session); err != nil {
			return false, false, err
		}
	}
	if !session.idle {
		return false, false, nil
	}
	quoted, err := safeQuoteIMAP(mailbox)
	if err != nil {
		return true, false, err
	}
	ps.selected, ps.uidvalidity = "", 0
	if _, err := c.examineMirror(ctx, session, quoted, "", MirrorBaseline, MirrorCheckpoint{}); err != nil {
		return true, false, err
	}
	if err := c.setDeadline(ctx, session); err != nil {
		return true, false, err
	}
	tag := session.nextTag()
	if err := c.writeLine(session, tag+" IDLE"); err != nil {
		return true, false, err
	}
	armed, completed, changed := false, false, false
	defer func() {
		if !completed {
			session.dirty = true
		}
	}()
	budget := responseBudget{}
	for range maxFlagResponseCount {
		if armed && session.br.Buffered() == 0 {
			// Peek consumes nothing, so a quiet period that ends at the
			// deadline leaves the stream intact for a regular DONE.
			if _, err := session.br.Peek(1); err != nil {
				var network net.Error
				if errors.As(err, &network) && network.Timeout() && ctx.Err() == nil {
					// A connection that died silently fails the DONE exchange.
					// The deferred mark discards the session like a timed-out
					// read; the next periodic inventory reconnects.
					if err := c.finishMirrorIdle(ctx, session, tag, &completed); err != nil && ctx.Err() != nil {
						return true, changed, err
					}
					return true, changed, nil
				}
				session.dirty = true
				return true, changed, wrapCommandIOError(ctx, err, "IMAP IDLE read")
			}
		}
		line, wireBytes, err := c.readLineWithWireByteCount(session)
		if err != nil {
			var network net.Error
			if armed && errors.As(err, &network) && network.Timeout() && ctx.Err() == nil {
				// Discard a timed-out socket. The next periodic inventory
				// obtains a new authenticated session and proves coverage.
				return true, changed, nil
			}
			return true, changed, wrapCommandIOError(ctx, err, "IMAP IDLE read")
		}
		if err := budget.consume(session, wireBytes, false); err != nil {
			return true, changed, err
		}
		if strings.HasPrefix(line, tag+" ") {
			status, err := parseTaggedCompletionStatus(line, tag)
			if err != nil {
				return true, changed, malformedTaggedCommandResponse(session, "IDLE", err)
			}
			completed = true
			if status == "NO" || status == "BAD" {
				return false, changed, nil
			}
			return true, changed, nil
		}
		if strings.HasPrefix(line, "+") && !armed {
			if err := c.setDeadlineFor(ctx, session, interval); err != nil {
				return true, changed, err
			}
			armed = true
			if onArmed != nil {
				onArmed()
			}
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "*" && strings.EqualFold(fields[1], "BYE") {
			return true, changed, &transport.TransportError{Code: transport.CodeIMAPConnectFailed, Message: "the IMAP server ended the idle session"}
		}
		if len(fields) >= 2 && fields[0] == "*" && strings.EqualFold(fields[1], "VANISHED") {
			changed = true
		}
		if len(fields) >= 3 && fields[0] == "*" {
			switch strings.ToUpper(fields[2]) {
			case "EXISTS", "EXPUNGE", "RECENT", "FETCH":
				changed = true
			}
		}
		if armed && changed {
			return true, true, c.finishMirrorIdle(ctx, session, tag, &completed)
		}
	}
	return true, changed, completionResponseLimitExceeded(session, "IDLE response lines", maxFlagResponseCount)
}

// finishMirrorIdle ends IDLE with DONE and its tagged OK, which keeps the
// session reusable; any other outcome leaves it marked for closing.
func (c *Client) finishMirrorIdle(ctx context.Context, session *session, tag string, completed *bool) error {
	if err := c.setDeadline(ctx, session); err != nil {
		return err
	}
	if err := c.writeLine(session, "DONE"); err != nil {
		return err
	}
	status, responseText, err := c.readFinal(ctx, session, tag, "IDLE", transport.CodeIMAPConnectFailed)
	if err != nil {
		return err
	}
	if status != "OK" {
		return taggedCommandRejection("IDLE", status, responseText)
	}
	*completed = true
	return nil
}
