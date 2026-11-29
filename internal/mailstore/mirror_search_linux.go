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
	"slices"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const mirrorSearchHeadersSQL = "mailcli_mirror_search_headers"

const mirrorSearchQualified = `(d.id IS NOT NULL AND d.state = 'complete' AND d.generation = i.index_generation
AND m.index_generation = i.index_generation AND d.file_stamp = s.file_stamp AND s.health = 'verified'
AND EXISTS (SELECT 1 FROM mirror_search_fts_docsize p WHERE p.id = d.id))`

type mirrorSearchPlan struct {
	from       string
	where      string
	args       []any
	headerSQL  string
	headerArgs []any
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
		_, err := gateway.readProfiles(prepared.Query.AccountRef)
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
	scope, scopeComplete, err := gateway.mirrorSearchScope(ctx, tx, prepared.Query)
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
	snapshot := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%t:%s", epoch, revision, scopeComplete, encoded))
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
		return page, nil
	}
	return gateway.scanMirrorSearch(ctx, tx, prepared, scope, newMirrorSearchPlan(prepared, string(encoded)), page, previousGap)
}

func mirrorSearchStaleCursor() error {
	return operationError("search_cursor_stale", "the Linux mirror changed after the previous search page; restart without a cursor")
}

func (gateway *LinuxReadGateway) mirrorSearchScope(ctx context.Context, tx *sql.Tx, query mail.Query) (map[int64]LinuxMirrorMailbox, bool, error) {
	var explicit mailref.Mailbox
	accountRef, selector := query.AccountRef, query.MailboxRef
	if strings.HasPrefix(selector, "mbx_") {
		var err error
		explicit, err = mailref.DecodeMailbox(selector)
		if err != nil || !mailref.ValidUUID(explicit.AccountID) {
			return nil, false, mirrorInvalidReference("supply a valid Linux mailbox reference")
		}
		if accountRef != "" {
			accounts, err := gateway.readProfiles(accountRef)
			if err != nil {
				return nil, false, err
			}
			if accounts[0].ID != explicit.AccountID {
				return nil, false, &mail.ValidationError{Message: "mailbox ref does not belong to --account"}
			}
		}
		accountRef, err = mailref.EncodeAccount(explicit.AccountID)
		if err != nil {
			return nil, false, err
		}
	}
	profiles, err := gateway.readProfiles(accountRef)
	if err != nil {
		return nil, false, err
	}
	scope := make(map[int64]LinuxMirrorMailbox)
	complete, found, catalogUnknown := true, false, false
	for _, profile := range profiles {
		if (accountRef == "" && !profile.Enabled) || profile.IMAP == nil {
			continue
		}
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
				continue
			}
			if err != nil {
				return nil, false, err
			}
			catalog = []mirrorCatalogEntry{entry}
			found = true
		}
		for _, entry := range catalog {
			if !entry.Selectable {
				continue
			}
			if !entry.Selected {
				complete = complete && selector == ""
				continue
			}
			box, err := scanMirrorMailbox(tx.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND server_name = ? AND catalog_state = 'listed' AND selectable = 1`, profile.ID, entry.ServerName))
			if errors.Is(err, sql.ErrNoRows) {
				complete = false
				continue
			}
			if err != nil {
				return nil, false, classifyMirrorError(err)
			}
			complete = complete && box.Inventory.Complete
			scope[box.ID] = box
		}
	}
	if selector != "" && !found && !catalogUnknown {
		return nil, false, operationError("not_found", "the selected mailbox is absent from the Linux mirror catalog")
	}
	return scope, complete, nil
}

func newMirrorSearchPlan(prepared mail.PreparedQuery, boxes string) mirrorSearchPlan {
	query := prepared.Query
	plan := mirrorSearchPlan{headerSQL: "1", args: []any{boxes}}
	where := []string{"m.present = 1", `NOT EXISTS (SELECT 1 FROM json_each(m.flags) f WHERE lower(f.value) = '\deleted')`}
	if prepared.AfterUnix != nil {
		where = append(where, "m.internal_date >= ?")
		plan.args = append(plan.args, *prepared.AfterUnix)
	}
	if prepared.BeforeUnix != nil {
		where = append(where, "m.internal_date < ?")
		plan.args = append(plan.args, *prepared.BeforeUnix)
	}
	if query.Read != nil {
		where = append(where, `EXISTS (SELECT 1 FROM json_each(m.flags) f WHERE lower(f.value) = '\seen') = ?`)
		plan.args = append(plan.args, *query.Read)
	}
	if query.Flagged != nil {
		where = append(where, `EXISTS (SELECT 1 FROM json_each(m.flags) f WHERE lower(f.value) = '\flagged') = ?`)
		plan.args = append(plan.args, *query.Flagged)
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
	if query.Sender != "" || query.Recipient != "" || query.Subject != "" {
		plan.headerSQL = mirrorSearchHeadersSQL + "(m.headers, m.header_partial, ?, ?, ?)"
		plan.headerArgs = []any{foldSearchText(query.Sender), foldSearchText(query.Recipient), foldSearchText(query.Subject)}
		where = append(where, plan.headerSQL+" <> 0")
		plan.args = append(plan.args, plan.headerArgs...)
	}
	plan.from = ` FROM json_each(?) j JOIN mirror_mailboxes b ON b.id = j.value
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity`
	plan.where = " WHERE " + strings.Join(where, " AND ")
	return plan
}

// Negative metadata evidence requires a complete header. A partial or malformed
// header remains a candidate and carries an explicit coverage gap.
func filterMirrorSearchHeaders(raw []byte, partial bool, sender, recipient, subject string) int {
	headers, err := sourceHeadersFromReader(bytes.NewReader(raw))
	if err != nil {
		return -1
	}
	if sender != "" {
		if headers.FromError != nil {
			return -1
		}
		address, err := stdmail.ParseAddress(headers.From)
		if err != nil || (!strings.Contains(foldSearchText(address.Name), sender) && !strings.Contains(foldSearchText(address.Address), sender)) {
			if partial {
				return -1
			}
			return 0
		}
	}
	if subject != "" && !strings.Contains(foldSearchText(headers.Subject), subject) {
		if partial || headers.SubjectError != nil {
			return -1
		}
		return 0
	}
	if recipient != "" {
		for _, list := range [][]mail.Recipient{headers.To, headers.CC, headers.BCC} {
			for _, address := range list {
				if strings.Contains(foldSearchText(address.Name), recipient) || strings.Contains(foldSearchText(address.Address), recipient) {
					return 1
				}
			}
		}
		if partial || headers.ToError != nil || headers.CCError != nil || headers.BCCError != nil {
			return -1
		}
		return 0
	}
	return 1
}

func mirrorSearchFTSTerm(terms []string) string {
	var longest string
	for _, term := range terms {
		if len(term) < 3 || len(term) <= len(longest) || strings.ContainsFunc(term, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < '0' || r > '9')
		}) {
			continue
		}
		longest = term
	}
	if longest == "" {
		return ""
	}
	return `"` + longest + `"`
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
			return page, operationError("search_count_limit_exceeded", "exact candidate count exceeds --max-messages")
		}
	}
	columns := mirrorReadRowColumns + ", m.rowid, " + plan.headerSQL
	from, where := plan.from, plan.where
	args := append(append([]any{}, plan.headerArgs...), plan.args...)
	fts := ""
	if sourceScan {
		columns += `, COALESCE(s.sha256, ''), COALESCE(s.file_stamp, ''), COALESCE(s.octet_length, 0), COALESCE(s.health, ''),
CASE WHEN ` + mirrorSearchQualified + ` THEN d.id ELSE 0 END`
		from += ` CROSS JOIN mirror_identity i
LEFT JOIN mirror_sources s ON s.account_id = m.account_id AND s.sha256 = m.source_hash
LEFT JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256`
		if fts = mirrorSearchFTSTerm(terms); fts != "" {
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
	rows, err := tx.QueryContext(ctx, "SELECT "+columns+from+where+" ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?", args...)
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
		if sourceScan {
			extra = append(extra, &source.hash, &source.stamp, &source.octets, &health, &documentID)
		}
		member, err := readMirrorRow(rows, extra...)
		if err != nil {
			return page, classifyMirrorError(err)
		}
		item.DateReceivedNull = member.Header.InternalDate == nil
		if !item.DateReceivedNull {
			item.DateReceived = *member.Header.InternalDate
		}
		match, snippet, attachments := headerState == 1, "", 0
		if headerState != 1 {
			page.Coverage.SourcesComplete = false
		} else if sourceScan {
			source.account = member.Key.AccountID
			remaining := query.MaxBytes - page.Coverage.ScannedBytes
			if needed := min(source.octets, maximumRFCSourceBytes); documentID == 0 && health == "verified" && needed > remaining {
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
			scan, err := gateway.scanMirrorSearchSource(ctx, tx, query, terms, source, health, documentID)
			if err != nil {
				return page, err
			}
			mergeSearchCoverage(&page.Coverage, scan)
			match, snippet, attachments = scan.match, scan.snippet, scan.attachments
		}
		processed++
		last = item
		if match {
			summary, err := gateway.memberSummary(scope[member.Key.MailboxID], member)
			if err != nil {
				return page, err
			}
			summary.AttachmentCount = attachments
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

func (gateway *LinuxReadGateway) scanMirrorSearchSource(ctx context.Context, tx *sql.Tx, query mail.Query,
	terms []string, source mirrorSearchSource, health string, documentID int64) (candidateScan, error) {
	if health != "verified" {
		return candidateScan{missing: true, processed: true}, nil
	}
	var document mirrorSearchDocument
	var charged int64
	if documentID > 0 {
		statement := `SELECT original, body_start, attachment_count, state FROM mirror_search_documents WHERE id = ?`
		if len(terms) == 0 {
			statement = `SELECT '', 0, attachment_count, state FROM mirror_search_documents WHERE id = ?`
		}
		if err := tx.QueryRowContext(ctx, statement, documentID).Scan(&document.text, &document.bodyStart, &document.attachments, &document.state); err != nil {
			return candidateScan{}, classifyMirrorError(err)
		}
	} else {
		var err error
		document, charged, err = readMirrorSearchDocument(ctx, gateway.store, source, maximumRFCSourceBytes)
		if err != nil {
			if ctx.Err() != nil {
				return candidateScan{}, ctx.Err()
			}
			return candidateScan{missing: true, bytes: charged, processed: true}, nil
		}
	}
	whole := document.state == "complete"
	scan := candidateScan{processed: true, contentWhole: whole, bytes: charged, attachments: document.attachments,
		full: whole, partial: !whole, match: true}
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
		representations := newSearchTextRepresentations(document.text)
		var firstTerm string
		scan.match, firstTerm = containsAllFoldedSearchTerms(representations.folded, terms)
		if scan.match {
			body := strings.TrimPrefix(document.text[document.bodyStart:], " ")
			scan.snippet = snippetForMatch(&representations, body, firstTerm)
		}
	}
	return scan, nil
}
