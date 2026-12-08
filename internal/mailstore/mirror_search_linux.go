//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdmail "net/mail"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
)

const mirrorSearchHeadersSQL = "mailcli_mirror_search_headers"
const mirrorSearchFieldsSQL = "mailcli_mirror_search_fields"
const mirrorSearchFTSTermLimit = 8

const mirrorSearchSourceJoins = ` CROSS JOIN mirror_identity i
LEFT JOIN mirror_sources s ON s.account_id = m.account_id AND s.sha256 = m.source_hash
LEFT JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256`
const mirrorJoinedAttachmentCount = "CASE WHEN " + mirrorAttachmentCountVerified + " THEN d.attachment_count END"

const mirrorSearchQualified = `(d.id IS NOT NULL AND d.state = 'complete' AND d.generation = i.index_generation
AND m.index_generation = i.index_generation AND d.file_stamp = s.file_stamp AND s.health = 'verified'
AND EXISTS (SELECT 1 FROM mirror_search_fts_docsize p WHERE p.id = d.id))`

type mirrorSearchPlan struct {
	from      string
	where     string
	args      []any
	headerSQL string
}

func (gateway *LinuxReadGateway) SearchMessages(ctx context.Context, prepared mail.PreparedQuery) (_ mail.SearchPage, resultErr error) {
	page := mail.SearchPage{Messages: []mail.SearchMessage{}, Coverage: mail.SearchCoverage{
		Consistency: mail.SearchConsistencyBestEffort, Backend: "linux_mirror", CandidateMessagesExact: true,
	}}
	if err := gateway.load(ctx); err != nil {
		return page, err
	}
	if prepared.Cursor != nil && prepared.Cursor.StoreUUID != gateway.identity.StoreID {
		return page, &mail.ValidationError{Code: "invalid_cursor", Message: "search cursor belongs to a different mail store"}
	}
	if gateway.store == nil {
		profiles, _, err := gateway.readMailboxProfiles(prepared.Query.MailboxRef, prepared.Query.AccountRef)
		if err == nil {
			var hint mirrorFirstRead
			for _, profile := range profiles {
				hint.observe(profile)
			}
			page.Coverage.Reason, page.Coverage.SuggestedCommand = hint.guidance(len(gateway.profiles.Accounts))
		}
		if err == nil && prepared.Cursor != nil {
			err = mirrorSearchStaleCursor()
		}
		return page, err
	}
	if err := gateway.store.verifyFiles(ctx); err != nil {
		return page, classifyMirrorError(err)
	}
	tx, err := gateway.store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, classifyMirrorError(err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, classifyMirrorError(err))
		}
	}()
	var schemaVersion int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); err != nil {
		return page, classifyMirrorError(err)
	}
	if schemaVersion < 4 {
		return page, operationError(CodeLinuxMirrorStore, "initialize the local search schema with sync --index-only")
	}
	var storeID, epoch string
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT store_id, reference_epoch, search_revision
FROM mirror_identity WHERE singleton = 1`).Scan(&storeID, &epoch, &revision); err != nil {
		return page, classifyMirrorError(err)
	}
	if gateway.store.restoreEpoch != "" {
		epoch = gateway.store.restoreEpoch
	}
	if gateway.identity.StoreID != storeID || gateway.identity.ReferenceEpoch != epoch {
		return page, mirrorSearchStaleCursor()
	}
	var hint mirrorFirstRead
	var scopedAccounts []string
	scope, scopeComplete, err := gateway.mirrorSearchScope(ctx, tx, prepared.Query, &scopedAccounts, &hint)
	if err != nil {
		return page, err
	}
	ids := make([]int64, 0, len(scope))
	for id := range scope {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	encoded, err := json.Marshal(ids)
	if err != nil {
		return page, err
	}
	var scopeRevision string
	if schemaVersion >= mirrorScopedSearchVersion {
		selected, err := json.Marshal(scopedAccounts)
		if err != nil {
			return page, err
		}
		// Include configured accounts without a mirror row. Sorting by identity
		// makes equivalent profile orderings share the same token.
		if err := tx.QueryRowContext(ctx, `SELECT index_generation,
