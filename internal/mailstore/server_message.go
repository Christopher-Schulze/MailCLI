package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	messageMail "github.com/emersion/go-message/mail"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

// Server refs name a message by account, mailbox path, UIDVALIDITY and UID and
// are read and changed over IMAP only; they never touch the local store's
// message rows except to look for the local counterpart of the same message.

const serverRefStalenessNote = "read state comes from the IMAP server"

func (c *Client) resolveReadTarget(ctx context.Context, ref string) (imapTarget, error) {
	if mailref.IsServerRef(ref) {
		return c.resolveServerTarget(ctx, ref)
	}
	return c.resolveImapTarget(ctx, ref)
}

func (c *Client) resolveServerTarget(ctx context.Context, value string) (imapTarget, error) {
	return c.resolveServerTargetWithOptions(ctx, value, imapTargetOptions{})
}

// resolveServerTargetWithOptions resolves a server ref. The ref itself names
// the UID, so a read needs no message lookup; completeServerMutationTarget
// adds the evidence a change needs.
func (c *Client) resolveServerTargetWithOptions(ctx context.Context, value string, options imapTargetOptions) (imapTarget, error) {
	server, err := mailref.DecodeServer(value)
	if err != nil {
		return imapTarget{}, &mail.ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("invalid server ref: %v", err)}
	}
	if server.Scope != nil {
		return imapTarget{}, operationError("stale_reference", "the server ref belongs to a Linux mail store")
	}
	if c.loadStore() == nil {
		return imapTarget{}, c.readUnavailableError()
	}
	imapOp := c.send.ImapClient()
	if imapOp == nil {
		return imapTarget{}, &transport.TransportError{Code: transport.CodeIMAPFetchFailed, Message: "IMAP operator is not configured"}
	}
	_, cfg, err := c.imapConfigForAccountID(ctx, server.AccountID)
	if err != nil {
		return imapTarget{}, err
	}
	boxes, err := c.getOrLoadMailboxes(ctx, imapOp, cfg)
	if err != nil {
		return imapTarget{}, err
	}
	target := imapTarget{
		cfg: cfg, uid: server.UID, uidvalidity: server.UIDValidity,
		duplicateMatches: 1, accountID: server.AccountID, summary: mail.MessageSummary{Ref: value},
	}
	if options.forMutation {
		return c.completeServerMutationTarget(ctx, server, target, boxes, options)
	}
	target.imapMailbox, err = transport.ResolveMailboxPath(boxes, server.MailboxPath)
	if err != nil {
		return imapTarget{}, err
	}
	return target, nil
}

// readServerMessage reads the complete message of a server ref.
func (c *Client) readServerMessage(ctx context.Context, ref string) (mail.Message, error) {
	return c.parseServerSource(ctx, ref, mail.MessageReadIntentFull)
}

// getServerMessageWithIntent serves the bounded read intents of a server ref;
// a server message has no local index row.
func (c *Client) getServerMessageWithIntent(ctx context.Context, ref string, intent mail.MessageReadIntent) (mail.Message, error) {
	switch intent {
	case mail.MessageReadIntentFull, mail.MessageReadIntentAttachments:
		return c.parseServerSource(ctx, ref, intent)
	case mail.MessageReadIntentHeaders:
		headers, summary, err := c.hydrateMessageHeaders(ctx, ref)
		if err != nil {
			return mail.Message{}, err
		}
		message := c.finishServerMessage(ctx, ref, messageFromHeaders(mail.Message{}, summary, headers), fetchedServerFlags{})
		return message, ctx.Err()
	default:
		return mail.Message{}, &mail.ValidationError{
			Code: "invalid_reference", Message: "a server ref has no local index row; use a local ref once Mail.app has synced the message",
		}
	}
}

