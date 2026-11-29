//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"

	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
)

func TestLinuxMirrorSearchMatchesEnvelopeCorpus(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	other := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	for index, message := range searchCorpus() {
		commitMirrorSearchFixture(t, store, box, uint32(index+1), message, true)
	}
	if err := store.CommitInventory(t.Context(), other, nil, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if indexed, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil || indexed != 4 {
		t.Fatalf("indexed %d documents: %v", indexed, err)
	}
	runCanonicalSearchCorpus(t, reader)
	if binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY"); binary != "" {
		t.Run("native CLI", func(t *testing.T) {
			runCanonicalSearchCorpus(t, mirrorSearchCorpusCLI(binary))
		})
	}
	page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "oob", ExactCount: true})
	if page.Coverage.Backend != "linux_fts5" || page.Coverage.ScannedBytes != 0 || page.Coverage.ScannedMessages != 3 {
		t.Fatalf("trigram path missed bounded stored evidence: %+v", page.Coverage)
	}
	yes := true
	page = runMirrorFixtureSearch(t, reader, mail.Query{HasAttachment: &yes})
	if page.Coverage.CatalogProvenMessages != 4 || page.Coverage.ScannedBytes != 0 || page.Coverage.ScannedMessages != 0 {
		t.Fatalf("attachment-only query reopened a proven source: %+v", page.Coverage)
	}
	rows, err := store.database.QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT rowid FROM mirror_search_fts WHERE mirror_search_fts MATCH ?`, `"oob"`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Error(err)
		}
	}()
	var usesMatchIndex bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		usesMatchIndex = usesMatchIndex || strings.Contains(detail, "VIRTUAL TABLE INDEX 0:M")
	}
	if err := rows.Err(); err != nil || !usesMatchIndex {
		t.Fatalf("SQLite did not seek the MATCH index: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	commitMirrorSearchFixture(t, store, other, 1, searchCorpus()[0], true)
	page = runMirrorFixtureSearch(t, reader, mail.Query{Text: "istanbul"})
	if len(page.Messages) != 2 || page.Messages[0].Summary.Ref == page.Messages[1].Summary.Ref {
		t.Fatalf("independent deliveries with identical Message-ID and bytes were conflated: %+v", page)
	}
	if indexed, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil || indexed != 1 {
		t.Fatalf("a new delivery did not join its retained document: %d, %v", indexed, err)
	}
}

func TestLinuxMirrorSearchRecoversIncompleteAndStaleEvidence(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	query := mail.Query{Text: "foobar", MailboxRef: "inbox", Limit: 1, MaxMessages: 1}
	latest := int64(50)
	missing := searchCorpusMessage{subject: "Missing", received: &latest, content: "\r\nfoobar gone\r\n"}
	commitMirrorSearchFixture(t, store, box, 1, searchCorpus()[0], true)
	commitMirrorSearchFixture(t, store, box, 2, missing, false)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil {
		t.Fatal(err)
	}
	first := runMirrorFixtureSearch(t, reader, query)
	if len(first.Messages) != 0 || first.NextCursor == "" || first.Coverage.SourcesComplete || first.Coverage.MissingSources != 1 {
		t.Fatalf("missing first candidate did not record incomplete paged coverage: %+v", first)
	}
	query.Cursor = first.NextCursor
	last := runMirrorFixtureSearch(t, reader, query)
	if len(last.Messages) != 1 || last.NextCursor != "" || !last.Coverage.SourcesComplete || last.Coverage.Complete {
		t.Fatalf("a clean final page erased earlier source loss: %+v", last)
	}
	wrong := query
	wrong.Text = "different"
	_, err = mail.PrepareQuery(wrong)
	requireMirrorReadCode(t, err, "invalid_cursor")
	if _, err := store.database.ExecContext(t.Context(), `UPDATE mirror_memberships SET flags = '["\\Seen"]' WHERE uid = 1`); err != nil {
		t.Fatal(err)
	}
	prepared, err := mail.PrepareQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), prepared)
	requireMirrorReadCode(t, err, "search_cursor_stale")

	if _, err := store.database.ExecContext(t.Context(), `DELETE FROM mirror_search_fts`); err != nil {
		t.Fatal(err)
	}
	retry := mail.Query{Text: "istanbul", MailboxRef: "inbox", MaxBytes: 1}
	// A query scoped to the epoch-zero message cannot hide a missing posting.
	retry.After, retry.Before = "1970-01-01T00:00:00Z", "1970-01-01T00:00:01Z"
	prepared, err = mail.PrepareQuery(retry)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), prepared)
	var budget *searchBudgetTooSmallError
	if !errors.As(err, &budget) || budget.requiredBytes != 1<<20 {
		t.Fatalf("missing posting did not surface recoverable byte boundary: %v", err)
	}
	retry.MaxBytes = budget.requiredBytes
	fallback := runMirrorFixtureSearch(t, reader, retry)
	if len(fallback.Messages) != 1 || !fallback.Coverage.Complete || fallback.Coverage.ScannedBytes == 0 {
		t.Fatalf("missing posting skipped a matching raw source: %+v", fallback)
	}
	if _, err := store.database.ExecContext(t.Context(), `UPDATE mirror_identity SET index_generation = index_generation + 1, search_revision = search_revision + 1`); err != nil {
		t.Fatal(err)
	}
	invalidated := runMirrorFixtureSearch(t, reader, retry)
	if len(invalidated.Messages) != 1 || invalidated.Coverage.ScannedBytes != fallback.Coverage.ScannedBytes {
		t.Fatalf("an interrupted generation published stale-complete evidence: %+v", invalidated)
	}
	if count, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, true); err != nil || count != 1 {
		t.Fatalf("rebuild did not recover retained mail: indexed=%d, err=%v", count, err)
	}
	indexed := runMirrorFixtureSearch(t, reader, retry)
	if len(indexed.Messages) != 1 || !indexed.Coverage.Complete || indexed.Coverage.ScannedBytes != 0 {
		t.Fatalf("rebuilt evidence differs from the bounded fallback: %+v", indexed)
	}
	// Inject a failure immediately after writing the canonical row. The row,
	// posting and membership marker must all roll back together.
	expectedFailure := errors.New("index publication interrupted")
	err = store.write(t.Context(), func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE mirror_search_documents SET original = 'trial', body_start = 0`); err != nil {
			return err
		}
		return expectedFailure
	})
	if !errors.Is(err, expectedFailure) || len(runMirrorFixtureSearch(t, reader, retry).Messages) != 1 {
		t.Fatalf("index write escaped a rolled-back transaction: %v", err)
	}
}

