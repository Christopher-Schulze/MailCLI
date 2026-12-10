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

// mirrorSearchPlans holds the plans of one search: count filters every
// scoped membership for the exact count, and parts order the rows, one part
// per account of the scope.
type mirrorSearchPlans struct {
	count mirrorSearchPlan
	parts []mirrorSearchPlan
	// hits enables the hit-driven start; nil below schema 14.
	hits *mirrorSearchHits
	// short enables the candidates of a term of one or two code points
	// (schema 16); it implies hits.
	short bool
}

// mirrorSearchHits binds the hit-driven start: the scoped mailboxes and
// accounts as JSON arrays, the current index generation, and documents, a
// query of the ids (column id) of the indexed documents that may contain the
// query's terms, with documentArgs. Without documents no indexed document
// matches the query, and only the memberships without a current marker are
// candidates.
type mirrorSearchHits struct {
	boxes, accounts string
	generation      int64
	documents       string
	documentArgs    []any
}

// mirrorSearchFTSDocuments selects the documents that match an FTS
// expression.
const mirrorSearchFTSDocuments = "SELECT rowid AS id FROM mirror_search_fts WHERE mirror_search_fts MATCH ?"

// mirrorSearchShortDocuments selects the documents that may contain a term
// of one or two code points: a trigram of the vocabulary starts with it, the
// tail starts with it, or the document has no tail yet; for a term of one
// code point mirrorSearchShortLastDocuments adds the documents whose tail
// ends with it. A trigram and a tail are folded text, so the term's byte
// range ends below the term followed by 0xFF, which no UTF-8 text holds.
const (
	mirrorSearchShortDocuments = `SELECT doc AS id FROM mirror_search_vocab WHERE term >= ? AND term < ?
UNION SELECT id FROM mirror_search_documents WHERE tail >= ? AND tail < ?
UNION SELECT d.id FROM json_each(?) a CROSS JOIN mirror_search_documents d ON d.account_id = a.value AND d.tail IS NULL`
	mirrorSearchShortLastDocuments = `
UNION SELECT id FROM mirror_search_documents WHERE substr(tail, -1) = ?`
)

// mirrorSearchShortInstanceLimit bounds the occurrences a short term may
// have for its documents to filter the search from its first row.
const mirrorSearchShortInstanceLimit = 2560

// mirrorSearchShortSharedLimit bounds the occurrences of the short terms of
// one query together once the newest messages did not fill its page. Each
// term has an equal share and every term within it narrows the search, so
// their order does not matter. At 20,000 messages a term beyond the bound
// costs 7 ms more; with 200,000 occurrences a term in all but the newest
// 1,024 messages took 108 ms instead of 41.
const mirrorSearchShortSharedLimit = 50_000

// mirrorSearchShortInstancesSQL reads up to ?3 occurrences of a short term:
// the vocabulary instances of the trigrams that start with it and the tails
// that hold it, where no trigram starts. Without the tails a term that ends
// most messages would pass as a rare one.
const mirrorSearchShortInstancesSQL = `SELECT count(*) FROM (SELECT 1 FROM mirror_search_vocab WHERE term >= ?1 AND term < ?2
UNION ALL SELECT 1 FROM mirror_search_documents WHERE tail >= ?1 AND tail < ?2
UNION ALL SELECT 1 FROM mirror_search_documents WHERE substr(tail, -1) = ?1 LIMIT ?3)`

// mirrorSearchShortTermLimit bounds the short terms of one query whose
// occurrences a search counts.
const mirrorSearchShortTermLimit = 8

// mirrorSearchShortTerms returns up to mirrorSearchShortTermLimit terms of
// one or two code points whose documents a search may read, those of two code
// points first.
func mirrorSearchShortTerms(terms []string) []string {
	var short []string
	for _, length := range []int{2, 1} {
		for _, term := range terms {
			if len(short) < mirrorSearchShortTermLimit && utf8.RuneCountInString(term) == length && !strings.ContainsRune(term, 0) {
				short = append(short, term)
			}
		}
	}
	return short
}

