package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	stdmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const (
	legacyListCursorVersion = 2
	listCursorVersion       = 3
)

const (
	listCursorDateNull = 1 << iota
)

type messageRecord struct {
	RowID            int64
	StoreMessageID   int64
	StoreGlobalID    int64
	StoreMailboxID   int64
	RemoteID         int64
	RemoteMailboxID  int64
	PhysicalURL      string
	Subject          string
	SenderAddress    string
	SenderName       string
	SummaryText      string
	DateSent         int64
	DateSentNull     bool
	DateReceived     int64
	DateReceivedNull bool
	Read             bool
	Flagged          bool
	Deleted          bool
	Junk             bool
	Size             int64
	AttachmentCount  int
	ConversationID   int64
}

type listCursor struct {
	Version          int    `json:"version"`
	StoreUUID        string `json:"store_uuid"`
	MailboxRef       string `json:"mailbox_ref"`
	DateReceived     int64  `json:"date_received"`
	DateReceivedNull bool   `json:"date_received_null"`
	RowID            int64  `json:"row_id"`
}

func (s *Store) ListMessages(ctx context.Context, request mail.ListMessagesRequest) (mail.MessagePage, error) {
	if request.Limit < 1 || request.Limit > mail.MaximumPageLimit {
		return mail.MessagePage{}, operationError(
			"invalid_argument", fmt.Sprintf("limit must be between 1 and %d", mail.MaximumPageLimit),
		)
	}
	if request.MailboxRef == "" {
		return s.listUnifiedInbox(ctx, request)
	}
	if !strings.HasPrefix(request.MailboxRef, "mbx_") {
		selected, err := s.selectedListMailboxes(ctx, request)
		if err != nil {
			return mail.MessagePage{}, err
		}
		request.MailboxRef = selected[0].Ref
	}
	mailbox, err := mailref.DecodeMailbox(request.MailboxRef)
	if err != nil {
		return mail.MessagePage{}, &mail.ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("invalid mailbox ref: %v", err)}
	}
	if !s.activeAccountID(mailbox.AccountID) {
		return mail.MessagePage{}, operationError("stale_reference", "mailbox account is not active")
	}
	if request.AccountRef != "" {
		accountID, err := s.requestedAccountID(request.AccountRef)
		if err != nil {
			return mail.MessagePage{}, err
		}
		if !strings.EqualFold(accountID, mailbox.AccountID) {
			return mail.MessagePage{}, &Error{Code: "invalid_argument", Message: "mailbox ref does not belong to --account", Flag: "--account"}
		}
	}
	cursor, err := decodeListCursor(request.Cursor, request.MailboxRef, s.storeUUID)
	if err != nil {
		return mail.MessagePage{}, err
	}
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return mail.MessagePage{}, err
	}
	mailboxRecord, found := findMailboxRecord(records, mailbox.AccountID, mailbox.Path)
	if !found {
		return s.emptyOrMissingMailbox(ctx, request.MailboxRef, mailbox.AccountID, mailbox.Path)
	}
	items, err := s.queryMailboxMessages(ctx, mailboxRecord.RowID, cursor, request.Limit+1)
	if err != nil {
		return mail.MessagePage{}, err
	}
	return mapMessagePage(items, request.MailboxRef, mailbox, request.Limit, s.storeUUID)
}

func (s *Store) emptyOrMissingMailbox(
	ctx context.Context,
	mailboxRef string,
	accountID string,
	path []string,
) (mail.MessagePage, error) {
	mailboxes, err := s.ListMailboxes(ctx, mail.ListMailboxesRequest{})
	if err != nil {
		return mail.MessagePage{}, err
	}
	for _, candidate := range mailboxes {
		if candidate.Ref == mailboxRef && !candidate.LocalMessagesAvailable {
			return mail.MessagePage{Messages: []mail.MessageSummary{}}, nil
		}
	}
	return mail.MessagePage{}, operationError(
		"not_found", fmt.Sprintf("mailbox %s/%s is not present in the local Mail store", accountID, strings.Join(path, "/")),
	)
}