func TestLinuxMirrorSearchReadsBeyondStoredPrefixWithinBudget(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	message := searchCorpusMessage{subject: "Large MIME fixture", content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		strings.Repeat(strings.Repeat("pad ", 100)+"\r\n", mirrorSearchTextLimit/400+6) + "lastsegmentwitness\r\n"}
	commitMirrorSearchFixture(t, store, box, 1, message, true)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if count, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil || count != 0 {
		t.Fatalf("large source was incorrectly certified as fully indexed: indexed=%d, %v", count, err)
	}
	var size int
	var state string
	if err := store.database.QueryRowContext(t.Context(), `SELECT length(CAST(original AS BLOB)), state FROM mirror_search_documents`).Scan(&size, &state); err != nil || size != mirrorSearchTextLimit || state != "partial" {
		t.Fatalf("stored prefix has incorrect boundary or coverage: %d %q, %v", size, state, err)
	}
	page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "lastsegmentwitness", MailboxRef: "inbox"})
	if len(page.Messages) != 1 || !page.Coverage.Complete || page.Coverage.ScannedBytes != int64(len(searchCorpusRFC(message))) {
		t.Fatalf("prefix suppressed a later source match: %+v", page)
	}
}

func TestLinuxMirrorSearchPaginationRetainsPhysicalDeliveries(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	message := searchCorpus()[0]
	const deliveries = 201
	for uid := range uint32(deliveries) {
		commitMirrorSearchFixture(t, store, box, uid+1, message, true)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if count, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil || count != 1 {
		t.Fatalf("duplicate original did not share one derived document: %d, %v", count, err)
	}
	want := make([]uint32, deliveries)
	for index := range want {
		want[index] = uint32(deliveries - index)
	}
	for _, limit := range []int{1, 20, 200} {
		query := mail.Query{Text: "oob", MailboxRef: "inbox", Limit: limit}
		var actual []uint32
		for attempt := 0; attempt <= deliveries; attempt++ {
			page := runMirrorFixtureSearch(t, reader, query)
			if !page.Coverage.SourcesComplete || page.Coverage.ScannedBytes != 0 || len(page.Messages) > limit {
				t.Fatalf("limit %d: unbounded or inconclusive page %+v", limit, page.Coverage)
			}
			for _, match := range page.Messages {
				actual = append(actual, readFixtureUIDs(t, []mail.MessageSummary{match.Summary})...)
			}
			if page.NextCursor == "" {
				if !page.Coverage.Complete {
					t.Fatalf("limit %d: complete final page lost proof: %+v", limit, page.Coverage)
				}
				break
			}
			query.Cursor = page.NextCursor
		}
		if !slices.Equal(actual, want) {
			t.Fatalf("limit %d: equal-date UID order or identity changed: %v", limit, actual)
		}
	}
}

func TestLinuxMirrorSearchQualifiesMalformedRecipientCoverage(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	message := searchCorpus()[0]
	message.content = "Bcc: Broken <malformed@@example.invalid>\r\n" + message.content
	commitMirrorSearchFixture(t, store, box, 1, message, true)
	page := runMirrorFixtureSearch(t, reader, mail.Query{Recipient: "malformed", MailboxRef: "inbox"})
	if len(page.Messages) != 0 || page.Coverage.SourcesComplete || page.Coverage.Complete {
		t.Fatalf("malformed Bcc certified an exhaustive negative: %+v", page)
	}
	page = runMirrorFixtureSearch(t, reader, mail.Query{Recipient: "christopher", MailboxRef: "inbox"})
	if len(page.Messages) != 1 || !page.Coverage.SourcesComplete || !page.Coverage.Complete {
		t.Fatalf("malformed Bcc invalidated a conclusive To match: %+v", page)
	}
}

func TestLinuxMirrorSearchKeepsUnknownMetadataAcrossPages(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for index, witness := range []struct {
		from    string
		subject string
		partial bool
	}{
		{"", "Wanted", true},
		{`"Alice" <"local with space"@example.invalid>`, "Wanted", false},
		{"Broken <sender@@example.invalid>", "Wanted", false},
		{"Alice <alice@example.invalid>", "Wanted", false},
		{"Broken <other@@example.invalid>", "Unrelated", false},
	} {
		uid := index + 1
		received := int64(uid)
		messageID := fmt.Sprintf("<witness-%d@example.invalid>", uid)
		var from string
		if witness.from != "" {
			from = "From: " + witness.from + "\r\n"
		}
		header := LinuxMirrorHeader{UID: uint32(uid), MessageID: messageID, InternalDate: &received, HeaderPartial: witness.partial,
			Headers: []byte(fmt.Sprintf("%sSubject: %s\r\nMessage-ID: %s\r\n\r\n", from, witness.subject, messageID))}
		if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{header}, &LinuxMirrorInventory{Complete: true}); err != nil {
			t.Fatal(err)
		}
	}
	query := mail.Query{Sender: "alice", Subject: "wanted", MailboxRef: "inbox", ExactCount: true, Limit: 1}
	first := runMirrorFixtureSearch(t, reader, query)
	if first.NextCursor == "" || len(first.Messages) != 1 || first.Messages[0].Summary.MessageID != "<witness-4@example.invalid>" ||
		first.Coverage.CandidateMessages != 4 || !first.Coverage.CandidateMessagesExact || !first.Coverage.SourcesComplete {
		t.Fatalf("known negative or unknown metadata distorted the first page: %+v", first)
	}
	query.Cursor, query.Limit = first.NextCursor, 2
	second := runMirrorFixtureSearch(t, reader, query)
	if second.NextCursor == "" || len(second.Messages) != 1 || second.Messages[0].Summary.MessageID != "<witness-2@example.invalid>" ||
		second.Coverage.SourcesComplete || second.Coverage.Complete {
		t.Fatalf("continuation lost an eligible hit or certified uncertain headers: %+v", second)
	}
	// Metadata pages bound classified candidates, including unknown rows.
	query.Cursor, query.Limit = second.NextCursor, 1
	last := runMirrorFixtureSearch(t, reader, query)
	if last.NextCursor != "" || len(last.Messages) != 0 || last.Coverage.SourcesComplete || last.Coverage.Complete {
		t.Fatalf("terminal page lost the final partial header or repeated a hit: %+v", last)
	}
	quoted := runMirrorFixtureSearch(t, reader, mail.Query{Sender: "local with space@example.invalid", MailboxRef: "inbox"})
	if len(quoted.Messages) != 1 || quoted.Messages[0].Summary.MessageID != "<witness-2@example.invalid>" {
		t.Fatalf("quoted sender no longer matches its decoded mailbox identity: %+v", quoted)
	}
}