COALESCE((SELECT group_concat(value || ':' || COALESCE(a.search_revision,0), ',' ORDER BY value)
FROM json_each(?) j LEFT JOIN mirror_accounts a ON a.id=j.value WHERE value IS NOT NULL),'')
FROM mirror_identity WHERE singleton=1`, string(selected)).Scan(&revision, &scopeRevision); err != nil {
			return page, classifyMirrorError(err)
		}
		scopeRevision = ":v8:" + scopeRevision
	}
	snapshot := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%t:%s%s", epoch, revision, scopeComplete, encoded, scopeRevision))
	prepared.IndexRevision = hex.EncodeToString(snapshot[:])
	previousGap := false
	if prepared.Cursor != nil {
		cursorRevision, gap := strings.CutSuffix(prepared.Cursor.IndexRevision, ".partial")
		if cursorRevision != prepared.IndexRevision {
			return page, mirrorSearchStaleCursor()
		}
		previousGap = gap
	}
	page.Coverage.IndexRevision = prepared.IndexRevision
	page.Coverage.SourcesComplete = scopeComplete
	page.Coverage.Complete = scopeComplete && !previousGap
	if len(scope) == 0 {
		if !scopeComplete || hint.eligible == 0 || hint.excluded > 0 {
			page.Coverage.Reason, page.Coverage.SuggestedCommand = hint.guidance(len(gateway.profiles.Accounts))
		}
		if hint.eligible == 0 {
			page.Coverage.Complete = false
			page.Coverage.SourcesComplete = false
		}
		return page, nil
	}
	var single *LinuxMirrorMailbox
	if len(scope) == 1 {
		box := scope[ids[0]]
		single = &box
	}
	account := scope[ids[0]].AccountID
	for _, box := range scope {
		if box.AccountID != account {
			account = ""
			break
		}
	}
	page, err = gateway.scanMirrorSearch(ctx, tx, prepared, scope, newMirrorSearchPlan(prepared, string(encoded), single, account), page, previousGap)
	if err == nil && len(page.Messages) == 0 && !scopeComplete && !hint.hasInventory {
		page.Coverage.Reason, page.Coverage.SuggestedCommand = hint.guidance(len(gateway.profiles.Accounts))
	}
	return page, err
}

func mirrorSearchStaleCursor() error {
	return operationError("search_cursor_stale", "the Linux mirror changed after the previous search page; restart without a cursor")
}

func (gateway *LinuxReadGateway) mirrorSearchScope(ctx context.Context, tx *sql.Tx, query mail.Query, scopedAccounts *[]string, hint *mirrorFirstRead) (map[int64]LinuxMirrorMailbox, bool, error) {
	selector := query.MailboxRef
	profiles, explicit, err := gateway.readMailboxProfiles(selector, query.AccountRef)
	if err != nil {
		return nil, false, err
	}
	scope := make(map[int64]LinuxMirrorMailbox)
	complete, found, catalogUnknown := true, false, false
	for _, profile := range profiles {
		if (!explicit && !profile.Enabled) || profile.IMAP == nil {
			continue
		}
		hint.observe(profile)
		*scopedAccounts = append(*scopedAccounts, profile.ID)
		catalog, err := readCachedMirrorCatalog(ctx, tx, profile.ID)
		if err != nil {
			return nil, false, err
		}
		if catalog == nil {
			catalogUnknown, complete = true, false
		}
		if selector != "" {
			entry, err := recentMirrorMailbox(profile, catalog, selector)
			if errors.Is(err, ErrLinuxMirrorNotFound) {
				if catalog != nil && profile.Enabled {
					hint.absent++
				}
				continue
			}
			if err != nil {
				return nil, false, err
			}
			catalog = []mirrorCatalogEntry{entry}
			found = true
		}
		names := selectedMirrorMailboxNames(catalog)
		if len(names) == 0 {
			if catalog != nil && profile.Enabled {
				if slices.ContainsFunc(catalog, func(entry mirrorCatalogEntry) bool { return entry.Selectable }) {
					hint.excluded++
				} else {
					hint.absent++
				}
			}
			if selector != "" && len(catalog) == 1 && catalog[0].Selectable && !catalog[0].Selected {
				complete = false
			}
			continue
		}
		selected, err := json.Marshal(names)
		if err != nil {
			return nil, false, err
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND server_name IN (SELECT value FROM json_each(?))
AND catalog_state = 'listed' AND selectable = 1`, profile.ID, string(selected))
		if err != nil {
			return nil, false, classifyMirrorError(err)
		}
		materialized := 0
		for rows.Next() {
			box, err := scanMirrorMailbox(rows)
			if err != nil {
				return nil, false, classifyMirrorError(errors.Join(err, rows.Close()))
			}
			materialized++
			hint.observeInventory(box)
			complete = complete && box.Inventory.Complete
			scope[box.ID] = box
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, false, classifyMirrorError(err)
		}
		complete = complete && materialized == len(names)
	}
	if selector != "" && !found && !catalogUnknown {
		return nil, false, operationError("not_found", "the selected mailbox is absent from the Linux mirror catalog")
	}
	return scope, complete, nil
}

