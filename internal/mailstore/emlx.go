package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const (
	emlxPrefixBytes       = 11
	maximumRFCSourceBytes = int64(128 * 1024 * 1024)
	maximumPlistBytes     = int64(16 * 1024 * 1024)
	// maximumEMLXPlistDepth bounds element nesting below the trailer's root
	// dict (the dict itself is depth 1). Mail's trailers nest at most a few
	// levels: a flat dict of flags, dates and short arrays.
	maximumEMLXPlistDepth = 16
)

type resolvedMessage struct {
	Reference        mailref.Message
	Record           messageRecord
	PhysicalLocation mailboxLocation
}

type emlxSource struct {
	file    *os.File
	length  int64
	partial bool
	path    string
}

func (s *emlxSource) Close() error {
	return s.file.Close()
}

func (s *emlxSource) Reader() io.Reader {
	return io.NewSectionReader(s.file, emlxPrefixBytes, s.length)
}

func (s *Store) openMessageSource(ctx context.Context, ref string) (resolvedMessage, *emlxSource, error) {
	return s.openMessageSourceWith(ctx, ref, messageRecordSelectSQL)
}

// openMessageSourceWith resolves ref through selectSQL (see
// resolveMessageWith) and opens its revalidated local source.
func (s *Store) openMessageSourceWith(ctx context.Context, ref, selectSQL string) (resolvedMessage, *emlxSource, error) {
	for range 2 {
		resolved, err := s.resolveMessageWith(ctx, ref, selectSQL)
		if err != nil {
			return resolvedMessage{}, nil, err
		}
		source, err := s.openResolvedSource(ctx, resolved)
		if err != nil {
			return resolvedMessage{}, nil, err
		}
		stable, err := s.keepStableSource(ctx, resolved, source)
		if err != nil {
			return resolvedMessage{}, nil, err
		}
		if stable {
			return resolved, source, nil
		}
	}
	return resolvedMessage{}, nil, operationError(
		"store_changed", "message moved or changed while its local source was opened",
	)
}

// keepStableSource proves after the open that the row behind resolved still
// has the identity it was opened with. It keeps source when the row is
// unchanged and closes it otherwise or on error.
func (s *Store) keepStableSource(ctx context.Context, resolved resolvedMessage, source *emlxSource) (bool, error) {
	stable, err := s.messageStillMatches(ctx, resolved)
	if err != nil {
		joinCloseError(&err, source, "message source")
		return false, err
	}
	if !stable {
		if err := source.Close(); err != nil {
			return false, fmt.Errorf("close changed message source: %w", err)
		}
		return false, nil
	}
	if s.readMetrics != nil {
		s.readMetrics.sourceOpens.Add(1)
	}
	return true, nil
}

// messageRecordSelectSQL selects every column scanMessageRecord reads for one
// message row; callers append the WHERE clause.
const messageRecordSelectSQL = `
		SELECT
			m.ROWID, COALESCE(m.message_id, 0), COALESCE(m.global_message_id, 0),
			COALESCE(m.remote_id, 0), COALESCE(m.remote_mailbox, 0),
			m.mailbox, mb.url,
			COALESCE(subject.subject, ''), COALESCE(sender.address, ''), COALESCE(sender.comment, ''),
			COALESCE(summary.summary, ''), COALESCE(m.date_sent, 0), m.date_sent IS NULL,
			COALESCE(m.date_received, 0), m.date_received IS NULL, m.read, m.flagged, m.deleted,
			EXISTS(
				SELECT 1 FROM server_messages sm
				WHERE sm.message = m.ROWID AND sm.junk_level > 0
			),
			m.size,
			(SELECT count(*) FROM attachments attachment WHERE attachment.message = m.ROWID),
			COALESCE(m.conversation_id, 0)
		FROM messages m
		JOIN mailboxes mb ON mb.ROWID = m.mailbox
		LEFT JOIN subjects subject ON subject.ROWID = m.subject
		LEFT JOIN addresses sender ON sender.ROWID = m.sender
		LEFT JOIN summaries summary ON summary.ROWID = m.summary`