func TestLinuxMirrorSearchIndexReportsBoundedPendingWork(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	const total = mirrorSearchBatch + 2
	for uid := uint32(1); uid <= total; uid++ {
		message := searchCorpus()[0]
		message.subject = fmt.Sprintf("Match-%d", uid)
		commitMirrorSearchFixture(t, store, box, uid, message, true)
	}
	var missingUID uint32
	var digest string
	if err := store.database.QueryRowContext(ctx, "SELECT uid, source_hash FROM mirror_memberships ORDER BY source_hash LIMIT 1").Scan(&missingUID, &digest); err != nil {
		t.Fatal(err)
	}
	blob := filepath.Join(store.directory, "objects", profile.ID, digest[:2], digest)
	retained := filepath.Join(t.TempDir(), "original")
	if err := os.Rename(blob, retained); err != nil {
		t.Fatal(err)
	}
	pass := func(want int, wantPending bool) {
		t.Helper()
		if binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY"); binary != "" {
			output, err := exec.CommandContext(ctx, binary, "sync", "--index-only", "--json").CombinedOutput()
			if err != nil {
				t.Fatalf("index-only command failed: %s, %v", output, err)
			}
			var response struct {
				OK   bool `json:"ok"`
				Data struct {
					Result mail.SyncResult `json:"sync_result"`
				} `json:"data"`
			}
			if err := json.Unmarshal(output, &response); err != nil || !response.OK || len(response.Data.Result.Linux) != 1 {
				t.Fatalf("invalid index-only response: %s, %v", output, err)
			}
			report := response.Data.Result.Linux[0]
			wantGap := ""
			if wantPending {
				wantGap = "index_pending"
			}
			if report.IndexedDocuments == nil || *report.IndexedDocuments != want || report.Gap != wantGap {
				t.Fatalf("incorrect index-only evidence: %s", output)
			}
			return
		}
		indexed, pending, err := store.RefreshSearchIndex(ctx, paths, profile, false)
		if err != nil || indexed != want || pending != wantPending {
			t.Fatalf("index batch complete=%d, pending=%t, error=%v", indexed, pending, err)
		}
	}
	pass(mirrorSearchBatch-1, true)
	pass(2, false)
	page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "foobar 993", MailboxRef: "inbox", Limit: total})
	if len(page.Messages) != total-1 || page.Coverage.Complete || page.Coverage.MissingSources != 1 {
		t.Fatalf("unavailable source was reported as an exhaustive search: %+v", page.Coverage)
	}
	raw, err := os.ReadFile(retained)
	if err != nil {
		t.Fatal(err)
	}
	if recovered, err := store.CommitSource(ctx, mirrorFixtureKey(box, missingUID), box.Revision, bytes.NewReader(raw), int64(len(raw)), 0); err != nil || recovered != digest {
		t.Fatalf("recovery did not reverify the exact digest: %s, %v", recovered, err)
	}
	pass(1, false)
	pass(0, false)
	page = runMirrorFixtureSearch(t, reader, mail.Query{Text: "foobar 993", MailboxRef: "inbox", Limit: total})
	if len(page.Messages) != total || !page.Coverage.Complete || page.Coverage.ScannedBytes != 0 {
		t.Fatalf("recovered source did not rejoin complete indexed search: %+v", page.Coverage)
	}
}