// newMirrorSearchPlan filters the memberships of the scoped mailboxes. One
// mailbox, given as single, binds its account, id and generation directly, so
// SQLite walks mirror_memberships_mailbox_date in date order and stops at the
// page limit instead of filtering and sorting every membership. Several
// mailboxes of one account, given as account, walk
// mirror_memberships_account_date in date order the same way and keep only
// rows of the scoped mailboxes; the unary plus keeps SQLite from trading
// that order for a mailbox lookup and a sort. A scope across accounts sorts.
func newMirrorSearchPlan(prepared mail.PreparedQuery, boxes string, single *LinuxMirrorMailbox, account string) mirrorSearchPlan {
	query := prepared.Query
	plan := mirrorSearchPlan{headerSQL: "1"}
	plan.from = ` FROM mirror_mailboxes b
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity`
	switch {
	case single != nil:
	case account != "":
		plan.from = ` FROM mirror_memberships m CROSS JOIN mirror_mailboxes b
ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity`
	default:
		plan.from = ` FROM json_each(?) j JOIN mirror_mailboxes b ON b.id = j.value
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity`
		plan.args = []any{boxes}
	}
	where := []string{"m.present = 1"}
	if query.Sender != "" || query.Recipient != "" || query.Subject != "" {
		sender, recipient, subject := foldSearchText(query.Sender), foldSearchText(query.Recipient), foldSearchText(query.Subject)
		// json_each returns one row for a scalar. Use its value in both
		// predicate and projection without running the Go parser twice.
		match, matchArgs := mirrorHeaderMatchSQL(sender, recipient, subject)
		plan.from += " CROSS JOIN json_each(" + match + ") header_match"
		plan.headerSQL = "header_match.value"
		plan.args = append(plan.args, matchArgs...)
		where = append(where, plan.headerSQL+" <> 0")
	}
	// The header match adds its arguments to the FROM clause, so the binding
	// arguments follow them.
	switch {
	case single != nil:
		where = append(where, "b.id = ? AND m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ?")
		plan.args = append(plan.args, single.ID, single.AccountID, single.ID, single.UIDValidity)
	case account != "":
		where = append(where, "m.account_id = ? AND +m.mailbox_id IN (SELECT value FROM json_each(?))")
		plan.args = append(plan.args, account, boxes)
	}
	if prepared.AfterUnix != nil {
		where = append(where, "m.internal_date >= ?")
		plan.args = append(plan.args, *prepared.AfterUnix)
	}
	if prepared.BeforeUnix != nil {
		where = append(where, "m.internal_date < ?")
		plan.args = append(plan.args, *prepared.BeforeUnix)
	}
	if query.Read == nil && query.Flagged == nil {
		where = append(where, mirrorStoredSearchColumns+` THEN m.flag_bits & 4 = 0
ELSE NOT EXISTS (SELECT 1 FROM json_each(m.flags) f WHERE lower(f.value) = '\deleted') END`)
	} else {
		stored := []string{"m.flag_bits & 4 = 0"}
		flags := []string{`COALESCE(max(lower(f.value) = '\deleted'), 0) = 0`}
		var flagArgs []any
		if query.Read != nil {
			stored = append(stored, "(m.flag_bits & 1 <> 0) = ?")
			flags = append(flags, `COALESCE(max(lower(f.value) = '\seen'), 0) = ?`)
			flagArgs = append(flagArgs, *query.Read)
		}
		if query.Flagged != nil {
			stored = append(stored, "(m.flag_bits & 2 <> 0) = ?")
			flags = append(flags, `COALESCE(max(lower(f.value) = '\flagged'), 0) = ?`)
			flagArgs = append(flagArgs, *query.Flagged)
		}
		where = append(where, mirrorStoredSearchColumns+" THEN "+strings.Join(stored, " AND ")+
			" ELSE (SELECT "+strings.Join(flags, " AND ")+" FROM json_each(m.flags) f) END")
		plan.args = append(append(plan.args, flagArgs...), flagArgs...)
	}
	if cursor := prepared.Cursor; cursor != nil {
		operator := "<"
		if cursor.Inclusive {
			operator = "<="
		}
		if cursor.ReceivedAtNull {
			where = append(where, "m.internal_date IS NULL AND m.rowid "+operator+" ?")
			plan.args = append(plan.args, cursor.RowID)
		} else {
			where = append(where, "((m.internal_date, m.rowid) "+operator+" (?, ?) OR m.internal_date IS NULL)")
			plan.args = append(plan.args, cursor.ReceivedAt, cursor.RowID)
		}
	}
	plan.where = " WHERE " + strings.Join(where, " AND ")
	return plan
}