func (c *Client) parseServerSource(ctx context.Context, ref string, intent mail.MessageReadIntent) (mail.Message, error) {
	source, size, summary, fetched, err := c.hydrateSource(ctx, ref, true)
	if err != nil {
		return mail.Message{}, err
	}
	if size <= 0 {
		return mail.Message{}, errors.Join(serverMessageNotFound(), source.Close())
	}
	message, parseErr := messageFromRawReaderWithIntent(ctx, mail.Message{}, summary, source, intent)
	if parseErr == nil && intent == mail.MessageReadIntentAttachments {
		// MIME metadata reads omit headers. Replay only the bounded header block
		// from the already fetched local source to complete the server summary.
		if _, seekErr := source.Seek(0, io.SeekStart); seekErr != nil {
			parseErr = seekErr
		} else {
			message.Headers, parseErr = readRawHeaders(mimeContextReader{ctx: ctx, reader: source})
		}
	}
	if err := errors.Join(parseErr, source.Close()); err != nil {
		return mail.Message{}, err
	}
	message = c.finishServerMessage(ctx, ref, message, fetched)
	if intent == mail.MessageReadIntentAttachments {
		message.Headers = ""
	}
	return message, ctx.Err()
}

func serverMessageNotFound() error {
	return &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "the server returned no message for this server ref"}
}

// finishServerMessage completes the summary a raw source cannot give: the
// decoded subject, sender and date from the headers, the server's read
// state, and the local ref when Mail.app already holds the message. Flags
// that the source FETCH already requested are used as they are; only an
// operator without that capability gets a separate flag read.
func (c *Client) finishServerMessage(ctx context.Context, ref string, message mail.Message, fetched fetchedServerFlags) mail.Message {
	row := mail.NewMessageFromHeader(ref, []byte(message.Headers), true)
	message.Summary.Ref = ref
	message.Summary.DateSent = row.DateSent
	completeServerHeaderSummary(&message.Summary, message.Headers)
	message.Summary.FlagsState = mail.MessageServerStateUnverified
	message.Summary.LocalRef = c.localRefForServerRef(ctx, ref, []byte(message.Headers))
	if fetched.requested {
		if fetched.observed {
			return observedServerFlags(message, fetched.flags)
		}
	} else if target, err := c.resolveServerTarget(ctx, ref); err == nil {
		if reader, supported := c.send.ImapClient().(transport.FlagStateReader); supported {
			state, flagErr := reader.FetchFlags(ctx, target.cfg, target.imapMailbox, target.uid, target.uidvalidity)
			if flagErr == nil && state.UIDValidity == target.uidvalidity {
				if state.Missing {
					message.Summary.FlagsState = mail.MessageServerStateMissing
				} else {
					return observedServerFlags(message, state.Flags)
				}
			}
		}
	}
	message.Summary.StalenessNote = "server read state unavailable; read is not verified"
	return message
}

func observedServerFlags(message mail.Message, flags []string) mail.Message {
	message.Summary.FlagsState = mail.MessageServerStateObserved
	message.Summary.Read = hasServerFlag(flags, `\Seen`)
	message.Summary.Flagged = hasServerFlag(flags, `\Flagged`)
	message.Summary.Deleted = hasServerFlag(flags, `\Deleted`)
	message.Summary.StalenessNote = serverRefStalenessNote
	return message
}

func completeServerHeaderSummary(summary *mail.MessageSummary, raw string) {
	headers, err := sourceHeadersFromReader(strings.NewReader(raw))
	if err != nil {
		return
	}
	// Preserve useful raw values when an optional MIME word/address decoder
	// cannot interpret them. The raw block already passed the header bound.
	fields, _ := mail.ParseHeaderFields(headers.Raw)
	for _, field := range fields {
		if strings.EqualFold(field.Name, "Subject") && summary.Subject == "" {
			summary.Subject = serverHeaderText(field.Value)
		}
		if strings.EqualFold(field.Name, "From") && summary.Sender == "" {
			summary.Sender = serverHeaderText(field.Value)
		}
	}
	if headers.Subject != "" {
		summary.Subject = serverHeaderText(headers.Subject)
	}
	addresses, err := messageMail.ParseAddressList(headers.From)
	if err != nil || len(addresses) == 0 {
		return
	}
	address := addresses[0]
	sender := address.Address
	if address.Name != "" {
		sender = address.Name + " <" + address.Address + ">"
	}
	summary.Sender = serverHeaderText(sender)
}