func TestLinuxMirrorSearchSQLWork(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	if err := store.CommitInventory(ctx, mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72),
		nil, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	for index, message := range searchCorpus() {
		commitMirrorSearchFixture(t, store, box, uint32(index+1), message, true)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RefreshSearchIndex(ctx, paths, profile, false); err != nil {
		t.Fatal(err)
	}
	query, err := mail.PrepareQuery(mail.Query{Text: "oob 993", ExactCount: true})
	if err != nil {
		t.Fatal(err)
	}
	searchers := []mail.Searcher{reader}
	if binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY"); binary != "" {
		searchers = append(searchers, mirrorSearchCorpusCLI(binary))
	}
	for _, searcher := range searchers {
		page, err := searcher.SearchMessages(ctx, query)
		if err != nil || len(page.Messages) != 1 || page.Messages[0].Summary.Subject != "Alpha" ||
			page.Coverage.CandidateMessages != 4 || !page.Coverage.Complete || page.Coverage.ScannedBytes != 0 || page.Coverage.ScannedMessages != 1 {
			t.Fatalf("indexed conjunction diverged from the corpus: %+v, %v", page, err)
		}
		t.Logf("AND candidate body inspections=%d backend=%s", page.Coverage.ScannedMessages, page.Coverage.Backend)
	}
	connection, err := store.database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := connection.Close(); err != nil {
			t.Error(err)
		}
	})
	headerParses := 0
	if err := connection.Raw(func(driver any) error {
		return driver.(*sqlite3.SQLiteConn).RegisterFunc(mirrorSearchHeadersSQL,
			func(raw []byte, partial bool, sender, recipient, subject string) int {
				headerParses++
				return filterMirrorSearchHeaders(raw, partial, sender, recipient, subject)
			}, true)
	}); err != nil {
		t.Fatal(err)
	}
	scope := fmt.Sprintf("[%d]", box.ID)
	prepared, err := mail.PrepareQuery(mail.Query{Sender: "alice", Recipient: "christopher"})
	if err != nil {
		t.Fatal(err)
	}
	plan := newMirrorSearchPlan(prepared, scope)
	rows, err := connection.QueryContext(ctx, "SELECT m.uid, "+plan.headerSQL+plan.from+plan.where+
		" ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?", append(append([]any{}, plan.args...), 21)...)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for rows.Next() {
		var uid, headerState int
		if err := rows.Scan(&uid, &headerState); err != nil || uid < 1 || headerState != 1 {
			t.Fatalf("incorrect metadata evidence: uid=%d, state=%d, error=%v", uid, headerState, errors.Join(err, rows.Close()))
		}
		total++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil || total != 4 || headerParses != total {
		t.Fatalf("metadata results=%d, header parses=%d, error=%v", total, headerParses, err)
	}
	t.Logf("header predicate calls=%d rows=%d", headerParses, total)
	yes, no := true, false
	prepared.Query.Read, prepared.Query.Flagged = &yes, &no
	plan = newMirrorSearchPlan(prepared, scope)
	rows, err = connection.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT m.uid, "+plan.headerSQL+plan.from+plan.where+
		" ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?", append(append([]any{}, plan.args...), 21)...)
	if err != nil {
		t.Fatal(err)
	}
	var flagVisits int
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(errors.Join(err, rows.Close()))
		}
		if strings.Contains(detail, "SCAN f VIRTUAL TABLE") {
			flagVisits++
		}
		t.Log(detail)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if flagVisits != 1 {
		t.Fatalf("combined flags query used %d JSON traversals", flagVisits)
	}
	t.Logf("flag JSON virtual table traversals=%d", flagVisits)
}