// mirrorSearchDocuments chooses the query of the documents that may match
// every term, with its arguments: the intersection of the documents of every
// short term below shortLimit occurrences and, while fewer than longLimit of
// the index match them, of the terms of at least three code points. Without
// such a short term it returns the documents of the longer terms however many
// they are, and without longer terms "": the search then begins without a
// document filter. The longer terms are counted only beside a short term that
// narrows the search.
func mirrorSearchDocuments(ctx context.Context, tx *sql.Tx, terms []string, short bool, accounts string, longLimit, shortLimit int) (string, []any, error) {
	var queries []string
	var args []any
	if short {
		var err error
		if queries, args, err = mirrorSearchRareShortTerms(ctx, tx, mirrorSearchShortTerms(terms), accounts, shortLimit); err != nil {
			return "", nil, err
		}
	}
	long := mirrorSearchFTSExpression(terms)
	if len(queries) == 0 {
		if long == "" {
			return "", nil, nil
		}
		return mirrorSearchFTSDocuments, []any{long}, nil
	}
	if long != "" {
		var matched int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (`+mirrorSearchFTSDocuments+` LIMIT ?)`, long, longLimit).Scan(&matched); err != nil {
			return "", nil, err
		}
		if matched < longLimit {
			queries, args = append(queries, mirrorSearchFTSDocuments), append(args, long)
		}
	}
	if len(queries) == 1 {
		return queries[0], args, nil
	}
	return mirrorSearchIntersection(ctx, tx, queries, args)
}

// mirrorSearchRareShortTerms returns the documents queries of the short terms
// with fewer than limit occurrences and their joined arguments.
func mirrorSearchRareShortTerms(ctx context.Context, tx *sql.Tx, shortTerms []string, accounts string, limit int) ([]string, []any, error) {
	var queries []string
	var args []any
	for _, term := range shortTerms {
		documents, documentArgs, err := mirrorSearchShortCandidates(ctx, tx, term, accounts, limit)
		if err != nil {
			return nil, nil, err
		}
		if documents != "" {
			queries, args = append(queries, documents), append(args, documentArgs...)
		}
	}
	return queries, args, nil
}

// mirrorSearchIntersection reads the documents that each of the documents
// queries returns and returns the query of that list, so a search that uses
// it several times reads the index once. A message matches a search only if
// it holds every term, so no list of a single term is shorter.
func mirrorSearchIntersection(ctx context.Context, tx *sql.Tx, queries []string, args []any) (string, []any, error) {
	var documents string
	if err := tx.QueryRowContext(ctx, "SELECT json_group_array(id) FROM (SELECT id FROM ("+
		strings.Join(queries, ") INTERSECT SELECT id FROM (")+"))", args...).Scan(&documents); err != nil {
		return "", nil, err
	}
	return "SELECT value AS id FROM json_each(?)", []any{documents}, nil
}

// mirrorSearchShortCandidates returns the documents query of a short term
// for the accounts, a JSON array, unless it has limit or more occurrences:
// reading them could cost more than the date walk saves.
func mirrorSearchShortCandidates(ctx context.Context, tx *sql.Tx, term, accounts string, limit int) (string, []any, error) {
	high := term + "\xff"
	var instances int
	if err := tx.QueryRowContext(ctx, mirrorSearchShortInstancesSQL, term, high, limit).Scan(&instances); err != nil || instances >= limit {
		return "", nil, err
	}
	documents, args := mirrorSearchShortDocuments, []any{term, high, term, high, accounts}
	if utf8.RuneCountInString(term) == 1 {
		documents, args = documents+mirrorSearchShortLastDocuments, append(args, term)
	}
	return documents, args, nil
}

// mirrorSearchHitLimit is the default bound of the index hits of the
// hit-driven start in the searched mailboxes. The hit-driven start costs time
// per hit alone, 8 ms at 303 hits and 17 ms at 1,429 among 20,000 messages.
// The date walk depends on where the hits lie: below 10 ms when they spread
// evenly over the dates, but 164 to 172 ms when only old messages hold them,
// growing with the mailbox since it reads everything newer first. The limit
// therefore lies above the point where both meet for evenly spread hits: it
// gives up a little there to avoid that walk.
const mirrorSearchHitLimit = 2048

// mirrorSearchHitReadLimit bounds the hits read in the whole index, a quarter
// above the limit of the searched mailboxes: hits beyond the scope leave the
// decision to the count in the scope until that many were read.
func mirrorSearchHitReadLimit(hitLimit int) int {
	return hitLimit + hitLimit/4
}

// mirrorSearchStaleLimit is the default bound of the memberships of the
// searched mailboxes without a current search marker: the hit-driven start
// reads every one of them, the date walk only those before its page is full,
// which at 50,000 messages made the hit-driven start cheaper for a rare term
// at every measured count up to 5,000. The count reads at most
// mirrorSearchStaleReadFactor x limit rows of the scoped accounts, so stale
// rows elsewhere bound its cost.
const (
	mirrorSearchStaleLimit      = 8192
	mirrorSearchStaleReadFactor = 4
)

// The candidates of the hit-driven start are the only memberships that can
// satisfy "NOT qualified OR d.id IN (documents)": a membership with a current
// marker is qualified (schema 14), so every other candidate is a membership
// of an index hit. Every candidate satisfies it as well, so the start needs no
// document filter. mirrorSearchHitCandidates reaches the memberships of the
// documents through mirror_memberships_source, binding the documents'
// arguments and then the accounts; mirrorSearchStaleCandidates reads the
// memberships without a current marker as two ranges of
// mirror_memberships_search_marker. UNION removes duplicates.
func mirrorSearchHitCandidates(documents string) string {
	return `SELECT h.rowid AS candidate FROM (` + documents + `) x
CROSS JOIN mirror_search_documents hd ON hd.id = x.id
CROSS JOIN mirror_memberships h ON h.account_id = hd.account_id AND h.source_hash = hd.source_hash
WHERE hd.account_id IN (SELECT value FROM json_each(?)) AND h.present = 1
UNION `
}

const mirrorSearchStaleCandidates = `SELECT h.rowid AS candidate FROM json_each(?) a CROSS JOIN mirror_memberships h
ON h.account_id = a.value AND h.present = 1 AND h.index_generation < ?
UNION SELECT h.rowid FROM json_each(?) a CROSS JOIN mirror_memberships h
ON h.account_id = a.value AND h.present = 1 AND h.index_generation > ?`

// mirrorSearchDocumentFilter keeps the memberships that are not qualified and
// those whose document is among documents.
func mirrorSearchDocumentFilter(documents string) string {
	return ` AND (NOT ` + mirrorSearchQualified + ` OR d.id IN (` + documents + `))`
}

// mirrorSearchScopedHitsSQL reads up to a bound of documents and counts, up
// to a limit, those with a present membership in mailboxes; it binds the
// documents' arguments, the bound, the mailboxes and the limit.
func mirrorSearchScopedHitsSQL(documents string) string {
	return `SELECT count(*) FROM (SELECT 1 FROM (SELECT hd.account_id, hd.source_hash FROM (` + documents + `) x
CROSS JOIN mirror_search_documents hd ON hd.id = x.id LIMIT ?) y
WHERE EXISTS (SELECT 1 FROM mirror_memberships h WHERE h.account_id = y.account_id AND h.source_hash = y.source_hash
 AND h.present = 1 AND h.mailbox_id IN (SELECT value FROM json_each(?))) LIMIT ?)`
}

// mirrorSearchStaleCountSQL reads up to ?4 present memberships of the
// accounts ?1 without the current marker ?3 as the two ranges of the partial
// index mirror_memberships_search_marker and returns how many it read and
// how many of them belong to the mailboxes ?2.
const mirrorSearchStaleCountSQL = `SELECT count(*), COALESCE(sum(scoped), 0) FROM (
SELECT h.mailbox_id IN (SELECT value FROM json_each(?2)) AS scoped
FROM json_each(?1) a CROSS JOIN mirror_memberships h ON h.account_id = a.value AND h.present = 1 AND h.index_generation < ?3
UNION ALL SELECT h.mailbox_id IN (SELECT value FROM json_each(?2))
FROM json_each(?1) a CROSS JOIN mirror_memberships h ON h.account_id = a.value AND h.present = 1 AND h.index_generation > ?3 LIMIT ?4)`

// mirrorSearchPostingsSQL reports whether every complete document has its
// FTS row, counting both through small structures.
const mirrorSearchPostingsSQL = `SELECT (SELECT count(*) FROM mirror_search_fts_docsize) =
(SELECT count(*) FROM mirror_search_documents WHERE state = 'complete')`

// mirrorSearchHitStart reports whether a search starts from its index hits:
// fewer than hitLimit documents are among its documents, if any, or fewer
// than hitLimit of them in the scoped mailboxes among fewer than
// mirrorSearchHitReadLimit(hitLimit) matches; and fewer than staleLimit
// present memberships of the scoped mailboxes lack a current marker, found
// among fewer than mirrorSearchStaleReadFactor x staleLimit present
// memberships without one in the scoped accounts. Otherwise the date walk
// stops at the page limit sooner. frequent reports that the documents reached
// mirrorSearchHitReadLimit(hitLimit).
func mirrorSearchHitStart(ctx context.Context, tx *sql.Tx, hits mirrorSearchHits, hitLimit, staleLimit int) (start, frequent bool, _ error) {
	if hitLimit <= 0 || staleLimit <= 0 {
		return false, false, nil
	}
	// The checks run from the one that rejects a frequent term to the one
	// that only a search about to start from its hits needs.
	var matched, read, stale int
	if hits.documents != "" {
		hitReadLimit := mirrorSearchHitReadLimit(hitLimit)
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (`+hits.documents+` LIMIT ?)`,
			append(slices.Clone(hits.documentArgs), hitReadLimit)...).Scan(&matched); err != nil || matched >= hitReadLimit {
			return false, err == nil, err
		}
		// A term frequent elsewhere may still be rare in the scope.
		if matched >= hitLimit {
			args := append(slices.Clone(hits.documentArgs), hitReadLimit, hits.boxes, hitLimit)
			if err := tx.QueryRowContext(ctx, mirrorSearchScopedHitsSQL(hits.documents), args...).Scan(&matched); err != nil || matched >= hitLimit {
				return false, false, err
			}
		}
	}
	readLimit := mirrorSearchStaleReadFactor * staleLimit
	if err := tx.QueryRowContext(ctx, mirrorSearchStaleCountSQL, hits.accounts, hits.boxes, hits.generation, readLimit).Scan(&read, &stale); err != nil ||
		read >= readLimit || stale >= staleLimit {
		return false, false, err
	}
	// A complete document owns exactly one FTS row, written and deleted with
	// it. A complete document without one is not qualified although its
	// memberships keep a current marker, so the hit-driven start would skip
	// them; the date walk then reads every candidate until the indexer
	// restores the rows.
	var postings bool
	err := tx.QueryRowContext(ctx, mirrorSearchPostingsSQL).Scan(&postings)
	return postings, false, err
}