// mirrorStoredSearchColumns opens a CASE whose THEN branch may read the
// stored search columns of m; its ELSE branch evaluates the row itself.
var mirrorStoredSearchColumns = fmt.Sprintf("CASE WHEN m.search_version = %d", mirrorSearchFoldVersion)

// mirrorHeaderMatchSQL returns the expression and arguments of the header
// match state: 1 match, 0 no match, -1 a candidate with a coverage gap. Rows
// with the current fold use the stored columns with the decision order of
// filterMirrorSearchHeaders; other rows, rows marked unstored and terms that
// contain the separator or a NUL byte call that function.
func mirrorHeaderMatchSQL(sender, recipient, subject string) (string, []any) {
	parsed := mirrorSearchHeadersSQL + "(m.headers, m.header_partial, ?, ?, ?)"
	parsedArgs := []any{sender, recipient, subject}
	if strings.ContainsAny(sender+recipient+subject, mirrorSearchSeparator+"\x00") {
		return parsed, parsedArgs
	}
	var definite, uncertain []string
	var definiteArgs, uncertainArgs []any
	for _, field := range []struct {
		term, column string
		errorBit     int
	}{
		{sender, "m.search_sender", mirrorSearchSenderError},
		{subject, "m.search_subject", mirrorSearchSubjectError},
		{recipient, "m.search_recipients", mirrorSearchRecipientError},
	} {
		if field.term == "" {
			continue
		}
		missing := fmt.Sprintf("instr(%s, ?) = 0", field.column)
		definite = append(definite, fmt.Sprintf("(%s AND m.search_state & %d = 0 AND m.header_partial = 0)", missing, field.errorBit))
		definiteArgs = append(definiteArgs, field.term)
		if field.errorBit == mirrorSearchSenderError {
			// A sender that failed to parse never matches.
			missing = fmt.Sprintf("(m.search_state & %d <> 0 OR %s)", field.errorBit, missing)
		}
		uncertain = append(uncertain, missing)
		uncertainArgs = append(uncertainArgs, field.term)
	}
	stored := fmt.Sprintf("%s AND m.search_state & %d = 0 THEN CASE WHEN m.search_state & %d <> 0 THEN -1 WHEN %s THEN 0 WHEN %s THEN -1 ELSE 1 END ELSE %s END",
		mirrorStoredSearchColumns, mirrorSearchUnstored, mirrorSearchParseError, strings.Join(definite, " OR "), strings.Join(uncertain, " OR "), parsed)
	return stored, append(append(definiteArgs, uncertainArgs...), parsedArgs...)
}