func (s *Store) queryMailboxMessages(
	ctx context.Context,
	mailboxRowID int64,
	cursor *listCursor,
	limit int,
) ([]messageRecord, error) {
	transaction, err := s.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin Envelope Index mailbox snapshot: %w", err)
	}
	defer func() {
		_ = transaction.Rollback()
	}()

	var hasLabels bool
	if err := transaction.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM labels WHERE mailbox_id = ?)", mailboxRowID,
	).Scan(&hasLabels); err != nil {
		return nil, fmt.Errorf("check Envelope Index mailbox labels: %w", err)
	}

	arguments := make([]any, 0, 6)
	arguments = append(arguments, mailboxRowID)
	if hasLabels {
		arguments = append(arguments, mailboxRowID)
	}
	cursorClause := ""
	if cursor != nil {
		if cursor.DateReceivedNull {
			cursorClause = `
				AND m.date_received IS NULL AND m.ROWID < ?
			`
			arguments = append(arguments, cursor.RowID)
		} else {
			cursorClause = `
				AND ((m.date_received < ? OR (m.date_received = ? AND m.ROWID < ?)) OR m.date_received IS NULL)
			`
			arguments = append(arguments, cursor.DateReceived, cursor.DateReceived, cursor.RowID)
		}
	}
	query := physicalMailboxMessagesSQL(cursorClause)
	if hasLabels {
		query = mailboxMessagesSQL(cursorClause)
	}
	arguments = append(arguments, limit)
	items, err := func() (items []messageRecord, resultErr error) {
		rows, err := transaction.QueryContext(ctx, query, arguments...)
		if err != nil {
			return nil, fmt.Errorf("list Envelope Index messages: %w", err)
		}
		defer joinCloseError(&resultErr, rows, "message rows")
		items = make([]messageRecord, 0, limit)
		for rows.Next() {
			item, err := scanListMessageRecord(rows)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate Envelope Index messages: %w", err)
		}
		return items, nil
	}()
	if err != nil {
		return nil, err
	}
	if err := transaction.Commit(); err != nil {
		return nil, fmt.Errorf("finish Envelope Index mailbox snapshot: %w", err)
	}
	return items, nil
}

func mailboxMessagesSQL(cursorClause string) string {
	return `
		WITH membership(id) AS (
			SELECT ROWID FROM messages WHERE mailbox = ?
			UNION
			` + labelMembersSQL("= ?") + `
		)
	` + mailboxMessagePageSQL("membership membership JOIN messages m ON m.ROWID = membership.id", "", cursorClause)
}

func physicalMailboxMessagesSQL(cursorClause string) string {
	return mailboxMessagePageSQL("messages m", " AND m.mailbox = ?", cursorClause)
}

func mailboxMessagePageSQL(fromClause, filterClause, cursorClause string) string {
	return `
		SELECT
			m.ROWID, COALESCE(m.message_id, 0), COALESCE(m.global_message_id, 0),
			COALESCE(m.remote_id, 0), COALESCE(m.remote_mailbox, 0),
			m.mailbox, mb.url,
			COALESCE(subject.subject, ''), COALESCE(sender.address, ''), COALESCE(sender.comment, ''),
			COALESCE(m.date_sent, 0), m.date_sent IS NULL,
			COALESCE(m.date_received, 0), m.date_received IS NULL, m.read, m.flagged, m.deleted,
			EXISTS(
				SELECT 1 FROM server_messages sm
				WHERE sm.message = m.ROWID AND sm.junk_level > 0
			),
			m.size,
			(SELECT count(*) FROM attachments attachment WHERE attachment.message = m.ROWID),
			COALESCE(m.conversation_id, 0)
		FROM ` + fromClause + `
		JOIN mailboxes mb ON mb.ROWID = m.mailbox
		LEFT JOIN subjects subject ON subject.ROWID = m.subject
		LEFT JOIN addresses sender ON sender.ROWID = m.sender
		WHERE m.deleted = 0
		` + filterClause + `
	` + cursorClause + `
		ORDER BY m.date_received DESC, m.ROWID DESC
		LIMIT ?
	`
}

type rowScanner interface {
	Scan(destinations ...any) error
}