// mirrorSearchAccountParts returns one plan per account of the scope, each
// walking that account's date index, and the scope's accounts in order.
func mirrorSearchAccountParts(prepared mail.PreparedQuery, scope map[int64]LinuxMirrorMailbox, ids []int64) ([]mirrorSearchPlan, []string, error) {
	boxes := make(map[string][]int64)
	var accounts []string
	for _, id := range ids {
		account := scope[id].AccountID
		if _, ok := boxes[account]; !ok {
			accounts = append(accounts, account)
		}
		boxes[account] = append(boxes[account], id)
	}
	slices.Sort(accounts)
	parts := make([]mirrorSearchPlan, 0, len(accounts))
	for _, account := range accounts {
		encoded, err := json.Marshal(boxes[account])
		if err != nil {
			return nil, nil, err
		}
		var single *LinuxMirrorMailbox
		if len(boxes[account]) == 1 {
			box := scope[boxes[account][0]]
			single = &box
		}
		parts = append(parts, newMirrorSearchPlan(prepared, string(encoded), single, account, nil))
	}
	return parts, accounts, nil
}

// mirrorSearchKeys returns the statement that orders the membership keys of
// every part by date and keeps the first limit. Several parts form one
// compound SELECT whose ORDER BY SQLite applies to each part: it merges the
// parts' ordered walks and stops at the limit. A part wrapped in a subquery
// with its own ORDER BY and LIMIT would instead be sorted whole before the
// merge, reading up to limit rows of every part.
func mirrorSearchKeys(parts []mirrorSearchPlan, joins, filter string, filterArgs []any, limit int) (string, []any) {
	statements := make([]string, 0, len(parts))
	var args []any
	for _, part := range parts {
		statements = append(statements, "SELECT m.rowid AS membership_key, m.internal_date AS received, "+part.headerSQL+
			" AS header_state"+part.from+joins+part.where+filter)
		args = append(append(args, part.args...), filterArgs...)
	}
	order := " ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?"
	if len(statements) > 1 {
		order = " ORDER BY received DESC, membership_key DESC LIMIT ?"
	}
	return strings.Join(statements, " UNION ALL ") + order, append(args, limit)
}