// Bits of mirror_memberships.search_state. The error bits record the parse
// outcome filterMirrorSearchHeaders sees; mirrorSearchUnstored marks a row
// whose folded fields contain a NUL byte and are matched by that function.
const (
	mirrorSearchParseError     = 1
	mirrorSearchSenderError    = 2
	mirrorSearchSubjectError   = 4
	mirrorSearchRecipientError = 8
	mirrorSearchUnstored       = 16
	// mirrorSearchSeparator joins the folded values of one field. A term
	// that contains it is matched by filterMirrorSearchHeaders instead.
	mirrorSearchSeparator = "\n"
)

// mirrorSearchFields folds the header values search matches into the stored
// search columns: a JSON array of the state bits, the sender's values, the
// subject and every recipient's values, each field's values joined by
// mirrorSearchSeparator. A term without the separator is contained in that
// join exactly when filterMirrorSearchHeaders finds it in one of the values.
func mirrorSearchFields(raw []byte) (string, error) {
	headers, err := sourceHeadersFromReader(bytes.NewReader(raw))
	if err != nil {
		return fmt.Sprintf(`[%d,"","",""]`, mirrorSearchParseError), nil
	}
	state := 0
	if headers.FromError != nil {
		state |= mirrorSearchSenderError
	}
	if headers.SubjectError != nil {
		state |= mirrorSearchSubjectError
	}
	if headers.ToError != nil || headers.CCError != nil || headers.BCCError != nil {
		state |= mirrorSearchRecipientError
	}
	sender := []string{foldSearchText(headers.FromAuthor.Name), foldSearchText(headers.FromAuthor.Address)}
	if strings.ContainsAny(headers.FromAuthor.Address, "\"\\") {
		if decoded, err := stdmail.ParseAddress(headers.FromAuthor.Address); err == nil {
			sender = append(sender, foldSearchText(decoded.Address))
		}
	}
	var recipients []string
	for _, list := range [][]mail.Recipient{headers.To, headers.CC, headers.BCC} {
		for _, address := range list {
			recipients = append(recipients, foldSearchText(address.Name), foldSearchText(address.Address))
		}
	}
	fields := []string{strings.Join(sender, mirrorSearchSeparator), foldSearchText(headers.Subject), strings.Join(recipients, mirrorSearchSeparator)}
	if slices.ContainsFunc(fields, func(field string) bool { return strings.Contains(field, "\x00") }) {
		return fmt.Sprintf(`[%d,"","",""]`, mirrorSearchUnstored), nil
	}
	encoded, err := json.Marshal([]any{state, fields[0], fields[1], fields[2]})
	return string(encoded), err
}

// Negative metadata evidence requires a complete header. A partial or malformed
// header remains a candidate and carries an explicit coverage gap.
func filterMirrorSearchHeaders(raw []byte, partial bool, sender, recipient, subject string) int {
	headers, err := sourceHeadersFromReader(bytes.NewReader(raw))
	if err != nil {
		return -1
	}
	state := 1
	if sender != "" && (headers.FromError != nil || !mirrorSearchSenderMatches(headers.FromAuthor, sender)) {
		if !partial && headers.FromError == nil {
			return 0
		}
		state = -1
	}
	if subject != "" && !strings.Contains(foldSearchText(headers.Subject), subject) {
		if !partial && headers.SubjectError == nil {
			return 0
		}
		state = -1
	}
	if recipient != "" {
		for _, list := range [][]mail.Recipient{headers.To, headers.CC, headers.BCC} {
			for _, address := range list {
				if mirrorSearchAddressMatches(address, recipient) {
					return state
				}
			}
		}
		if partial || headers.ToError != nil || headers.CCError != nil || headers.BCCError != nil {
			return -1
		}
		return 0
	}
	return state
}

func mirrorSearchAddressMatches(address mail.Recipient, term string) bool {
	return strings.Contains(foldSearchText(address.Name), term) || strings.Contains(foldSearchText(address.Address), term)
}