func commitMirrorSearchFixture(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, uid uint32, message searchCorpusMessage, materialize bool) {
	t.Helper()
	raw := []byte(searchCorpusRFC(message))
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	if end < 0 {
		t.Fatal("invalid fixture RFC framing")
	}
	header := LinuxMirrorHeader{UID: uid, InternalDate: message.received, Headers: raw[:end+4],
		MessageID: "<" + message.subject + "@example.invalid>"}
	if message.read {
		header.Flags = append(header.Flags, "\\Seen")
	}
	if message.flagged {
		header.Flags = append(header.Flags, "\\Flagged")
	}
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{header}, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	if materialize {
		if _, err := store.CommitSource(t.Context(), mirrorFixtureKey(box, uid), box.Revision, bytes.NewReader(raw), int64(len(raw)), 0); err != nil {
			t.Fatal(err)
		}
	}
}

func runMirrorFixtureSearch(t *testing.T, reader *LinuxReadGateway, query mail.Query) mail.SearchPage {
	t.Helper()
	prepared, err := mail.PrepareQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.SearchMessages(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

type mirrorSearchCorpusCLI string

func (binary mirrorSearchCorpusCLI) SearchMessages(ctx context.Context, prepared mail.PreparedQuery) (mail.SearchPage, error) {
	query := prepared.Query
	args := []string{"messages", "search", "--limit", strconv.Itoa(query.Limit), "--exact-count", "--fields", "all", "--json"}
	for _, field := range []struct{ flag, value string }{
		{"--query", query.Text}, {"--sender", query.Sender}, {"--recipient", query.Recipient}, {"--subject", query.Subject},
		{"--after", query.After}, {"--before", query.Before}, {"--cursor", query.Cursor},
	} {
		if field.value != "" {
			args = append(args, field.flag, field.value)
		}
	}
	for _, field := range []struct {
		flag  string
		value *bool
	}{{"--read", query.Read}, {"--flagged", query.Flagged}, {"--attachment", query.HasAttachment}} {
		if field.value != nil {
			args = append(args, field.flag, strconv.FormatBool(*field.value))
		}
	}
	out, err := exec.CommandContext(ctx, string(binary), args...).CombinedOutput()
	if err != nil {
		return mail.SearchPage{}, fmt.Errorf("native search fixture: %w: %s", err, out)
	}
	var response struct {
		OK   bool `json:"ok"`
		Data struct {
			Page mail.SearchPage `json:"page"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return mail.SearchPage{}, err
	}
	if !response.OK {
		return mail.SearchPage{}, fmt.Errorf("native search rejected fixture: %s", out)
	}
	return response.Data.Page, nil
}