// mirrorSearchStatement reads the columns of each ordered membership key
// while the page consumes it.
func mirrorSearchStatement(columns, keys, joins string) string {
	return "SELECT " + columns + " FROM (" + keys + ") ordered" +
		" CROSS JOIN mirror_memberships m ON m.rowid = ordered.membership_key" + joins +
		" ORDER BY ordered.received DESC, ordered.membership_key DESC"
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
	var generation int64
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
FROM mirror_identity WHERE singleton=1`, string(selected)).Scan(&generation, &scopeRevision); err != nil {
			return page, classifyMirrorError(err)
		}
		revision = generation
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
	parts, accounts, err := mirrorSearchAccountParts(prepared, scope, ids)
	if err != nil {
		return page, err
	}
	account := ""
	if len(accounts) == 1 {
		account = accounts[0]
	}
	plans := mirrorSearchPlans{count: newMirrorSearchPlan(prepared, string(encoded), single, account, nil), parts: parts}
	if len(parts) == 1 {
		plans.parts = []mirrorSearchPlan{plans.count}
	}
	// The hit-driven start relies on the search marker that schema 14 keeps
	// exact.
	if schemaVersion >= mirrorSearchMarkerVersion {
		selected, err := json.Marshal(accounts)
		if err != nil {
			return page, err
		}
		plans.hits = &mirrorSearchHits{boxes: string(encoded), accounts: string(selected), generation: generation}
		plans.short = schemaVersion >= mirrorSearchTailVersion
	}
	page, err = gateway.scanMirrorSearch(ctx, tx, prepared, scope, plans, page, previousGap)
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
// that order for a mailbox lookup and a sort. A scope across accounts
// filters every membership; it serves the exact count, while its rows are
// ordered by one part per account. Given hits, the plan starts from the
// candidate memberships of mirrorSearchHitCandidates and
// mirrorSearchStaleCandidates and sorts them.
func newMirrorSearchPlan(prepared mail.PreparedQuery, boxes string, single *LinuxMirrorMailbox, account string, hits *mirrorSearchHits) mirrorSearchPlan {
	query := prepared.Query
	plan := mirrorSearchPlan{headerSQL: "1"}
	plan.from = ` FROM mirror_mailboxes b
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity`
	switch {
	case hits != nil:
		candidates := mirrorSearchStaleCandidates
		if hits.documents != "" {
			candidates = mirrorSearchHitCandidates(hits.documents) + candidates
			plan.args = append(slices.Clone(hits.documentArgs), hits.accounts)
		}
		plan.from = ` FROM (` + candidates + `) c CROSS JOIN mirror_memberships m ON m.rowid = c.candidate
CROSS JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity`
		plan.args = append(plan.args, hits.accounts, hits.generation, hits.accounts, hits.generation)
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
	case hits != nil:
		where = append(where, "b.id IN (SELECT value FROM json_each(?))")
		plan.args = append(plan.args, boxes)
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
	if prepared.Cursor != nil {
		after, args := mirrorSearchAfter(*prepared.Cursor)
		where = append(where, after)
		plan.args = append(plan.args, args...)
	}
	plan.where = " WHERE " + strings.Join(where, " AND ")
	return plan
}

// mirrorSearchAfter keeps the memberships behind the cursor's position in
// the order of a date walk, dates descending and missing dates last.
func mirrorSearchAfter(cursor mail.SearchCursor) (string, []any) {
	operator := "<"
	if cursor.Inclusive {
		operator = "<="
	}
	if cursor.ReceivedAtNull {
		return "m.internal_date IS NULL AND m.rowid " + operator + " ?", []any{cursor.RowID}
	}
	return "((m.internal_date, m.rowid) " + operator + " (?, ?) OR m.internal_date IS NULL)", []any{cursor.ReceivedAt, cursor.RowID}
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
	eligible := mirrorSearchFTSTerms(terms)
	if len(eligible) == 0 {
		return ""
	}
	quoted := make([]string, len(eligible))
	for index, term := range eligible {
		quoted[index] = `"` + strings.ReplaceAll(term, `"`, `""`) + `"`
	}
	return strings.Join(quoted, " AND ")
}