// serverHeaderText keeps complete bounded detail headers on one safe line.
func serverHeaderText(value string) string {
	return strings.Join(strings.FieldsFunc(value, func(character rune) bool {
		return unicode.IsSpace(character) || unicode.IsControl(character)
	}), " ")
}

// localRefForServerRef returns the store-bound ref of the same message when
// the local index already has it, otherwise an empty string.
func (c *Client) localRefForServerRef(ctx context.Context, value string, headers []byte) string {
	if c.loadStore() == nil {
		return ""
	}
	server, err := mailref.DecodeServer(value)
	if err != nil || server.Scope != nil {
		return ""
	}
	localCtx, cancel := localReadOrResolveContext(ctx)
	defer cancel()
	ref, err := c.loadStore().localRefForServerMessage(localCtx, server, headers)
	if err != nil {
		return ""
	}
	return ref
}

// rawServerSource reads the exact RFC source of a server ref.
func (c *Client) rawServerSource(ctx context.Context, ref string) (string, error) {
	source, size, _, err := c.hydrateMessageSource(ctx, ref)
	if err != nil {
		return "", err
	}
	if size <= 0 {
		return "", errors.Join(serverMessageNotFound(), source.Close())
	}
	return readHydratedRawSource(ctx, source, size)
}

func (c *Client) writeServerRawSource(ctx context.Context, ref string, writer io.Writer) error {
	source, size, _, err := c.hydrateMessageSource(ctx, ref)
	if err != nil {
		return err
	}
	if size <= 0 {
		return errors.Join(serverMessageNotFound(), source.Close())
	}
	return errors.Join(copyHydratedSource(ctx, writer, source, size), source.Close())
}

func (c *Client) saveServerAttachment(
	ctx context.Context, ref string, attachmentID string, outputPath string,
) (mail.AttachmentEvidence, error) {
	source, size, _, err := c.hydrateMessageSource(ctx, ref)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	if size <= 0 {
		return mail.AttachmentEvidence{}, errors.Join(serverMessageNotFound(), source.Close())
	}
	evidence, saveErr := extractMIMEAttachmentWithEvidence(ctx, source, attachmentID, outputPath)
	return evidence, errors.Join(saveErr, source.Close())
}

// openServerForwardSource opens a forwarding session on the fetched source of a
// server ref; the session owns the source.
func (c *Client) openServerForwardSource(
	ctx context.Context, ref string, includeOriginal, includeAttachments bool,
) (mail.ForwardSource, error) {
	source, size, summary, err := c.hydrateMessageSource(ctx, ref)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		return nil, errors.Join(serverMessageNotFound(), source.Close())
	}
	forward, err := c.buildHydratedForwardSource(
		ctx, ref, localForwardMessage{}, false, summary, source, includeOriginal, includeAttachments,
	)
	if err != nil {
		return nil, errors.Join(err, source.Close())
	}
	return forward, nil
}