// messageIdentitySelectSQL has the column order of messageRecordSelectSQL but
// reads only the fields resolveMessage checks; the others are zero. It serves
// callers that discard the record, such as opening a search candidate.
const messageIdentitySelectSQL = `
		SELECT
			m.ROWID, COALESCE(m.message_id, 0), COALESCE(m.global_message_id, 0),
			COALESCE(m.remote_id, 0), COALESCE(m.remote_mailbox, 0),
			m.mailbox, mb.url,
			COALESCE(subject.subject, ''), '', '',
			'', 0, 0,
			0, 0, 0, 0, m.deleted,
			0,
			0,
			0,
			0
		FROM messages m
		JOIN mailboxes mb ON mb.ROWID = m.mailbox
		LEFT JOIN subjects subject ON subject.ROWID = m.subject`

// messageRecordByServerUID returns the live local row that holds the given
// server UID in the local mailbox row, or nil when there is none. The Apple
// schema does not make (mailbox, remote_id) unique: when several rows carry
// the UID, only the one whose local source has the server's RFC Message-ID
// qualifies, and nil is returned unless exactly one does.
func (s *Store) messageRecordByServerUID(ctx context.Context, mailboxRowID int64, uid uint32, accountID string, mailboxPath []string, headers []byte) (*messageRecord, error) {
	rows, err := s.database.QueryContext(ctx, `
		SELECT m.ROWID FROM messages m
		WHERE m.mailbox = ? AND m.remote_id = ? AND m.deleted = 0
		ORDER BY m.ROWID
	`, mailboxRowID, int64(uid))
	if err != nil {
		return nil, fmt.Errorf("read local rows for a server UID: %w", err)
	}
	var candidates []int64
	for rows.Next() {
		var candidate int64
		if err := rows.Scan(&candidate); err != nil {
			return nil, errors.Join(fmt.Errorf("scan local row for a server UID: %w", err), rows.Close())
		}
		candidates = append(candidates, candidate)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	rowID := int64(-1)
	switch {
	case len(candidates) == 1:
		rowID = candidates[0]
	case len(candidates) > 1:
		serverID, err := messageIDFromSource(bytes.NewReader(headers))
		if err != nil || serverID == "" {
			return nil, err
		}
		for _, candidate := range candidates {
			local, err := s.localMessageIdentity(ctx, candidate, accountID, mailboxPath)
			if err != nil {
				return nil, err
			}
			if local.messageID != serverID {
				continue
			}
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

func (s *Store) resolveMessage(ctx context.Context, value string) (resolvedMessage, error) {
	return s.resolveMessageWith(ctx, value, messageRecordSelectSQL)
}

// resolveMessageWith resolves value through selectSQL, either
// messageRecordSelectSQL or messageIdentitySelectSQL.
func (s *Store) resolveMessageWith(ctx context.Context, value, selectSQL string) (resolvedMessage, error) {
	ref, err := mailref.DecodeMessage(value)
	if err != nil {
		return resolvedMessage{}, &mail.ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("invalid message ref: %v", err)}
	}
	if !ref.IsStoreBound() {
		return resolvedMessage{}, operationError(
			"store_bound_reference_required",
			"message ref is not bound to this Mail store; list or search the message again",
		)
	}
	if ref.ExpectedStoreUUID != s.storeUUID {
		return resolvedMessage{}, operationError("stale_reference", "message Mail store identity changed")
	}
	row := s.database.QueryRowContext(ctx, selectSQL+`
		WHERE m.ROWID = ? AND m.deleted = 0
	`, ref.LibraryID)
	record, err := scanMessageRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return resolvedMessage{}, operationError("not_found", "message is not present in the local Mail store")
		}
		return resolvedMessage{}, err
	}
	location, err := parseMailboxURL(record.PhysicalURL)
	if err != nil {
		return resolvedMessage{}, operationError(
			"unsupported_mail_store_schema", fmt.Sprintf("message has an unsafe physical mailbox URL: %v", err),
		)
	}
	if _, active := s.activeAccountKeys[location.rootKey()]; !active ||
		!strings.EqualFold(location.AccountID, ref.AccountID) {
		return resolvedMessage{}, operationError("stale_reference", "message account identity changed")
	}
	if !ref.SubjectMatches(record.Subject) {
		return resolvedMessage{}, operationError("stale_reference", "message subject identity changed")
	}
	if record.StoreMailboxID != ref.ExpectedStoreMailboxID ||
		record.StoreMessageID != ref.ExpectedStoreMessageID ||
		record.StoreGlobalID != ref.ExpectedStoreGlobalID {
		return resolvedMessage{}, operationError("stale_reference", "message store identity changed")
	}
	if ref.ExpectedIMAPUID != 0 && (record.RemoteID != int64(ref.ExpectedIMAPUID) ||
		(ref.ExpectedIMAPMailboxID != 0 && record.RemoteMailboxID != ref.ExpectedIMAPMailboxID)) {
		return resolvedMessage{}, operationError("stale_reference", "message server identity changed")
	}
	if err := s.validateReferenceMembership(ctx, ref); err != nil {
		return resolvedMessage{}, err
	}
	return resolvedMessage{Reference: ref, Record: record, PhysicalLocation: location}, nil
}

func (s *Store) validateReferenceMembership(ctx context.Context, ref mailref.Message) error {
	present, err := s.referenceMembershipMatches(ctx, ref)
	if err != nil {
		return err
	}
	if !present {
		return operationError("stale_reference", "message is no longer present in the referenced mailbox")
	}
	return nil
}

func (s *Store) referenceMembershipMatches(ctx context.Context, ref mailref.Message) (bool, error) {
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return false, err
	}
	mailbox, found := findMailboxRecord(records, ref.AccountID, ref.MailboxPath)
	if !found {
		return false, nil
	}
	return s.messageHasMembership(ctx, ref.LibraryID, mailbox.RowID)
}