// mirrorSearchFTSTerms returns the terms of the MATCH expression.
func mirrorSearchFTSTerms(terms []string) []string {
	var longest string
	var eligible []string
	for _, term := range terms {
		if utf8.RuneCountInString(term) < 3 || strings.ContainsRune(term, 0) {
			continue
		}
		if len(term) > len(longest) {
			longest = term
		}
		if len(eligible) < mirrorSearchFTSTermLimit {
			eligible = append(eligible, term)
		}
	}
	// Keep the most selective length candidate from the previous path even
	// when a long query contains more terms than the bounded MATCH expression.
	if len(eligible) > 0 && !slices.Contains(eligible, longest) {
		eligible[len(eligible)-1] = longest
	}
	return eligible
}

func (gateway *LinuxReadGateway) scanMirrorSearch(ctx context.Context, tx *sql.Tx, prepared mail.PreparedQuery,
	scope map[int64]LinuxMirrorMailbox, plans mirrorSearchPlans, page mail.SearchPage, previousGap bool) (_ mail.SearchPage, resultErr error) {
	query := prepared.Query
	sourceScan := requiresSourceScan(query)
	terms := normalizedSearchTerms(query.Text)
	count := 0
	if query.ExactCount {
		args := append(append([]any{}, plans.count.args...), query.MaxMessages+1)
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT 1"+plans.count.from+plans.count.where+" LIMIT ?)", args...).Scan(&count); err != nil {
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
	parts := plans.parts
	var filter string
	var filterArgs []any
	joins := ""
	// preselected marks a page whose candidates an index narrowed, so its
	// candidate count is a lower bound.
	preselected := false
	var newest *mirrorSearchNewest
	if sourceScan {
		qualifiedID := "CASE WHEN " + mirrorSearchQualified + " THEN d.id ELSE 0 END"
		columns += `, COALESCE(s.sha256, ''), COALESCE(s.file_stamp, ''), COALESCE(s.octet_length, 0), COALESCE(s.health, ''),
` + qualifiedID + `, COALESCE(d.attachment_count, 0), COALESCE(d.body_start, 0)`
		if len(terms) == 0 {
			columns += `, ''`
		} else {
			columns += `, COALESCE((SELECT original FROM mirror_search_documents WHERE id = ` + qualifiedID + `), '')`
		}
		joins = mirrorSearchSourceJoins
		accounts := ""
		if plans.hits != nil {
			accounts = plans.hits.accounts
		}
		documents, documentArgs, err := mirrorSearchDocuments(ctx, tx, terms, plans.short, accounts, gateway.searchLongLimit, gateway.searchShortLimit)
		if err != nil {
			return page, classifyMirrorError(err)
		}
		if documents != "" {
			filter, filterArgs = mirrorSearchDocumentFilter(documents), documentArgs
			page.Coverage.Backend = "linux_fts5"
			preselected = true
		}
		if plans.hits != nil && documents != "" {
			hits := *plans.hits
			hits.documents, hits.documentArgs = documents, documentArgs
			start, frequent, err := mirrorSearchHitStart(ctx, tx, hits, gateway.searchHitLimit, gateway.searchStaleLimit)
			if err != nil {
				return page, classifyMirrorError(err)
			}
			if frequent && documents == mirrorSearchFTSDocuments && min(gateway.searchNewestMessages, gateway.searchNewestBytes) > 0 {
				newest = &mirrorSearchNewest{terms: mirrorSearchFTSTerms(terms), messages: gateway.searchNewestMessages, bytes: gateway.searchNewestBytes}
			}
			if start {
				parts = []mirrorSearchPlan{newMirrorSearchPlan(prepared, hits.boxes, nil, "", &hits)}
				filter, filterArgs = "", nil
				preselected = true
			}
		}
		// Short terms alone, all too frequent to filter from the first row.
		if documents == "" && plans.short && len(mirrorSearchShortTerms(terms)) > 0 && min(gateway.searchNewestMessages, gateway.searchNewestBytes) > 0 {
			newest = &mirrorSearchNewest{messages: gateway.searchNewestMessages, bytes: gateway.searchNewestBytes}
		}
	}
	maximum := query.Limit
	if sourceScan {
		maximum = query.MaxMessages
	}
	walk := mirrorSearchWalk{query: query, scope: scope, terms: terms, sourceScan: sourceScan, maximum: maximum, page: page}
	if newest != nil {
		keys, args := mirrorSearchKeys(parts, joins, "", nil, newest.messages)
		if err := gateway.readMirrorSearchRows(ctx, tx, mirrorSearchStatement(columns, keys, joins), args, &walk, newest); err != nil {
			return walk.page, err
		}
		var shortTerms []string
		if plans.short {
			shortTerms = mirrorSearchShortTerms(terms)
		}
		unfinished := func() bool {
			return len(shortTerms) > 0 && newest.reachedBound() && !walk.more && !walk.full()
		}
		if unfinished() && newest.fillsSoon(len(walk.page.Messages), query.Limit) {
			after, afterArgs := mirrorSearchAfter(newest.last)
			newest = &mirrorSearchNewest{terms: newest.terms, messages: mirrorSearchFurtherFactor * newest.messages,
				bytes: mirrorSearchFurtherFactor * newest.bytes, last: newest.last}
			keys, args := mirrorSearchKeys(parts, joins, " AND "+after, afterArgs, newest.messages)
			if err := gateway.readMirrorSearchRows(ctx, tx, mirrorSearchStatement(columns, keys, joins), args, &walk, newest); err != nil {
				return walk.page, err
			}
		}
		if unfinished() {
			// Reading the newest messages was not enough, so more occurrences
			// of the short terms are worth reading.
			queries, queryArgs, err := mirrorSearchRareShortTerms(ctx, tx, shortTerms, plans.hits.accounts, gateway.searchShortSharedLimit/len(shortTerms))
			if err != nil {
				return walk.page, classifyMirrorError(err)
			}
			if len(queries) > 0 {
				documents, documentArgs, err := mirrorSearchIntersection(ctx, tx, queries, queryArgs)
				if err != nil {
					return walk.page, classifyMirrorError(err)
				}
				hits := *plans.hits
				hits.documents, hits.documentArgs = documents, documentArgs
				start, _, err := mirrorSearchHitStart(ctx, tx, hits, gateway.searchHitLimit, gateway.searchStaleLimit)
				if err != nil {
					return walk.page, classifyMirrorError(err)
				}
				// The few candidates of a start need no filter; a date walk
				// keeps the one of the longer terms, so it never reads more
				// texts than without the short terms.
				if start {
					parts = []mirrorSearchPlan{newMirrorSearchPlan(prepared, hits.boxes, nil, "", &hits)}
					filter, filterArgs = "", nil
				} else {
					filter, filterArgs = filter+mirrorSearchDocumentFilter(documents), append(slices.Clone(filterArgs), documentArgs...)
				}
				walk.page.Coverage.Backend = "linux_fts5"
				preselected = true
			}
		}
		after, afterArgs := mirrorSearchAfter(newest.last)
		filter, filterArgs = filter+" AND "+after, append(slices.Clone(filterArgs), afterArgs...)
	}
	if newest == nil || newest.reachedBound() && !walk.more {
		keys, args := mirrorSearchKeys(parts, joins, filter, filterArgs, maximum+1-walk.processed)
		if err := gateway.readMirrorSearchRows(ctx, tx, mirrorSearchStatement(columns, keys, joins), args, &walk, nil); err != nil {
			return walk.page, err
		}
	}
	page = walk.page
	page.Coverage.CandidateMessages, page.Coverage.CandidateMessagesExact = walk.visited, !walk.more && !preselected
	if query.ExactCount {
		page.Coverage.CandidateMessages, page.Coverage.CandidateMessagesExact = count, true
	}
	page.Coverage.Complete = page.Coverage.SourcesComplete && !previousGap && (!sourceScan || !walk.more)
	if walk.more {
		if previousGap || !page.Coverage.SourcesComplete {
			prepared.IndexRevision += ".partial"
		}
		var err error
		if walk.inclusive {
			page.NextCursor, err = searchCursorForInclusive(walk.last, prepared.Fingerprint, gateway.identity.StoreID, prepared.IndexRevision)
		} else {
			page.NextCursor, err = searchCursorFor(walk.last, prepared.Fingerprint, gateway.identity.StoreID, prepared.IndexRevision)
		}
		return page, err
	}
	return page, nil
}