// messageRecordByHeaderIdentity verifies the RFC Message-ID of a candidate
// local row before publishing a local ref for a label-backed server message.
func (s *Store) messageRecordByHeaderIdentity(ctx context.Context, mailboxRowID int64, accountID string, mailboxPath []string, headers []byte) (*messageRecord, error) {
	identity, ok := mail.ParseHeaderIdentity(headers)
	if !ok {
		return nil, nil
	}
	serverID, err := messageIDFromSource(bytes.NewReader(headers))
	if err != nil || serverID == "" {
		return nil, err
	}
	rows, err := s.database.QueryContext(ctx, `
		SELECT m.ROWID, COALESCE(subject.subject, ''), COALESCE(sender.address, '') FROM messages m
		LEFT JOIN subjects subject ON subject.ROWID = m.subject
		LEFT JOIN addresses sender ON sender.ROWID = m.sender
		WHERE m.deleted = 0 AND m.date_sent = ?
		  AND (m.mailbox = ? OR m.ROWID IN (`+labelMembersSQL("= ?")+`))
		ORDER BY m.ROWID DESC
	`, identity.SentUnix, mailboxRowID, mailboxRowID)
	if err != nil {
		return nil, fmt.Errorf("read local header identities: %w", err)
	}
	var candidates []int64
	for rows.Next() {
		var candidate int64
		var subject, address string
		if err := rows.Scan(&candidate, &subject, &address); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan local header identity: %w", err)
		}
		if mail.NormalizeIdentityAddress(address) == identity.Address && mail.NormalizeIdentitySubject(subject) == identity.Subject {
			candidates = append(candidates, candidate)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var rowID int64 = -1
	for _, candidate := range candidates {
		localID, err := s.localRFCMessageID(ctx, candidate, accountID, mailboxPath)
		if err != nil {
			return nil, err
		}
		if localID == serverID {
			if rowID >= 0 {
				return nil, nil
			}
			rowID = candidate
		}
	}
	if rowID < 0 {
		return nil, nil
	}
	record, err := scanMessageRecord(s.database.QueryRowContext(ctx, messageRecordSelectSQL+`
		WHERE m.ROWID = ? AND m.deleted = 0
	`, rowID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &record, nil
}

func (s *Store) localRFCMessageID(ctx context.Context, rowID int64, accountID string, mailboxPath []string) (string, error) {
	record, err := scanMessageRecord(s.database.QueryRowContext(ctx, messageRecordSelectSQL+`
		WHERE m.ROWID = ? AND m.deleted = 0
	`, rowID))
	if err != nil {
		return "", err
	}
	ref, err := encodeMessageReference(record, accountID, mailboxPath, s.storeUUID)
	if err != nil {
		return "", err
	}
	_, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		return "", err
	}
	messageID, readErr := messageIDFromSource(source.Reader())
	return messageID, errors.Join(readErr, source.Close())
}

// localRefForServerMessage finds the local row that holds the server message
// and returns its ref: same account, mailbox and server UID for a physical
// mailbox, metadata narrowing plus exact RFC Message-ID for label members.
func (s *Store) localRefForServerMessage(ctx context.Context, server mailref.Server, headers []byte) (string, error) {
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return "", err
	}
	mailbox, found := findMailboxRecord(records, server.AccountID, server.MailboxPath)
	if !found {
		return "", nil
	}
	hasPhysical, hasLabels, err := s.mailboxMembership(ctx, mailbox.RowID)
	if err != nil {
		return "", err
	}
	if !hasPhysical && !hasLabels {
		return "", nil
	}
	if hasPhysical {
		validity, validityErr := s.mailboxUIDValidity(ctx, mailbox.Location)
		if validityErr != nil || validity == 0 || validity != server.UIDValidity {
			return "", validityErr
		}
	}
	var record *messageRecord
	if hasLabels {
		record, err = s.messageRecordByHeaderIdentity(ctx, mailbox.RowID, server.AccountID, server.MailboxPath, headers)
	} else {
		record, err = s.messageRecordByServerUID(ctx, mailbox.RowID, server.UID, server.AccountID, server.MailboxPath, headers)
	}
	if err != nil || record == nil {
		return "", err
	}
	mailboxRef, err := mailref.EncodeMailbox(server.AccountID, server.MailboxPath)
	if err != nil {
		return "", err
	}
	summary, err := mapMessageSummary(*record, mailboxRef, server.AccountID, server.MailboxPath, s.storeUUID)
	if err != nil {
		return "", err
	}
	return summary.Ref, nil
}