func scanMessageRecord(row rowScanner) (messageRecord, error) {
	var item messageRecord
	if err := row.Scan(
		&item.RowID, &item.StoreMessageID, &item.StoreGlobalID, &item.RemoteID, &item.RemoteMailboxID,
		&item.StoreMailboxID,
		&item.PhysicalURL,
		&item.Subject, &item.SenderAddress, &item.SenderName, &item.SummaryText,
		&item.DateSent, &item.DateSentNull, &item.DateReceived, &item.DateReceivedNull,
		&item.Read, &item.Flagged, &item.Deleted,
		&item.Junk, &item.Size, &item.AttachmentCount, &item.ConversationID,
	); err != nil {
		return messageRecord{}, fmt.Errorf("scan Envelope Index message: %w", err)
	}
	return item, nil
}

func scanListMessageRecord(row rowScanner) (messageRecord, error) {
	var item messageRecord
	if err := row.Scan(
		&item.RowID, &item.StoreMessageID, &item.StoreGlobalID, &item.RemoteID, &item.RemoteMailboxID,
		&item.StoreMailboxID,
		&item.PhysicalURL,
		&item.Subject, &item.SenderAddress, &item.SenderName,
		&item.DateSent, &item.DateSentNull, &item.DateReceived, &item.DateReceivedNull,
		&item.Read, &item.Flagged, &item.Deleted,
		&item.Junk, &item.Size, &item.AttachmentCount, &item.ConversationID,
	); err != nil {
		return messageRecord{}, fmt.Errorf("scan Envelope Index list message: %w", err)
	}
	return item, nil
}

func mapMessagePage(
	items []messageRecord,
	mailboxRef string,
	mailbox mailref.Mailbox,
	limit int,
	storeUUID string,
) (mail.MessagePage, error) {
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	messages := make([]mail.MessageSummary, 0, len(items))
	for _, item := range items {
		summary, err := mapMessageSummary(item, mailboxRef, mailbox.AccountID, mailbox.Path, storeUUID)
		if err != nil {
			return mail.MessagePage{}, err
		}
		messages = append(messages, summary)
	}
	page := mail.MessagePage{Messages: messages}
	if hasMore && len(items) > 0 {
		last := items[len(items)-1]
		cursor, err := encodeListCursor(listCursor{
			StoreUUID: storeUUID, MailboxRef: mailboxRef,
			DateReceived: last.DateReceived, DateReceivedNull: last.DateReceivedNull,
			RowID: last.RowID,
		})
		if err != nil {
			return mail.MessagePage{}, err
		}
		page.NextCursor = cursor
	}
	return page, nil
}

func mapMessageSummary(
	item messageRecord,
	mailboxRef string,
	accountID string,
	mailboxPath []string,
	storeUUID string,
) (mail.MessageSummary, error) {
	messageRef, err := encodeMessageReference(item, accountID, mailboxPath, storeUUID)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	return mail.MessageSummary{
		Ref: messageRef, MailboxRef: mailboxRef, Subject: item.Subject,
		Sender:       formatSender(item.SenderName, item.SenderAddress),
		DateReceived: formatUnixTime(item.DateReceived, item.DateReceivedNull),
		DateSent:     formatUnixTime(item.DateSent, item.DateSentNull),
		Read:         item.Read, Flagged: item.Flagged, Junk: item.Junk, Deleted: item.Deleted,
		Size: item.Size, AttachmentCount: item.AttachmentCount, ConversationID: item.ConversationID,
	}, nil
}

func encodeMessageReference(
	item messageRecord,
	accountID string,
	mailboxPath []string,
	storeUUID string,
) (string, error) {
	ref, err := messageReference(item, accountID, mailboxPath, storeUUID)
	if err != nil {
		return "", err
	}
	return mailref.EncodeMessage(ref)
}

// messageReference builds the store-bound reference of a loaded message row.
func messageReference(
	item messageRecord,
	accountID string,
	mailboxPath []string,
	storeUUID string,
) (mailref.Message, error) {
	if item.RemoteID < 0 || item.RemoteID > int64(^uint32(0)) || item.RemoteMailboxID < 0 {
		return mailref.Message{}, operationError("unsupported_mail_store_schema", "message has an invalid IMAP server identity")
	}
	ref := mailref.Message{
		AccountID: accountID, MailboxPath: mailboxPath, LibraryID: strconv.FormatInt(item.RowID, 10),
		ExpectedSubject: item.Subject, ExpectedStoreUUID: storeUUID,
		ExpectedStoreMailboxID: item.StoreMailboxID,
		ExpectedStoreMessageID: item.StoreMessageID,
		ExpectedStoreGlobalID:  item.StoreGlobalID,
	}
	if item.RemoteID > 0 {
		ref.ExpectedIMAPUID = uint32(item.RemoteID)
		ref.ExpectedIMAPMailboxID = item.RemoteMailboxID
	}
	return ref, nil
}