func (s *Store) messageStillMatches(ctx context.Context, resolved resolvedMessage) (bool, error) {
	var messageID int64
	var globalID int64
	var remoteID int64
	var remoteMailboxID int64
	var mailboxID int64
	var mailboxURL string
	var subject string
	err := s.database.QueryRowContext(ctx, `
		SELECT COALESCE(m.message_id, 0), COALESCE(m.global_message_id, 0),
			COALESCE(m.remote_id, 0), COALESCE(m.remote_mailbox, 0),
			m.mailbox, mb.url, COALESCE(subject.subject, '')
		FROM messages m
		JOIN mailboxes mb ON mb.ROWID = m.mailbox
		LEFT JOIN subjects subject ON subject.ROWID = m.subject
		WHERE m.ROWID = ? AND m.deleted = 0
	`, resolved.Record.RowID).Scan(&messageID, &globalID, &remoteID, &remoteMailboxID, &mailboxID, &mailboxURL, &subject)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("revalidate Envelope Index message: %w", err)
	}
	physicalMatch := messageID == resolved.Record.StoreMessageID &&
		globalID == resolved.Record.StoreGlobalID &&
		remoteID == resolved.Record.RemoteID && remoteMailboxID == resolved.Record.RemoteMailboxID &&
		mailboxID == resolved.Record.StoreMailboxID &&
		mailboxURL == resolved.Record.PhysicalURL && subject == resolved.Record.Subject
	if !physicalMatch {
		return false, nil
	}
	return s.referenceMembershipMatches(ctx, resolved.Reference)
}

func (s *Store) openResolvedSource(ctx context.Context, resolved resolvedMessage) (*emlxSource, error) {
	base, err := s.messageBasePath(resolved.PhysicalLocation, resolved.Record.RowID)
	if err != nil {
		return nil, err
	}
	fullPath := base + ".emlx"
	partialPath := base + ".partial.emlx"
	fullFile, fullInfo, fullErr := openRegularPath(s.versionDirectory, s.versionRoot, fullPath)
	partialFile, partialInfo, partialErr := openRegularPath(s.versionDirectory, s.versionRoot, partialPath)
	if fullErr != nil && !os.IsNotExist(fullErr) {
		if partialFile != nil {
			joinCloseError(&fullErr, partialFile, "partial EMLX source")
		}
		return nil, fullErr
	}
	if partialErr != nil && !os.IsNotExist(partialErr) {
		if fullFile != nil {
			joinCloseError(&partialErr, fullFile, "full EMLX source")
		}
		return nil, partialErr
	}
	if fullErr == nil && partialErr == nil {
		resultErr := error(operationError("ambiguous_message_source", "both full and partial EMLX sources exist"))
		joinCloseError(&resultErr, fullFile, "full EMLX source")
		joinCloseError(&resultErr, partialFile, "partial EMLX source")
		return nil, resultErr
	}
	path := fullPath
	file := fullFile
	info := fullInfo
	partial := false
	if fullErr != nil {
		if partialErr != nil {
			return nil, operationError("message_source_missing", "message source is not downloaded locally")
		}
		path = partialPath
		file = partialFile
		info = partialInfo
		partial = true
	}
	length, err := validateEMLXFrame(ctx, file, info.Size())
	if err != nil {
		resultErr := err
		joinCloseError(&resultErr, file, "EMLX source")
		return nil, resultErr
	}
	return &emlxSource{file: file, length: length, partial: partial, path: path}, nil
}

