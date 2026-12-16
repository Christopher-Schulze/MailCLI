package imapclient

import (
	"bytes"
	"context"
	"fmt"
	"io"
	mail "net/mail"
	"strings"
	"sync"
	"time"

	"mailcli/internal/transport"
)

// AppendToSent implements transport.SentMirror. It runs on its own dedicated
// connection: the LOGIN/LIST/SELECT/SEARCH/APPEND/LOGOUT sequence is
// self-contained and is not retained in the reusable session set. Its
// reservation still counts against the account connection limit and excludes
// concurrent reads and mutations for that identity.
func (c *Client) AppendToSent(ctx context.Context, cfg transport.ImapConfig, msg []byte, messageID string) (transport.AppendEvidence, error) {
	return c.AppendToSentReader(ctx, cfg, bytes.NewReader(msg), int64(len(msg)), messageID)
}

// AppendToSentReader mirrors a replayable message source without retaining
// the complete RFC 5322 payload in memory.
func (c *Client) AppendToSentReader(ctx context.Context, cfg transport.ImapConfig, msg io.Reader, size int64, messageID string) (transport.AppendEvidence, error) {
	var empty transport.AppendEvidence
	if size < 0 {
		return empty, &transport.TransportError{
			Code:    transport.CodeIMAPInvalidValue,
			Message: "message size cannot be negative",
		}
	}
	normalizedMessageID, err := normalizeMessageID(messageID)
	if err != nil {
		return empty, err
	}
	messageID = normalizedMessageID

	if cfg.Host == "" {
		return empty, &transport.TransportError{
			Code:    transport.CodeIMAPSentMailboxNotFound,
			Message: "IMAP host is empty",
		}
	}
	releaseConnection, err := c.acquireDedicated(ctx, cfg)
	if err != nil {
		return empty, err
	}
	defer releaseConnection()

	sess, err := c.connect(ctx, cfg)
	if err != nil {
		return empty, err
	}
	var closeOnce sync.Once
	closeConn := func() { closeOnce.Do(func() { _ = sess.conn.Close() }) }
	defer closeConn()
	stopCancellation := context.AfterFunc(ctx, closeConn)
	defer stopCancellation()

	sentBox := cfg.SentMailbox
	var listed *transport.MailboxInfo
	if sentBox == "" {
		mailboxes, err := c.doList(ctx, sess, sess.nextTag())
		if err != nil {
			return empty, err
		}
		selected, err := pickSent(mailboxes)
		if err != nil {
			return empty, err
		}
		sentBox, listed = selected.WireName, &selected
	}

	selected, err := c.doSelectInfo(ctx, sess, sess.nextTag(), sentBox)
	if err != nil {
		return empty, err
	}
	if cfg.SentMailbox != "" {
		if err := checkUIDValidity(cfg.SentUIDValidity, selected.uidvalidity); err != nil {
			return empty, err
		}
	}

	uid, matchCount, err := c.exactSentMatch(ctx, sess, sentBox, messageID)
	if err != nil {
		return empty, err
	}
	if matchCount == 1 {
		_ = c.doLogout(ctx, sess, sess.nextTag())
		return transport.AppendEvidence{
			Mailbox: sentBox, Appended: false, MatchCount: matchCount,
			UIDValidity: selected.uidvalidity, UID: uid, Listed: listed,
		}, nil
	}

	completion, err := c.doAppend(ctx, sess, sess.nextTag(), sentBox, msg, size)
	if err != nil {
		return empty, err
	}
	if cfg.SentMailbox != "" {
		validity, uid, err := taggedAppendUID(completion)
		if err != nil {
			return empty, appendOutcomeUnknown(err)
		}
		if uid != 0 {
			if err := checkUIDValidity(cfg.SentUIDValidity, validity); err != nil {
				return empty, appendOutcomeUnknown(err)
			}
			live, err := c.doSelectInfo(ctx, sess, sess.nextTag(), sentBox)
			if err != nil {
				return empty, appendOutcomeUnknown(err)
			}
			if err := checkUIDValidity(validity, live.uidvalidity); err != nil {
				return empty, appendOutcomeUnknown(err)
			}
			if err := c.verifyMessageID(ctx, sess, uid, messageID); err != nil {
				return empty, appendOutcomeUnknown(err)
			}
			_ = c.doLogout(ctx, sess, sess.nextTag())
			return transport.AppendEvidence{
				Mailbox: sentBox, Appended: true, UIDValidity: validity, UID: uid, AppendUID: true,
			}, nil
		}
	}
	uid, matchCount, err = c.appendedSentMatch(ctx, sess, sentBox, messageID, selected.uidvalidity)
	if err != nil {
		if transport.ErrorCode(err) == transport.CodeIMAPAmbiguousMessageID {
			return empty, err
		}
		return empty, appendOutcomeUnknown(err)
	}
	if matchCount == 0 {
		return empty, appendOutcomeUnknown(
			fmt.Errorf("Message-ID %s was not visible after APPEND", messageID),
		)
	}

	_ = c.doLogout(ctx, sess, sess.nextTag())
	return transport.AppendEvidence{
		Mailbox: sentBox, Appended: true, MatchCount: 1,
		UIDValidity: selected.uidvalidity, UID: uid, Listed: listed,
	}, nil
}

// defaultSentRecheckDelays returns the waits before each repeated search for a
// message that a completed APPEND stored but the Sent mailbox does not show yet.
func defaultSentRecheckDelays() []time.Duration {
	return []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
}