// mirrorSearchNewestMessages and mirrorSearchNewestBytes bound the messages
// and the indexed text the first stage of a date walk reads.
const (
	mirrorSearchNewestMessages = 256
	mirrorSearchNewestBytes    = 1 << 20
)

// A search with short terms reads further before it looks for a document
// filter when its matches so far forecast a full page within
// mirrorSearchForecastFactor times the bounds of the first stage; it then
// reads at most mirrorSearchFurtherFactor times those bounds. At 20,000
// messages a term in 5 % of them fills a page of 20 in 18 ms that way and in
// 39 to 50 ms by narrowing first. If only the newest messages match, the
// longer walk costs 30 ms for nothing.
const (
	mirrorSearchForecastFactor = 2
	mirrorSearchFurtherFactor  = 3
)

// mirrorSearchNewest is the first stage of a date walk for terms so frequent
// that reading all their index hits costs more than filling a page from the
// newest messages. It reads those without the document filter and skips the
// messages the filter drops, so the page and its counters stay the same. For
// short terms without a filter it only marks where to look for one. The
// messages read further form another such stage with larger bounds.
type mirrorSearchNewest struct {
	terms           []string // those of the filter's MATCH expression, if any
	messages, bytes int      // the bounds
	read, readBytes int
	last            mail.SearchCursor // the last message read, skipped or not
}