func mirrorSearchSenderMatches(author mail.Recipient, term string) bool {
	if mirrorSearchAddressMatches(author, term) {
		return true
	}
	if !strings.ContainsAny(author.Address, "\"\\") {
		return false
	}
	// Preserve the decoded identity of an RFC-quoted local part.
	decoded, err := stdmail.ParseAddress(author.Address)
	return err == nil && strings.Contains(foldSearchText(decoded.Address), term)
}

// mirrorSearchFTSExpression returns the MATCH expression that preselects
// documents for the shared matcher. The trigram index holds the folded text
// by code point, so every folded term of at least three code points is a
// quoted phrase that matches exactly the documents whose folded text contains
// it. Shorter terms have no trigram, and a term with a NUL byte matches no
// indexed document, so both stay with the scan.
func mirrorSearchFTSExpression(terms []string) string {
	var longest string
	var eligible [mirrorSearchFTSTermLimit]string
	count := 0
	for _, term := range terms {
		if utf8.RuneCountInString(term) < 3 || strings.ContainsRune(term, 0) {
			continue
		}
		term = strings.ReplaceAll(term, `"`, `""`)
		if len(term) > len(longest) {
			longest = term
		}
		if count < len(eligible) {
			eligible[count] = term
			count++
		}
	}
	if count == 0 {
		return ""
	}
	// Keep the most selective length candidate from the previous path even
	// when a long query contains more terms than the bounded MATCH expression.
	if !slices.Contains(eligible[:count], longest) {
		eligible[count-1] = longest
	}
	return `"` + strings.Join(eligible[:count], `" AND "`) + `"`
}