func (s *Store) messageBasePath(location mailboxLocation, rowID int64) (string, error) {
	if rowID < 1 || !validUUID(s.storeUUID) {
		return "", operationError("unsafe_message_source", "message source identity is invalid")
	}
	parts := []string{s.versionRoot, location.AccountID}
	for _, segment := range location.RawPath {
		if err := validatePathSegment(segment); err != nil {
			return "", operationError("unsafe_message_source", err.Error())
		}
		parts = append(parts, segment+".mbox")
	}
	parts = append(parts, s.storeUUID, "Data")
	parts = append(parts, messageBucket(rowID)...)
	parts = append(parts, "Messages", strconv.FormatInt(rowID, 10))
	path := filepath.Join(parts...)
	relative, err := filepath.Rel(s.versionRoot, path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", operationError("unsafe_message_source", "message source escapes the Mail store")
	}
	return path, nil
}

func messageBucket(rowID int64) []string {
	group := strconv.FormatInt(rowID/1000, 10)
	if group == "0" {
		return nil
	}
	parts := make([]string, 0, len(group))
	for index := len(group) - 1; index >= 0; index-- {
		parts = append(parts, group[index:index+1])
	}
	return parts
}

func validateEMLXFrame(ctx context.Context, file *os.File, fileSize int64) (int64, error) {
	if fileSize < emlxPrefixBytes {
		return 0, operationError("invalid_emlx", "EMLX source is shorter than its framing prefix")
	}
	var prefix [emlxPrefixBytes]byte
	if _, err := file.ReadAt(prefix[:], 0); err != nil {
		return 0, fmt.Errorf("read EMLX framing prefix: %w", err)
	}
	if prefix[emlxPrefixBytes-1] != '\n' {
		return 0, operationError("invalid_emlx", "EMLX source length prefix has no newline")
	}
	lengthText := strings.TrimSpace(string(prefix[:emlxPrefixBytes-1]))
	if lengthText == "" || strings.IndexFunc(lengthText, func(character rune) bool {
		return character < '0' || character > '9'
	}) >= 0 {
		return 0, operationError("invalid_emlx", "EMLX source length prefix is not decimal")
	}
	length, err := strconv.ParseInt(lengthText, 10, 64)
	if err != nil || length < 1 || length > maximumRFCSourceBytes {
		return 0, operationError("invalid_emlx", "EMLX declared source length is invalid")
	}
	trailerOffset := int64(emlxPrefixBytes) + length
	if trailerOffset > fileSize {
		return 0, operationError("invalid_emlx", "EMLX source is shorter than its declared length")
	}
	trailerSize := fileSize - trailerOffset
	if trailerSize < 1 || trailerSize > maximumPlistBytes {
		return 0, operationError("invalid_emlx", "EMLX plist trailer size is invalid")
	}
	// The trailer may be up to 16 MiB; read it through the caller's context
	// so a deadline stops the validation between reads.
	trailer := mimeContextReader{ctx: ctx, reader: io.NewSectionReader(file, trailerOffset, trailerSize)}
	if err := validateXMLPlist(trailer); err != nil {
		if contextErr := ctx.Err(); contextErr != nil {
			return 0, contextErr
		}
		return 0, err
	}
	return length, nil
}

