package imapclient

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"mailcli/internal/transport"
)

// ListMailboxes returns all mailboxes on the IMAP server with their flags.
func (c *Client) ListMailboxes(ctx context.Context, cfg transport.ImapConfig) ([]transport.MailboxInfo, error) {
	ps, release, err := c.acquireIndependent(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	return c.listMailboxes(ctx, ps)
}

func (c *Client) listMailboxes(ctx context.Context, ps *pooledSession) ([]transport.MailboxInfo, error) {
	mboxes, err := c.doList(ctx, ps.sess, ps.sess.nextTag())
	if err != nil {
		return nil, err
	}
	return listMailboxInfo(mboxes), nil
}

// ListMirrorMailboxes preserves bounded, individually parsed rows on partial
// catalog errors. Callers must treat a nonnil error as an incomplete catalog.
func (c *Client) ListMirrorMailboxes(ctx context.Context, cfg transport.ImapConfig) ([]transport.MailboxInfo, error) {
	pooled, release, err := c.acquireIndependent(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer release()
	mailboxes, err := c.collectList(ctx, pooled.sess, pooled.sess.nextTag())
	return listMailboxInfo(mailboxes), err
}

func listMailboxInfo(mboxes []mailbox) []transport.MailboxInfo {
	infos := make([]transport.MailboxInfo, len(mboxes))
	for i, m := range mboxes {
		wireName := m.wireName
		if wireName == "" {
			wireName = m.name
		}
		infos[i] = transport.MailboxInfo{
			Name: wireName, WireName: wireName,
			DisplayName: m.displayName, DisplayPath: append([]string(nil), m.displayPath...),
			Delimiter: m.delimiter, Encoding: m.encoding,
			Flags: append([]string(nil), m.flags...),
		}
	}
	return infos
}

// SearchUID treats UID SEARCH as candidate discovery, then verifies every
// candidate's bounded Message-ID header before returning an exact UID and
// count. A valid but different header is discarded as a SEARCH false positive.
func (c *Client) SearchUID(ctx context.Context, cfg transport.ImapConfig, mailbox string, messageID string) (uint32, uint32, int, error) {
	normalizedMessageID, err := normalizeMessageID(messageID)
	if err != nil {
		return 0, 0, 0, err
	}
	ps, release, err := c.acquire(ctx, cfg)
	if err != nil {
		return 0, 0, 0, err
	}
	defer release()
	return c.searchUIDOnSession(ctx, ps, mailbox, messageID, normalizedMessageID)
}

// searchUIDOnSession selects the mailbox on a borrowed session and returns the
// exact match of a normalized Message-ID; it is shared by SearchUID and the
// destination check of a guarded COPY, which runs on its mutation session.
func (c *Client) searchUIDOnSession(
	ctx context.Context,
	ps *pooledSession,
	mailbox string,
	messageID string,
	normalizedMessageID string,
) (uint32, uint32, int, error) {
	info, err := c.ensureSelected(ctx, ps, mailbox)
	if err != nil {
		return 0, 0, 0, err
	}

	uids, err := c.doUIDSearch(ctx, ps.sess, ps.sess.nextTag(), normalizedMessageID)
	if err != nil {
		return 0, 0, 0, err
	}

	if len(uids) == 0 {
		return 0, info.uidvalidity, 0, &transport.TransportError{
			Code:    transport.CodeIMAPMessageNotFound,
			Message: fmt.Sprintf("message %s not found in mailbox %s", messageID, mailbox),
		}
	}

	exactUID, exactMatches, err := c.verifySearchCandidates(
		ctx, ps.sess, uids, normalizedMessageID, mailbox,
	)
	if err != nil {
		return 0, info.uidvalidity, 0, err
	}
	return exactUID, info.uidvalidity, exactMatches, nil
}

func (c *Client) verifySearchCandidates(
	ctx context.Context,
	sess *session,
	uids []uint32,
	messageID string,
	mailbox string,
) (uint32, int, error) {
	exactUID, exactMatches, err := c.exactCandidateMatches(ctx, sess, uids, messageID)
	if err != nil {
		return 0, 0, err
	}
	if exactMatches == 0 {
		return 0, 0, &transport.TransportError{
			Code:    transport.CodeIMAPMessageNotFound,
			Message: fmt.Sprintf("message %s did not have an exact Message-ID header in mailbox %s", messageID, mailbox),
		}
	}
	return exactUID, exactMatches, nil
}

// exactCandidateMatches checks every SEARCH candidate's bounded Message-ID
// header and returns the last exact UID with the exact match count.
func (c *Client) exactCandidateMatches(ctx context.Context, sess *session, uids []uint32, messageID string) (uint32, int, error) {
	var exactUID uint32
	exactMatches := 0
	for _, candidateUID := range uids {
		matched, err := c.checkMessageIDNormalized(ctx, sess, candidateUID, messageID)
		if err != nil {
			return 0, 0, err
		}
		if matched {
			exactUID = candidateUID
			exactMatches++
		}
	}
	return exactUID, exactMatches, nil
}

// ensureSelected switches the pooled session to mailbox when needed and
// returns the SELECT-time info. Repeated read commands on the same mailbox
// reuse the cached UIDVALIDITY; mutations call ensureSelectedFresh.
func (c *Client) ensureSelected(ctx context.Context, ps *pooledSession, mailbox string) (selectInfo, error) {
	if sameMailboxName(ps.selected, mailbox) {
		return selectInfo{uidvalidity: ps.uidvalidity}, nil
	}
	info, err := c.doSelectInfo(ctx, ps.sess, ps.sess.nextTag(), mailbox)
	if err != nil {
		// A failed SELECT deselects the current mailbox (RFC 3501): the
		// cached state is stale, but the authenticated connection stays.
		ps.selected = ""
		ps.uidvalidity = 0
		return info, err
	}
	ps.selected = mailbox
	ps.uidvalidity = info.uidvalidity
	return info, nil
}

func (c *Client) ensureSelectedFresh(ctx context.Context, ps *pooledSession, mailbox string) (selectInfo, error) {
	ps.selected = ""
	ps.uidvalidity = 0
	return c.ensureSelected(ctx, ps, mailbox)
}

func (c *Client) doUIDSearch(ctx context.Context, sess *session, tag, messageID string) ([]uint32, error) {
	searchID, err := normalizeMessageID(messageID)
	if err != nil {
		return nil, err
	}
	quotedMessageID, err := safeQuoteIMAP(searchID)
	if err != nil {
		return nil, err
	}
	return c.doUIDSearchCriteria(ctx, sess, tag, "HEADER Message-ID "+quotedMessageID)
}

func normalizeMessageID(messageID string) (string, error) {
	if messageID == "" {
		return "", invalidMessageID("Message-ID is empty")
	}
	if strings.TrimSpace(messageID) != messageID {
		return "", invalidMessageID("Message-ID must not have surrounding whitespace")
	}
	hasOpening := strings.HasPrefix(messageID, "<")
	hasClosing := strings.HasSuffix(messageID, ">")
	if hasOpening != hasClosing {
		return "", invalidMessageID("Message-ID must have both angle brackets or neither")
	}

	inner := messageID
	if hasOpening {
		if len(messageID) <= 2 {
			return "", invalidMessageID("Message-ID is empty inside angle brackets")
		}
		inner = messageID[1 : len(messageID)-1]
	}
	quoted := false
	escaped := false
	for _, r := range inner {
		if unicode.IsControl(r) {
			return "", invalidMessageID("Message-ID contains a control character")
		}
		if escaped {
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '"' {
			quoted = !quoted
			continue
		}
		if r == '<' || r == '>' {
			return "", invalidMessageID("Message-ID contains an embedded angle bracket")
		}
		if unicode.IsSpace(r) && !quoted {
			return "", invalidMessageID("Message-ID contains unquoted whitespace")
		}
	}
	if escaped || quoted {
		return "", invalidMessageID("Message-ID has an unterminated escape or quote")
	}
	return "<" + inner + ">", nil
}

func invalidMessageID(message string) error {
	return &transport.TransportError{
		Code:    transport.CodeIMAPInvalidValue,
		Message: message,
	}
}

func (c *Client) doUIDSearchDeleted(ctx context.Context, sess *session, tag string) ([]uint32, error) {
	return c.doUIDSearchCriteria(ctx, sess, tag, "DELETED")
}

func (c *Client) doUIDSearchCriteria(ctx context.Context, sess *session, tag, criteria string) ([]uint32, error) {
	if err := c.setDeadline(ctx, sess); err != nil {
		return nil, wrapCommandIOError(ctx, err, "IMAP UID SEARCH deadline")
	}
	if err := c.writeLine(sess, tag+" UID SEARCH "+criteria); err != nil {
		return nil, wrapCommandIOError(ctx, err, "IMAP UID SEARCH write")
	}
	return c.readSearchResults(ctx, sess, tag, "UID SEARCH")
}

// readSearchResults accepts at most one untagged SEARCH response. A tagged OK
// without one is an empty result: RFC 3501 requires the response, but iCloud
// omits it when nothing matches. Repeated or malformed responses stay errors.
func (c *Client) readSearchResults(ctx context.Context, sess *session, tag, command string) ([]uint32, error) {
	var uids []uint32
	seenSearch := false
	seenUIDs := make(map[uint32]struct{})
	budget := responseBudget{}
	for range maxFlagResponseCount {
		line, wireBytes, err := c.readLineWithWireByteCount(sess)
		if err != nil {
			return nil, wrapCommandIOError(ctx, err, "IMAP "+command+" read")
		}
		if err := budget.consume(sess, wireBytes, false); err != nil {
			return nil, err
		}
		if strings.HasPrefix(line, tag+" ") {
			status, statusErr := parseTaggedCompletionStatus(line, tag)
			if statusErr != nil {
				return nil, malformedTaggedCommandResponse(sess, command, statusErr)
			}
			if status == "OK" {
				return uids, nil
			}
			return nil, rejectedTaggedCompletion(line, tag, command, status)
		}
		if len(line) >= len("* SEARCH") && strings.EqualFold(line[:len("* SEARCH")], "* SEARCH") {
			values, spaced := untaggedResponseText(line, "SEARCH")
			if !spaced && len(line) != len("* SEARCH") {
				return nil, malformedSearchResponse(sess, "IMAP "+command+" response has an invalid SEARCH prefix")
			}
			if seenSearch {
				return nil, malformedSearchResponse(sess, "IMAP "+command+" returned multiple SEARCH responses")
			}
			seenSearch = true
			for _, field := range strings.Fields(values) {
				uid, parseErr := strconv.ParseUint(field, 10, 32)
				if parseErr != nil || uid == 0 {
					return nil, malformedSearchResponse(
						sess, fmt.Sprintf("IMAP %s returned invalid message identity %q", command, field),
					)
				}
				if len(uids) >= maxUIDSearchResults {
					return nil, malformedSearchResponse(
						sess, fmt.Sprintf("IMAP %s result count exceeds %d", command, maxUIDSearchResults),
					)
				}
				parsedUID := uint32(uid)
				if _, duplicate := seenUIDs[parsedUID]; duplicate {
					return nil, malformedSearchResponse(
						sess, fmt.Sprintf("IMAP %s returned duplicate message identity %d", command, parsedUID),
					)
				}
				seenUIDs[parsedUID] = struct{}{}
				uids = append(uids, parsedUID)
			}
		}
	}
	return nil, completionResponseLimitExceeded(sess, "command response lines", maxFlagResponseCount)
}

func malformedSearchResponse(sess *session, message string) error {
	sess.dirty = true
	return &transport.TransportError{
		Code:    transport.CodeIMAPResponseMalformed,
		Message: message,
	}
}