func (gateway *LinuxReadGateway) scanMirrorSearch(ctx context.Context, tx *sql.Tx, prepared mail.PreparedQuery,
	scope map[int64]LinuxMirrorMailbox, plan mirrorSearchPlan, page mail.SearchPage, previousGap bool) (_ mail.SearchPage, resultErr error) {
	query := prepared.Query
	sourceScan := requiresSourceScan(query)
	terms := normalizedSearchTerms(query.Text)
	count := 0
	if query.ExactCount {
		args := append(append([]any{}, plan.args...), query.MaxMessages+1)
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1"+plan.from+plan.where+" LIMIT ?)", args...).Scan(&count); err != nil {
			return page, classifyMirrorError(err)
		}
		if count > query.MaxMessages {
			return page, &Error{Code: "search_count_limit_exceeded", Message: "exact candidate count exceeds --max-messages", Flag: "--max-messages"}
		}
	}
	attachmentCount := gateway.store.attachmentCountSQL()
	if sourceScan {
		attachmentCount = mirrorJoinedAttachmentCount
	}
	columns := mirrorReadRowColumns + ", " + attachmentCount + ", m.rowid AS membership_row, ordered.header_state"
	from, where := plan.from, plan.where
	args := slices.Clone(plan.args)
	fts, joins := "", ""
	if sourceScan {
		qualifiedID := "CASE WHEN " + mirrorSearchQualified + " THEN d.id ELSE 0 END"
		columns += `, COALESCE(s.sha256, ''), COALESCE(s.file_stamp, ''), COALESCE(s.octet_length, 0), COALESCE(s.health, ''),
` + qualifiedID + `, COALESCE(d.attachment_count, 0), COALESCE(d.body_start, 0)`
		if len(terms) == 0 {
			columns += `, ''`
		} else {
			columns += `, COALESCE((SELECT original FROM mirror_search_documents WHERE id = ` + qualifiedID + `), '')`
		}
		from += mirrorSearchSourceJoins
		joins = mirrorSearchSourceJoins
		if fts = mirrorSearchFTSExpression(terms); fts != "" {
			where += ` AND (NOT ` + mirrorSearchQualified + ` OR d.id IN (SELECT rowid FROM mirror_search_fts WHERE mirror_search_fts MATCH ?))`
			args = append(args, fts)
			page.Coverage.Backend = "linux_fts5"
		}
	}
	maximum := query.Limit
	if sourceScan {
		maximum = query.MaxMessages
	}
	args = append(args, maximum+1)
	// Sort only the membership keys, then read each row and its text while
	// the page consumes it: the ordered keys drive the outer loop, so a full
	// page leaves later rows and texts unread.
	statement := "SELECT " + columns + " FROM (SELECT m.rowid AS membership_key, m.internal_date AS received, " +
		plan.headerSQL + " AS header_state" + from + where + " ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?) ordered" +
		" CROSS JOIN mirror_memberships m ON m.rowid = ordered.membership_key" + joins +
		" ORDER BY ordered.received DESC, ordered.membership_key DESC"
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return page, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	var last messageRecord
	processed, visited := 0, 0
	more, inclusive := false, false
	for rows.Next() {
		visited++
		if processed == maximum || len(page.Messages) == query.Limit {
			more = true
			break
		}
		var item messageRecord
		var headerState int
		extra := []any{&item.RowID, &headerState}
		var source mirrorSearchSource
		var health string
		var documentID int64
		var indexed mirrorSearchDocument
		if sourceScan {
			extra = append(extra, &source.hash, &source.stamp, &source.octets, &health, &documentID, &indexed.attachments, &indexed.bodyStart, &indexed.text)
		}
		member, err := readMirrorRow(rows, extra...)
		if err != nil {
			return page, classifyMirrorError(err)
		}
		item.DateReceivedNull = member.Header.InternalDate == nil
		if !item.DateReceivedNull {
			item.DateReceived = *member.Header.InternalDate
		}
		match, snippet := headerState == 1, ""
		if headerState != 1 {
			page.Coverage.SourcesComplete = false
		} else if sourceScan {
			source.account = member.Key.AccountID
			if documentID > 0 && len(terms) > 0 && !validSearchBodyStart(indexed.text, indexed.bodyStart) {
				documentID = 0
			}
			if documentID == 0 && health == "verified" {
				needed, err := gateway.searchSourceBytes(ctx, source)
				if err != nil {
					page.Coverage.SourcesComplete, page.Coverage.Complete, page.Coverage.CandidateMessagesExact = false, false, false
					page.Coverage.CandidateMessages = visited
					return page, err
				}
				if needed > query.MaxBytes-page.Coverage.ScannedBytes-page.Coverage.VerifiedBytes {
					if processed == 0 {
						required, ok := roundSearchBudgetBytes(needed)
						if !ok {
							return page, operationError("search_budget_too_small", "required search byte budget cannot be represented")
						}
						return page, &searchBudgetTooSmallError{requiredBytes: required, maximumBytes: query.MaxBytes}
					}
					last, more, inclusive = item, true, true
					break
				}
			}
			scan, err := gateway.scanMirrorSearchSource(ctx, query, terms, source, health, documentID, indexed)
			if err != nil {
				page.Coverage.ScannedBytes += scan.bytes
				page.Coverage.SourcesComplete, page.Coverage.Complete, page.Coverage.CandidateMessagesExact = false, false, false
				page.Coverage.CandidateMessages = visited
				return page, err
			}
			mergeSearchCoverage(&page.Coverage, scan)
			match, snippet = scan.match, scan.snippet
			if scan.contentWhole {
				member.AttachmentCount = &scan.attachments
			}
		}
		processed++
		last = item
		if match {
			summary, err := gateway.memberSummary(scope[member.Key.MailboxID], member)
			if err != nil {
				return page, err
			}
			page.Messages = append(page.Messages, mail.SearchMessage{Summary: summary, Snippet: snippet})
		}
	}
	if err := rows.Err(); err != nil {
		return page, classifyMirrorError(err)
	}
	page.Coverage.CandidateMessages, page.Coverage.CandidateMessagesExact = visited, !more && fts == ""
	if query.ExactCount {
		page.Coverage.CandidateMessages, page.Coverage.CandidateMessagesExact = count, true
	}
	page.Coverage.Complete = page.Coverage.SourcesComplete && !previousGap && (!sourceScan || !more)
	if more {
		if previousGap || !page.Coverage.SourcesComplete {
			prepared.IndexRevision += ".partial"
		}
		var err error
		if inclusive {
			page.NextCursor, err = searchCursorForInclusive(last, prepared.Fingerprint, gateway.identity.StoreID, prepared.IndexRevision)
		} else {
			page.NextCursor, err = searchCursorFor(last, prepared.Fingerprint, gateway.identity.StoreID, prepared.IndexRevision)
		}
		return page, err
	}
	return page, nil
}