func validateXMLPlist(reader io.Reader) error {
	limited := &io.LimitedReader{R: reader, N: maximumPlistBytes + 1}
	decoder := xml.NewDecoder(limited)
	decoder.Strict = true
	root, err := nextEMLXStart(decoder)
	if err != nil {
		return invalidEMLXPlistError("parse EMLX plist trailer", err)
	}
	if root.Name.Local != "plist" {
		return operationError("invalid_emlx", "EMLX trailer root is not plist")
	}
	if version, ok := emlxPlistVersion(root); ok && version != "1.0" {
		return operationError("invalid_emlx", fmt.Sprintf("unsupported EMLX plist version %q", version))
	}
	child, err := nextEMLXContentToken(decoder)
	if err != nil {
		return invalidEMLXPlistError("parse EMLX plist trailer", err)
	}
	childStart, ok := child.(xml.StartElement)
	if !ok || childStart.Name.Local != "dict" {
		return operationError("invalid_emlx", "EMLX plist root must contain one dict object")
	}
	if err := consumeEMLXDict(decoder); err != nil {
		return invalidEMLXPlistError("parse EMLX plist trailer", err)
	}
	if err := consumeEMLXPlistEnd(decoder); err != nil {
		return invalidEMLXPlistError("parse EMLX plist trailer", err)
	}
	if err := requireEMLXEOF(decoder); err != nil {
		return invalidEMLXPlistError("parse EMLX plist trailer", err)
	}
	if limited.N == 0 {
		return operationError(
			"invalid_emlx",
			fmt.Sprintf("EMLX plist trailer exceeds %d bytes", maximumPlistBytes),
		)
	}
	return nil
}

func invalidEMLXPlistError(context string, cause error) error {
	return operationErrorWithCause("invalid_emlx", context+": "+cause.Error(), cause)
}

func emlxPlistVersion(start xml.StartElement) (string, bool) {
	for _, attribute := range start.Attr {
		if attribute.Name.Space == "" && attribute.Name.Local == "version" {
			return attribute.Value, true
		}
	}
	return "", false
}

func nextEMLXStart(decoder *xml.Decoder) (xml.StartElement, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return xml.StartElement{}, err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) != "" {
				return xml.StartElement{}, fmt.Errorf("unexpected non-whitespace text")
			}
		case xml.StartElement:
			return value, nil
		case xml.EndElement:
			return xml.StartElement{}, fmt.Errorf("unexpected closing element </%s>", value.Name.Local)
		case xml.Comment, xml.Directive, xml.ProcInst:
			continue
		default:
			return xml.StartElement{}, fmt.Errorf("unexpected XML token")
		}
	}
}

func nextEMLXContentToken(decoder *xml.Decoder) (xml.Token, error) {
	for {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) == "" {
				continue
			}
			return nil, fmt.Errorf("unexpected plist text")
		case xml.Comment, xml.ProcInst:
			continue
		default:
			return token, nil
		}
	}
}

func consumeEMLXDict(decoder *xml.Decoder) error {
	depth := 1
	for depth > 0 {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.StartElement:
			if value.Name.Local == "plist" {
				return fmt.Errorf("nested plist element")
			}
			depth++
			if depth > maximumEMLXPlistDepth {
				return fmt.Errorf("plist objects nest deeper than %d levels", maximumEMLXPlistDepth)
			}
		case xml.EndElement:
			depth--
			if depth == 0 && value.Name.Local != "dict" {
				return fmt.Errorf("dict object closed by </%s>", value.Name.Local)
			}
		case xml.Directive:
			return fmt.Errorf("unexpected XML directive inside plist object")
		}
	}
	return nil
}

func consumeEMLXPlistEnd(decoder *xml.Decoder) error {
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) == "" {
				continue
			}
			return fmt.Errorf("unexpected text after plist object")
		case xml.Comment, xml.ProcInst:
			continue
		case xml.StartElement:
			return fmt.Errorf("plist contains more than one object")
		case xml.EndElement:
			if value.Name.Local != "plist" {
				return fmt.Errorf("plist closed by </%s>", value.Name.Local)
			}
			return nil
		default:
			return fmt.Errorf("unexpected XML token after plist object")
		}
	}
}

func requireEMLXEOF(decoder *xml.Decoder) error {
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.CharData:
			if strings.TrimSpace(string(value)) == "" {
				continue
			}
			return fmt.Errorf("trailing non-whitespace content")
		case xml.Comment, xml.ProcInst:
			continue
		default:
			return fmt.Errorf("trailing XML content")
		}
	}
}