// formatSender builds an exact, parseable address. net/mail encodes every
// non-ASCII name as RFC 2047 words; a name without control characters stays
// readable UTF-8 in a quoted string (RFC 6532) instead.
func formatSender(name string, address string) string {
	if name == "" {
		return address
	}
	if !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return (&stdmail.Address{Name: name, Address: address}).String()
	}
	var quoted strings.Builder
	quoted.Grow(len(name) + strings.Count(name, `"`) + strings.Count(name, `\`) + len(address) + 6)
	quoted.WriteByte('"')
	for _, character := range name {
		if character == '"' || character == '\\' {
			quoted.WriteByte('\\')
		}
		quoted.WriteRune(character)
	}
	quoted.WriteString(`" `)
	quoted.WriteString((&stdmail.Address{Address: address}).String())
	return quoted.String()
}

func formatUnixTime(value int64, isNull bool) string {
	if isNull {
		return ""
	}
	return time.Unix(value, 0).UTC().Format(time.RFC3339)
}

func encodeListCursor(cursor listCursor) (string, error) {
	cursor.Version = listCursorVersion
	var flags uint8
	if cursor.DateReceivedNull {
		flags = listCursorDateNull
	}
	token, err := mailref.EncodeCompactTokenPayload("lcur_", &mailref.CompactPayload{
		StoreUUID: cursor.StoreUUID, MailboxRef: cursor.MailboxRef,
		DateReceived: cursor.DateReceived, Flags: flags, RowID: cursor.RowID,
	}, listCursorVersion)
	if err != nil {
		return "", fmt.Errorf("encode list cursor: %w", err)
	}
	return token, nil
}

func decodeListCursor(value string, mailboxRef string, storeUUID string) (*listCursor, error) {
	if value == "" {
		return nil, nil
	}
	payload, err := mailref.DecodeTokenPayload("lcur_", value)
	if err != nil {
		return nil, &mail.ValidationError{Code: "invalid_cursor", Message: err.Error()}
	}
	cursor, err := decodeListCursorPayload(payload)
	if err != nil {
		return nil, &mail.ValidationError{Code: "invalid_cursor", Message: err.Error()}
	}
	if (cursor.Version != listCursorVersion && cursor.Version != legacyListCursorVersion) || cursor.StoreUUID != storeUUID ||
		cursor.MailboxRef != mailboxRef || cursor.RowID < 1 {
		return nil, &mail.ValidationError{Code: "invalid_cursor", Message: "list cursor does not match this mailbox"}
	}
	return cursor, nil
}

func decodeListCursorPayload(payload []byte) (*listCursor, error) {
	if isLegacyCursorJSON(payload) {
		var cursor listCursor
		if err := json.Unmarshal(payload, &cursor); err != nil {
			return nil, fmt.Errorf("parse list cursor: %w", err)
		}
		if cursor.Version != legacyListCursorVersion {
			return nil, fmt.Errorf("unsupported list cursor version %d (expected %d)", cursor.Version, listCursorVersion)
		}
		return &cursor, nil
	}
	compact, err := mailref.DecodeCompactPayload(payload, listCursorVersion)
	if err != nil {
		return nil, err
	}
	if compact.Flags > listCursorDateNull {
		return nil, fmt.Errorf("unknown list cursor flags 0x%x", compact.Flags)
	}
	return &listCursor{
		Version: listCursorVersion, StoreUUID: compact.StoreUUID, MailboxRef: compact.MailboxRef,
		DateReceived: compact.DateReceived, DateReceivedNull: compact.Flags&listCursorDateNull != 0,
		RowID: compact.RowID,
	}, nil
}

func isLegacyCursorJSON(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	return len(trimmed) > 0 && trimmed[0] == '{'
}