// appendedSentMatch finds the message that was just appended. Some servers
// show a new message a moment later, so while there is no exact match it waits,
// selects the mailbox again and repeats the search. It never appends again; a
// copy that is visible at once costs no wait and no extra command.
func (c *Client) appendedSentMatch(ctx context.Context, sess *session, mailbox, messageID string, uidValidity uint32) (uint32, int, error) {
	delays := c.sentRecheckDelays
	if delays == nil {
		delays = defaultSentRecheckDelays()
	}
	uid, matches, err := c.exactSentMatch(ctx, sess, mailbox, messageID)
	for _, delay := range delays {
		if err != nil || matches != 0 {
			break
		}
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(delay):
		}
		live, selectErr := c.doSelectInfo(ctx, sess, sess.nextTag(), mailbox)
		if selectErr != nil {
			return 0, 0, selectErr
		}
		if validityErr := checkUIDValidity(uidValidity, live.uidvalidity); validityErr != nil {
			return 0, 0, validityErr
		}
		uid, matches, err = c.exactSentMatch(ctx, sess, mailbox, messageID)
	}
	return uid, matches, err
}

func taggedAppendUID(completion string) (uint32, uint32, error) {
	code := leadingTaggedResponseCode(completion)
	if code == nil || *code != "APPENDUID" {
		return 0, 0, nil
	}
	text, _ := bracketedResponseCode(completion)
	fields := strings.Fields(text)
	if len(fields) != 3 {
		return 0, 0, fmt.Errorf("invalid tagged APPENDUID response")
	}
	validity, err := parsePositiveUIDValue(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid APPENDUID generation: %w", err)
	}
	uid, err := parsePositiveUIDValue(fields[2])
	if err != nil {
		return 0, 0, fmt.Errorf("invalid APPENDUID message UID: %w", err)
	}
	return validity, uid, nil
}

// exactSentMatch runs one UID SEARCH (a case-insensitive substring match) and
// verifies every candidate's exact Message-ID header. It returns the exact
// match count; more than one exact match is ambiguous, and any incomplete
// verification aborts before an APPEND decision.
func (c *Client) exactSentMatch(ctx context.Context, sess *session, mailbox, messageID string) (uint32, int, error) {
	uids, err := c.doUIDSearch(ctx, sess, sess.nextTag(), messageID)
	if err != nil {
		return 0, 0, err
	}
	uid, matches, err := c.exactCandidateMatches(ctx, sess, uids, messageID)
	if err != nil {
		return 0, 0, err
	}
	if matches > 1 {
		return 0, matches, ambiguousMessageIDError(mailbox, messageID, matches)
	}
	return uid, matches, nil
}

func ambiguousMessageIDError(mailbox, messageID string, count int) error {
	return &transport.TransportError{
		Code: transport.CodeIMAPAmbiguousMessageID,
		Message: fmt.Sprintf(
			"Sent mailbox %q contains %d messages with Message-ID %s",
			mailbox, count, messageID,
		),
	}
}

func (c *Client) verifyMessageID(ctx context.Context, sess *session, uid uint32, messageID string) error {
	normalizedMessageID, err := normalizeMessageID(messageID)
	if err != nil {
		return err
	}
	matched, err := c.checkMessageIDNormalized(ctx, sess, uid, normalizedMessageID)
	if err != nil {
		return err
	}
	if !matched {
		return messageIDNotFoundError(uid, normalizedMessageID)
	}
	return nil
}

// checkMessageIDNormalized fetches one bounded header block without setting
// Seen and reports whether the candidate contains exactly the requested
// Message-ID. A valid but different header is a normal SEARCH false positive;
// malformed, missing, or duplicate headers remain explicit identity errors.
func (c *Client) checkMessageIDNormalized(
	ctx context.Context,
	sess *session,
	uid uint32,
	normalizedMessageID string,
) (bool, error) {
	if err := validateMessageUID(uid); err != nil {
		return false, err
	}
	tag := sess.nextTag()
	if err := c.setDeadline(ctx, sess); err != nil {
		return false, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP Message-ID FETCH deadline")
	}
	cmd := fmt.Sprintf("%s UID FETCH %d (BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])", tag, uid)
	if err := c.writeLine(sess, cmd); err != nil {
		return false, wrapIOError(ctx, err, transport.CodeIMAPFetchFailed, "IMAP Message-ID FETCH write")
	}
	raw, err := c.readFetchLiteral(ctx, sess, tag, uid, maxMessageIDHeaderBytes, "BODY[HEADER.FIELDS (MESSAGE-ID)]")
	if err != nil {
		return false, err
	}
	return messageIDHeaderMatches(raw, uid, normalizedMessageID)
}

// messageIDHeaderMatches reports whether one fetched header block carries
// exactly the requested normalized Message-ID.
func messageIDHeaderMatches(raw []byte, uid uint32, normalizedMessageID string) (bool, error) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return false, messageIDNotFoundError(uid, normalizedMessageID)
	}
	var values []string
	for key, headers := range message.Header {
		if strings.EqualFold(key, "Message-ID") {
			values = append(values, headers...)
		}
	}
	if len(values) != 1 {
		return false, messageIDNotFoundError(uid, normalizedMessageID)
	}
	actual, err := normalizeMessageID(strings.TrimSpace(values[0]))
	if err != nil {
		return false, messageIDNotFoundError(uid, normalizedMessageID)
	}
	return actual == normalizedMessageID, nil
}

func messageIDNotFoundError(uid uint32, messageID string) error {
	return &transport.TransportError{
		Code: transport.CodeIMAPMessageNotFound,
		Message: fmt.Sprintf(
			"IMAP candidate UID %d did not contain the exact Message-ID %s",
			uid, messageID,
		),
	}
}