// skips records a message as read and reports whether the document filter
// drops it: it has a current index entry that lacks one of the terms.
func (newest *mirrorSearchNewest) skips(item messageRecord, documentID int64, text string) bool {
	newest.read++
	newest.readBytes += len(text)
	newest.last = mail.SearchCursor{ReceivedAt: item.DateReceived, ReceivedAtNull: item.DateReceivedNull, RowID: item.RowID}
	if documentID == 0 || len(newest.terms) == 0 {
		return false
	}
	found, _ := containsAllSearchTerms(text, newest.terms)
	return !found
}

// reachedBound reports whether older messages may follow.
func (newest *mirrorSearchNewest) reachedBound() bool {
	return newest.read >= newest.messages || newest.readBytes >= newest.bytes
}

// fillsSoon forecasts whether a page of limit with this many matches so far
// fills within mirrorSearchForecastFactor times the bounds when the matches
// continue as densely as in the messages read.
func (newest *mirrorSearchNewest) fillsSoon(matches, limit int) bool {
	missing, forecast := limit-matches, mirrorSearchForecastFactor*matches
	return missing*newest.read <= forecast*newest.messages && missing*newest.readBytes <= forecast*newest.bytes
}

// mirrorSearchWalk is the state of a search over the stages of its walk.
type mirrorSearchWalk struct {
	query      mail.Query
	scope      map[int64]LinuxMirrorMailbox
	terms      []string
	sourceScan bool
	maximum    int

	page               mail.SearchPage
	last               messageRecord
	processed, visited int
	more, inclusive    bool
}