// searchSourceBytes is the I/O reading one source costs: its prefix, or the
// whole source when its verified file stamp no longer matches and the read
// must hash everything. A missing or unreadable blob costs only the prefix
// attempt, which then degrades the source; a cancellation stays one.
func (gateway *LinuxReadGateway) searchSourceBytes(ctx context.Context, source mirrorSearchSource) (int64, error) {
	if source.octets <= gateway.searchPrefixBytes {
		return source.octets, nil
	}
	err := privatefile.CheckBlobStamp(ctx, gateway.store.root, source.account, source.hash, source.stamp)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if errors.Is(err, privatefile.ErrChanged) && !errors.Is(err, os.ErrNotExist) {
		return source.octets, nil
	}
	return gateway.searchPrefixBytes, nil
}

func (gateway *LinuxReadGateway) scanMirrorSearchSource(ctx context.Context, query mail.Query,
	terms []string, source mirrorSearchSource, health string, documentID int64, document mirrorSearchDocument) (candidateScan, error) {
	if health != "verified" {
		return candidateScan{missing: true, processed: true}, nil
	}
	var charged int64
	if documentID > 0 {
		document.state = "complete"
	} else {
		var err error
		document, charged, err = gateway.readSearchDocument(ctx, gateway.store, source, gateway.searchPrefixBytes)
		if err != nil {
			if ctx.Err() != nil {
				return candidateScan{}, ctx.Err()
			}
			if mirrorSearchSourceHealth(err) != "" {
				return candidateScan{missing: true, bytes: charged, processed: true}, nil
			}
			return candidateScan{bytes: charged}, operationErrorWithCause(CodeLinuxMirrorStore, "could not read the local search source", classifyMirrorError(err))
		}
	}
	whole := document.state == "complete"
	scan := candidateScan{processed: true, contentWhole: whole, bytes: charged, attachments: document.attachments,
		full: whole, partial: !whole, match: true}
	// A changed file stamp makes the read hash the whole source; the read-only
	// search cannot persist the renewed stamp, so sync renews it.
	if documentID == 0 && source.octets > gateway.searchPrefixBytes && document.stamp != source.stamp {
		scan.verifiedBytes = source.octets - charged
	}
	if query.HasAttachment != nil {
		scan.match = document.attachments > 0
		if !*query.HasAttachment {
			scan.match = whole && document.attachments == 0
		}
		if documentID > 0 && len(terms) == 0 {
			scan.full, scan.catalogProven = false, true
		}
	}
	if scan.match && len(terms) != 0 {
		if document.bodyStart < 0 || document.bodyStart > len(document.text) {
			return candidateScan{missing: true, processed: true}, nil
		}
		var firstTerm string
		scan.match, firstTerm = containsAllSearchTerms(document.text, terms)
		if scan.match {
			// Only a match pays for the full folded copy its snippet maps from.
			representations := newSearchTextRepresentations(document.text)
			body := strings.TrimPrefix(document.text[document.bodyStart:], " ")
			if !norm.NFC.IsNormalString(body) {
				// Removing invisible formatting after NFC can join previously
				// separated characters into a new combining sequence.
				normalized := newSearchTextRepresentations(norm.NFC.String(body))
				if strings.Contains(normalized.folded, firstTerm) {
					scan.snippet = snippetForFoldedSearchText(&normalized, firstTerm)
				} else {
					scan.snippet = snippetForFoldedSearchText(&representations, firstTerm)
				}
			} else {
				representations.bodyStart = document.bodyStart
				scan.snippet = snippetForMatch(&representations, firstTerm)
			}
		}
	}
	return scan, nil
}