// full reports whether the next candidate only continues the search.
func (walk *mirrorSearchWalk) full() bool {
	return walk.processed == walk.maximum || len(walk.page.Messages) == walk.query.Limit
}

// readMirrorSearchRows reads the ordered rows of statement into the walk
// until its page is full and another candidate follows, a budget ends it, the
// bounds of newest are reached or no row is left. The statement sorts only
// the membership keys and reads each row and its text while the page consumes
// it: the ordered keys drive the outer loop, so a full page leaves later rows
// and texts unread.
func (gateway *LinuxReadGateway) readMirrorSearchRows(ctx context.Context, tx *sql.Tx, statement string, args []any,
	walk *mirrorSearchWalk, newest *mirrorSearchNewest) (resultErr error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	query, page := walk.query, &walk.page
	for (newest == nil || newest.readBytes < newest.bytes) && rows.Next() {
		var item messageRecord
		var headerState int
		extra := []any{&item.RowID, &headerState}
		var source mirrorSearchSource
		var health string
		var documentID int64
		var indexed mirrorSearchDocument
		if walk.sourceScan {
			extra = append(extra, &source.hash, &source.stamp, &source.octets, &health, &documentID, &indexed.attachments, &indexed.bodyStart, &indexed.text)
		}
		member, err := readMirrorRow(rows, extra...)
		item.DateReceivedNull = member.Header.InternalDate == nil
		if !item.DateReceivedNull {
			item.DateReceived = *member.Header.InternalDate
		}
		if newest != nil && newest.skips(item, documentID, indexed.text) {
			continue
		}
		// The candidate after a full page only shows that one follows, so an
		// error reading it does not fail the page.
		walk.visited++
		if walk.full() {
			walk.more = true
			break
		}
		if err != nil {
			return classifyMirrorError(err)
		}
		match, snippet := headerState == 1, ""
		if headerState != 1 {
			page.Coverage.SourcesComplete = false
		} else if walk.sourceScan {
			source.account = member.Key.AccountID
			if documentID > 0 && len(walk.terms) > 0 && !validSearchBodyStart(indexed.text, indexed.bodyStart) {
				documentID = 0
			}
			if documentID == 0 && health == "verified" {
				needed, err := gateway.searchSourceBytes(ctx, source)
				if err != nil {
					page.Coverage.SourcesComplete, page.Coverage.Complete, page.Coverage.CandidateMessagesExact = false, false, false
					page.Coverage.CandidateMessages = walk.visited
					return err
				}
				if needed > query.MaxBytes-page.Coverage.ScannedBytes-page.Coverage.VerifiedBytes {
					if walk.processed == 0 {
						required, ok := roundSearchBudgetBytes(needed)
						if !ok {
							return operationError("search_budget_too_small", "required search byte budget cannot be represented")
						}
						return &searchBudgetTooSmallError{requiredBytes: required, maximumBytes: query.MaxBytes}
					}
					walk.last, walk.more, walk.inclusive = item, true, true
					break
				}
			}
			scan, err := gateway.scanMirrorSearchSource(ctx, query, walk.terms, source, health, documentID, indexed)
			if err != nil {
				page.Coverage.ScannedBytes += scan.bytes
				page.Coverage.SourcesComplete, page.Coverage.Complete, page.Coverage.CandidateMessagesExact = false, false, false
				page.Coverage.CandidateMessages = walk.visited
				return err
			}
			mergeSearchCoverage(&page.Coverage, scan)
			match, snippet = scan.match, scan.snippet
			if scan.contentWhole {
				member.AttachmentCount = &scan.attachments
			}
		}
		walk.processed++
		walk.last = item
		if match {
			summary, err := gateway.memberSummary(walk.scope[member.Key.MailboxID], member)
			if err != nil {
				return err
			}
			page.Messages = append(page.Messages, mail.SearchMessage{Summary: summary, Snippet: snippet})
		}
	}
	return classifyMirrorError(rows.Err())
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
