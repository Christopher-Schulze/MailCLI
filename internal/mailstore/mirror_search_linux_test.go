//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func TestLinuxMirrorDiagnosticIntegrityAndAccess(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	ctx := t.Context()
	file := filepath.Join(store.directory, mirrorDatabaseName)
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	_, err := store.LocalDiagnostics(ctx, nil)
	var problem *mirrorDiagnosticFailure
	if !errors.As(err, &problem) || !strings.Contains(problem.DiagnosticDetail(), "permissions") {
		t.Fatalf("unsafe mode: %v", err)
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.ExecContext(ctx, "PRAGMA ignore_check_constraints=ON; UPDATE mirror_accounts SET source_bytes=-1; PRAGMA ignore_check_constraints=OFF;"); err != nil {
		t.Fatal(err)
	}
	_, err = store.LocalDiagnostics(ctx, nil)
	if !errors.As(err, &problem) || !errors.Is(err, errMirrorIntegrity) || problem.phase != "SQLite quick_check" {
		t.Fatalf("corrupt data: %v", err)
	}
}

func TestLinuxMirrorDiagnosticPriority(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		ctxerr    error
		integrity bool
		hint      string
	}{
		{"corrupt plus deadline", errors.Join(context.DeadlineExceeded, sqlite3.Error{Code: sqlite3.ErrCorrupt}), context.DeadlineExceeded, true, "Preserve"},
		{"not a database", sqlite3.Error{Code: sqlite3.ErrNotADB}, nil, true, "Preserve"},
		{"interrupted", sqlite3.Error{Code: sqlite3.ErrInterrupt}, context.Canceled, false, "interrupted"},
		{"independent busy", sqlite3.Error{Code: sqlite3.ErrBusy}, nil, false, "busy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			e := mirrorDiagnosticError(ctx, "local mirror", tc.err)
			if e.ConfirmedIntegrityFailure() != tc.integrity || !strings.Contains(e.DiagnosticDetail(), tc.hint) || (tc.ctxerr != nil && !errors.Is(e, tc.ctxerr)) || (tc.ctxerr == nil && errors.Is(e, context.Canceled)) {
				t.Fatalf("%v %s", e, e.DiagnosticDetail())
			}
		})
	}
	e := mirrorDiagnosticError(t.Context(), "quick_check", sqlite3.Error{Code: sqlite3.ErrInterrupt})
	if !strings.Contains(e.DiagnosticDetail(), "interrupted") || mail.ContextErrorCode(e) != "" {
		t.Fatal(e)
	}
}
func TestLinuxMirrorIndexSpaceProgress(t *testing.T) {
	if !mirrorSpaceAvailable(unix.Statfs_t{Bsize: 4096, Bavail: ^uint64(0)}, 10, 1000) || mirrorSpaceAvailable(unix.Statfs_t{Bsize: 4096, Bavail: 1}, 4096, 1) || mirrorSpaceAvailable(unix.Statfs_t{Bsize: 4096, Bavail: 1}, ^uint64(0), 100) || mirrorSpaceAvailable(unix.Statfs_t{}, 0, 0) {
		t.Fatal("invalid block comparison")
	}
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupt-%t", interrupt), func(t *testing.T) {
			testLinuxMirrorSpaceProgress(t, interrupt)
		})
	}
}

func testLinuxMirrorSpaceProgress(t *testing.T, interrupt bool) {
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 7)
	msg := searchCorpus()[2]
	msg.content = strings.Replace(msg.content, "c2VjcmV0YmluYXJ5", strings.Repeat("QUJD", 128<<10), 1)
	for i := range 8 {
		msg.subject = fmt.Sprintf("large-%d", i)
		commitMirrorSearchFixture(t, store, box, uint32(i+1), msg, true)
	}
	reserve := uint64(32 << 20)
	profile.MailboxPolicy.FreeSpaceReserveBytes = &reserve
	checks := 0
	statfs := func(_ int, fs *unix.Statfs_t) error {
		checks++
		fs.Bsize = 4096
		fs.Bavail = (reserve + 10<<20) / 4096
		if interrupt && checks == 2 {
			fs.Bavail = reserve / 4096
		}
		return nil
	}
	ctx := t.Context()
	n, pending, err := store.indexMirrorSearchBatchWithSpace(ctx, profile, 0, statfs)
	if !interrupt {
		if n != 8 || pending || err != nil || checks != 8 {
			t.Fatalf("space-limited progress: %d %v %v checks=%d", n, pending, err, checks)
		}
		return
	}
	if n != 1 || !pending || !errors.Is(err, ErrLinuxMirrorSpace) {
		t.Fatalf("disk exhausted after first commit: %d %v %v", n, pending, err)
	}
	var persisted int
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents").Scan(&persisted); err != nil || persisted != 1 {
		t.Fatalf("persisted documents: %d, %v", persisted, err)
	}
	for _, want := range []int{7, 0} {
		n, pending, err = store.indexMirrorSearchBatchWithSpace(ctx, profile, 0, statfs)
		if n != want || pending || err != nil {
			t.Fatalf("after space recovery: %d %v %v, want %d complete", n, pending, err, want)
		}
	}
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents").Scan(&persisted); err != nil || persisted != 8 {
		t.Fatalf("recovered documents: %d, %v", persisted, err)
	}
}

// Link-only jobs carry no document bytes: after a parsed document they join
// its group instead of flushing it early, even when their originals exceed
// the group byte budget.
func TestLinuxMirrorIndexLinkOnlyJobsDoNotFlushTheGroup(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 7)
	large := searchCorpus()[2]
	large.content = strings.Replace(large.content, "c2VjcmV0YmluYXJ5", strings.Repeat("QUJD", 512<<10), 1)
	for i := range 4 {
		large.subject = fmt.Sprintf("linked-%d", i)
		commitMirrorSearchFixture(t, store, box, uint32(i+1), large, true)
	}
	transactions := 0
	statfs := func(_ int, fs *unix.Statfs_t) error {
		transactions++
		fs.Bsize = 4096
		fs.Bavail = 1 << 30
		return nil
	}
	ctx := t.Context()
	for pending := true; pending; {
		var err error
		if _, pending, err = store.indexMirrorSearchBatchWithSpace(ctx, profile, 0, statfs); err != nil {
			t.Fatal(err)
		}
	}
	// The indexed documents stay current; only the memberships need linking.
	if _, err := store.database.ExecContext(ctx, `UPDATE mirror_memberships SET index_generation = 0`); err != nil {
		t.Fatal(err)
	}
	for i, message := range searchCorpus()[:2] {
		commitMirrorSearchFixture(t, store, box, uint32(10+i), message, true)
	}
	jobs, err := store.pendingMirrorSearchDocuments(ctx, profile.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	linked, parsedSeen, linkAfterParsed := 0, false, false
	for _, job := range jobs {
		if !job.linkOnly {
			parsedSeen = true
			continue
		}
		linked++
		linkAfterParsed = linkAfterParsed || parsedSeen
		if job.octets <= mirrorIndexGroupBytes {
			t.Fatalf("link-only original of %d bytes does not exceed the group byte budget", job.octets)
		}
	}
	if len(jobs) != 6 || linked != 4 || !linkAfterParsed {
		t.Fatalf("fixture jobs = %d with %d link-only (one after a parsed document: %t); want 6 with 4", len(jobs), linked, linkAfterParsed)
	}
	transactions = 0
	n, pending, err := store.indexMirrorSearchBatchWithSpace(ctx, profile, 0, statfs)
	if n != 6 || pending || err != nil || transactions != 1 {
		t.Fatalf("link-only jobs after parsed documents: %d %v %v transactions=%d; want 6 in one transaction", n, pending, err, transactions)
	}
}

func TestLinuxMirrorIndexGroupRollback(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 7)
	for i, msg := range searchCorpus() {
		commitMirrorSearchFixture(t, store, box, uint32(i+1), msg, true)
	}
	ctx := t.Context()
	if _, err := store.database.ExecContext(ctx, `CREATE TRIGGER fail_second BEFORE INSERT ON mirror_search_documents WHEN (SELECT count(*) FROM mirror_search_documents)=1 BEGIN SELECT RAISE(ABORT,'fixture interrupted second document'); END`); err != nil {
		t.Fatal(err)
	}
	n, pending, err := store.indexMirrorSearchBatch(ctx, profile, 0)
	if err == nil || n != 0 || !pending {
		t.Fatalf("partial group published count=%d pending=%v error=%v", n, pending, err)
	}
	// The first document's FTS row shares its rolled-back transaction.
	var rows, postings int
	if err := store.database.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM mirror_search_documents), (SELECT count(*) FROM mirror_search_fts_docsize)").
		Scan(&rows, &postings); err != nil || rows != 0 || postings != 0 {
		t.Fatalf("partial documents=%d FTS rows=%d %v", rows, postings, err)
	}
	if _, err := store.database.ExecContext(ctx, "DROP TRIGGER fail_second"); err != nil {
		t.Fatal(err)
	}
	n, _, err = store.indexMirrorSearchBatch(ctx, profile, 0)
	if err != nil || n != 4 {
		t.Fatalf("retry indexed %d documents: %v", n, err)
	}
	var untailed int
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents WHERE tail IS NULL").Scan(&untailed); err != nil || untailed != 0 {
		t.Fatalf("retry left %d documents without a tail: %v", untailed, err)
	}
}

func TestLinuxMirrorIndexGroupLimits(t *testing.T) {
	for _, tc := range []struct {
		name            string
		size, completed int
	}{{"document-count", 128, 8}, {"decoded-bytes", (1 << 20) + 256, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, profile := seedLinuxReadStore(t)
			box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
			body := "Content-Type: text/plain\r\n\r\n" + strings.Repeat("ordinary ", tc.size/9+1)
			for i := range tc.completed + 1 {
				commitMirrorSearchFixture(t, store, box, uint32(i+1), searchCorpusMessage{subject: fmt.Sprintf("part%d", i), content: body}, true)
			}
			trigger := fmt.Sprintf("CREATE TRIGGER stop_group BEFORE INSERT ON mirror_search_documents WHEN (SELECT count(*) FROM mirror_search_documents)=%d BEGIN SELECT RAISE(ABORT,'fixture interrupted subsequent group'); END", tc.completed)
			if _, err := store.database.ExecContext(t.Context(), trigger); err != nil {
				t.Fatal(err)
			}
			n, pending, err := store.indexMirrorSearchBatch(t.Context(), profile, 0)
			if err == nil || !pending || n != tc.completed {
				t.Fatalf("committed %d, pending=%t, err=%v", n, pending, err)
			}
			var persisted int
			if err := store.database.QueryRowContext(t.Context(), "SELECT count(*) FROM mirror_search_documents").Scan(&persisted); err != nil || persisted != n {
				t.Fatalf("persisted=%d, error=%v", persisted, err)
			}
		})
	}
}

// The fixture is committed through the normal mirror APIs. Repetitions share
// a warm filesystem; rebuilding changes the generation within a real transaction.
func BenchmarkLinuxMirror(b *testing.B) {
	_, sqliteVersion, _ := sqlite3.Version()
	store, reader, profile := seedLinuxReadStore(b)
	box := mirrorFixtureMailbox(b, store, profile.ID, "INBOX", 71)
	paths, err := statepaths.Default()
	if err != nil {
		b.Fatal(err)
	}
	var rawBytes int
	for i := range 64 {
		date := int64(100 + i)
		content := "Content-Type: text/plain; charset=utf-8\r\n"
		if i > 0 {
			content += fmt.Sprintf("References: <mail-%02d@example.invalid>\r\n", (i-1)/2)
		}
		word := "ordinary"
		if i%2 == 0 {
			word = "needle"
		}
		content += "\r\n" + strings.Repeat("ordinary fixture café ", 24) + fmt.Sprintf("%s item%d\r\n", word, i)
		msg := searchCorpusMessage{subject: fmt.Sprintf("mail-%02d", i), received: &date, content: content}
		commitMirrorSearchFixture(b, store, box, uint32(i+1), msg, true)
		rawBytes += len(searchCorpusRFC(msg))
	}
	rebuild := func(b *testing.B) {
		count, _, err := store.RefreshSearchIndex(b.Context(), paths, profile, true)
		if err != nil || count != 64 {
			b.Fatalf("indexed=%d error=%v", count, err)
		}
	}
	rebuild(b)
	search := func(b *testing.B, q mail.Query) mail.SearchPage {
		prepared, err := mail.PrepareQuery(q)
		if err != nil {
			b.Fatal(err)
		}
		page, err := reader.SearchMessages(b.Context(), prepared)
		if err != nil {
			b.Fatal(err)
		}
		return page
	}
	query := mail.Query{MailboxRef: "inbox", Text: "needle", Limit: 8}
	first := search(b, query)
	if len(first.Messages) != 8 || first.NextCursor == "" {
		b.Fatal("missing initial search page")
	}
	seed := first.Messages[0].Summary.Ref
	for _, name := range []string{"fts-first", "fts-next", "metadata", "exact", "thread", "rebuild", "current-index"} {
		b.Run(name, func(b *testing.B) {
			// The search query and its expected subjects are set up once,
			// outside the timed loop.
			q := query
			highest, step := 62, 2
			switch name {
			case "fts-next":
				q.Cursor = first.NextCursor
				highest = 46
			case "metadata":
				q.Text = ""
				q.Subject = "mail-"
				highest, step = 63, 1
			case "exact":
				q.ExactCount = true
			}
			wantSubjects := make([]string, 8)
			for i := range wantSubjects {
				wantSubjects[i] = fmt.Sprintf("mail-%02d", highest-step*i)
			}
			var before, after syscall.Rusage
			if err := syscall.Getrusage(syscall.RUSAGE_SELF, &before); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				switch name {
				case "rebuild":
					rebuild(b)
				case "current-index":
					n, _, err := store.RefreshSearchIndex(b.Context(), paths, profile, false)
					if n != 0 || err != nil {
						b.Fatalf("unchanged indexed=%d: %v", n, err)
					}
				case "thread":
					page, err := reader.MessageThread(b.Context(), mail.MessageThreadRequest{Ref: seed, Limit: 1})
					if err != nil || len(page.Messages) != 1 || page.Messages[0].Ref != seed || !page.Truncated {
						b.Fatalf("thread evidence: %+v %v", page, err)
					}
				default:
					page := search(b, q)
					if len(page.Messages) != len(wantSubjects) || page.NextCursor == "" {
						b.Fatal("incorrect search page length or continuation")
					}
					for i, hit := range page.Messages {
						if hit.Summary.Subject != wantSubjects[i] {
							b.Fatalf("unexpected %s at %d", hit.Summary.Subject, i)
						}
					}
					if name == "exact" && (!page.Coverage.CandidateMessagesExact || page.Coverage.CandidateMessages < 32) {
						b.Fatalf("exact coverage: %+v", page.Coverage)
					}
				}
			}
			b.StopTimer()
			if err := syscall.Getrusage(syscall.RUSAGE_SELF, &after); err != nil {
				b.Fatal(err)
			}
			cpu := after.Utime.Nano() + after.Stime.Nano() - before.Utime.Nano() - before.Stime.Nano()
			b.ReportMetric(float64(cpu)/float64(b.N), "cpu_ns/op")
			b.ReportMetric(float64(after.Maxrss)*1024, "process_peak_B")
			b.ReportMetric(float64(rawBytes), "original_B")
			b.ReportMetric(float64(sqliteVersion), "sqlite_version_number")
			for _, file := range []struct{ name, metric string }{{mirrorDatabaseName, "sqlite_B"}, {mirrorDatabaseName + "-wal", "wal_B"}} {
				st, err := mirrorFileIdentity(store.root, file.name)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					b.Fatal(err)
				}
				b.ReportMetric(float64(st.Size), file.metric)
			}
		})
	}
}

func BenchmarkLinuxMirrorMailboxCatalog(b *testing.B) {
	store, reader, profile := seedLinuxReadStore(b)
	const folders = 64
	entries := make([]transport.MailboxInfo, 0, folders)
	names := make([]string, 0, folders)
	for i := range folders {
		name := fmt.Sprintf("Folder%02d", i)
		names = append(names, name)
		entries = append(entries, transport.MailboxInfo{WireName: name, Delimiter: "/", DisplayPath: []string{name}})
		mirrorFixtureMailbox(b, store, profile.ID, name, 61)
	}
	catalog, err := buildMirrorCatalog(entries, profile.MailboxPolicy)
	if err != nil {
		b.Fatal(err)
	}
	if err := store.writeMirrorCatalog(b.Context(), profile, catalog, 101); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		rows, err := reader.ListMailboxes(b.Context(), mail.ListMailboxesRequest{})
		if err != nil || len(rows) != folders {
			b.Fatalf("folders=%d, error=%v", len(rows), err)
		}
		for i, row := range rows {
			if row.Name != names[i] || row.MessageCount != 0 {
				b.Fatalf("wrong mailbox: %+v", row)
			}
		}
	}
}

func BenchmarkLinuxMirrorFTSDetail(b *testing.B) {
	for _, corpus := range []string{"repetitive", "varied"} {
		for _, detail := range []string{"full", "none"} {
			b.Run(corpus+"/"+detail, func(b *testing.B) {
				path := filepath.Join(b.TempDir(), "index.sqlite")
				db := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: path})
				b.Cleanup(func() {
					if err := db.Close(); err != nil {
						b.Error(err)
					}
				})
				if _, err := db.Exec("CREATE VIRTUAL TABLE idx USING fts5(folded, content='',contentless_delete=1,tokenize='trigram case_sensitive 1',detail=" + detail + ")"); err != nil {
					b.Fatal(err)
				}
				documents := make([]string, 256)
				tx, err := db.BeginTx(b.Context(), nil)
				if err != nil {
					b.Fatal(err)
				}
				for i := range documents {
					word := "nee eed edl dle"
					if i%64 == 0 {
						word = "needle"
					}
					text := strings.Repeat("ordinary fixture "+word+" café ", 96)
					if corpus == "varied" {
						var varied strings.Builder
						for j := range 96 {
							fmt.Fprintf(&varied, " %x-%x", i*173+j*13, (i+7919)*(j+23))
						}
						text += varied.String()
					}
					documents[i] = text
					if _, err := tx.Exec("INSERT INTO idx(rowid,folded) VALUES(?,?)", i+1, text); err != nil {
						b.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					b.Fatal(err)
				}
				expression := `"needle"`
				if detail == "none" {
					expression = `"nee" AND "eed" AND "edl" AND "dle"`
				}
				stat, err := os.Stat(path)
				if err != nil {
					b.Fatal(err)
				}
				var candidates int
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					rows, err := db.QueryContext(b.Context(), "SELECT rowid FROM idx WHERE idx MATCH ? ORDER BY rowid", expression)
					if err != nil {
						b.Fatal(err)
					}
					var hits []int
					candidates = 0
					for rows.Next() {
						var id int
						if err := rows.Scan(&id); err != nil {
							b.Fatal(err)
						}
						candidates++
						if strings.Contains(documents[id-1], "needle") {
							hits = append(hits, id)
						}
					}
					if err := errors.Join(rows.Err(), rows.Close()); err != nil {
						b.Fatal(err)
					}
					if !slices.Equal(hits, []int{1, 65, 129, 193}) {
						b.Fatalf("incorrect exact hits %v", hits)
					}
				}
				b.ReportMetric(float64(candidates), "candidates/op")
				b.ReportMetric(float64(stat.Size()), "sqlite_B")
			})
		}
	}
}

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
	for _, spec := range []struct {
		subject string
		count   int
	}{{"Alpha", 0}, {"Charlie", 1}} {
		found := runMirrorFixtureSearch(t, reader, mail.Query{Subject: spec.subject})
		if len(found.Messages) != 1 || found.Coverage.ScannedBytes != 0 {
			t.Fatalf("metadata search %q: %+v", spec.subject, found)
		}
		summary := found.Messages[0].Summary
		if summary.AttachmentCount != spec.count || summary.AttachmentCountState != mail.AttachmentCountVerified {
			t.Fatalf("metadata count for %q: %d (%s)", spec.subject, summary.AttachmentCount, summary.AttachmentCountState)
		}
	}
	runCanonicalSearchCorpus(t, reader)
	// The same corpus through the single-mailbox plan, which walks the date
	// index instead of joining the scope list, returns the same pages.
	t.Run("one mailbox", func(t *testing.T) {
		runCanonicalSearchCorpus(t, mirrorInboxSearcher{reader})
	})
	if binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY"); binary != "" {
		t.Run("native CLI", func(t *testing.T) {
			runCanonicalSearchCorpus(t, mirrorSearchCorpusCLI(binary))
		})
	}
	page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "oob", ExactCount: true})
	if page.Coverage.Backend != "linux_fts5" || page.Coverage.ScannedBytes != 0 || page.Coverage.ScannedMessages != 3 {
		t.Fatalf("trigram path missed bounded stored evidence: %+v", page.Coverage)
	}
	// Non-ASCII and punctuated terms of three code points preselect through
	// the trigram index too; a quote inside a term stays a literal.
	for _, test := range []struct {
		text string
		want []string
	}{{"CAFÉ istanbul", []string{"Alpha"}}, {"İstanbul", []string{"Alpha"}}, {`x"yz`, nil}, {"NEAR(*)", nil}} {
		page = runMirrorFixtureSearch(t, reader, mail.Query{Text: test.text, ExactCount: true})
		var subjects []string
		for _, message := range page.Messages {
			subjects = append(subjects, message.Summary.Subject)
		}
		if page.Coverage.Backend != "linux_fts5" || page.Coverage.ScannedBytes != 0 || !slices.Equal(subjects, test.want) {
			t.Fatalf("trigram search %q = %v with %+v, want %v", test.text, subjects, page.Coverage, test.want)
		}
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

// mirrorInboxSearcher scopes every prepared query to INBOX, so a corpus
// written for all mailboxes runs through the single-mailbox plan.
type mirrorInboxSearcher struct{ reader *LinuxReadGateway }

func (searcher mirrorInboxSearcher) SearchMessages(ctx context.Context, prepared mail.PreparedQuery) (mail.SearchPage, error) {
	prepared.Query.MailboxRef = "inbox"
	return searcher.reader.SearchMessages(ctx, prepared)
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
	for _, statement := range []string{
		"UPDATE mirror_sync_catalog SET observed_at=observed_at+1",
		"UPDATE mirror_memberships SET observed_revision=observed_revision+1",
		"UPDATE mirror_mailboxes SET revision=revision+1, observed_at=COALESCE(observed_at,0)+1",
	} {
		if _, err := store.database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	last := runMirrorFixtureSearch(t, reader, query)
	if len(last.Messages) != 1 || last.NextCursor != "" || !last.Coverage.SourcesComplete || last.Coverage.Complete {
		t.Fatalf("a clean final page erased earlier source loss: %+v", last)
	}
	wrong := query
	wrong.Text = "different"
	_, err = mail.PrepareQuery(wrong)
	requireMirrorReadCode(t, err, "invalid_cursor")
	if _, err := store.database.ExecContext(t.Context(), `UPDATE mirror_memberships SET flags = '["\\Seen","\\Flagged"]' WHERE uid = 1`); err != nil {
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
	metadata := runMirrorFixtureSearch(t, reader, mail.Query{Subject: "Alpha", MailboxRef: "inbox"})
	if len(metadata.Messages) != 1 || metadata.Messages[0].Summary.AttachmentCountState != mail.AttachmentCountUnknown || metadata.Coverage.ScannedBytes != 0 {
		t.Fatalf("stale generation published a verified metadata count: %+v", metadata)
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

func TestLinuxMirrorFirstReadGuidance(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	assert := func(selector, account, reason, action string) {
		t.Helper()
		list, err := reader.ListMessages(t.Context(), mail.ListMessagesRequest{Limit: 2, MailboxRef: selector, AccountRef: account})
		if err != nil || len(list.Messages) != 0 || list.LocalCoverage == nil || list.LocalCoverage.Reason != reason || list.LocalCoverage.SuggestedCommand != action {
			t.Fatalf("list: %+v, %v", list.LocalCoverage, err)
		}
		page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "missing", MailboxRef: selector, AccountRef: account})
		if len(page.Messages) != 0 || page.Coverage.Reason != reason || page.Coverage.SuggestedCommand != action {
			t.Fatalf("search: %+v", page.Coverage)
		}
	}
	action := "mailcli sync --account " + ref + " --json"
	assert("inbox", ref, "inventory_unobserved", action)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	assert("inbox", ref, "inventory_unobserved", action)
	if err := store.CommitInventory(t.Context(), box, nil, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	assert("inbox", ref, "", "")
	second := profile
	second.ID = mirrorFixtureAccountB
	reader.profiles.Accounts = append(reader.profiles.Accounts, second)
	catalog := func(id string, entries ...transport.MailboxInfo) {
		p := profile
		p.ID = id
		p.MailboxPolicy.Exclude = []string{"Archive"}
		c, err := buildMirrorCatalog(entries, p.MailboxPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.writeMirrorCatalog(t.Context(), p, c, 101); err != nil {
			t.Fatal(err)
		}
	}
	catalog(profile.ID, transport.MailboxInfo{WireName: "Archive", DisplayPath: []string{"Archive"}})
	assert("Archive", "", "inventory_unobserved", "mailcli sync --json")
	catalog(second.ID, transport.MailboxInfo{WireName: "INBOX", DisplayPath: []string{"INBOX"}})
	assert("Archive", "", "mailbox_excluded", "")
	catalog(profile.ID, transport.MailboxInfo{WireName: "container", Flags: []string{"\\Noselect"}})
	catalog(second.ID, transport.MailboxInfo{WireName: "ghost", Flags: []string{"\\Nonexistent"}})
	assert("", "", "", "")
	reader.profiles.Accounts = reader.profiles.Accounts[:1]
	reader.profiles.Accounts[0].Enabled = false
	assert("", "", "no_enabled_receiving_account", "mailcli accounts list --json")
	other, err := mailref.EncodeAccount(mirrorFixtureAccountB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.ListMessages(t.Context(), mail.ListMessagesRequest{AccountRef: other, Limit: 1})
	requireMirrorReadCode(t, err, "account_not_found")
	q, err := mail.PrepareQuery(mail.Query{Text: "missing", AccountRef: other})
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), q)
	requireMirrorReadCode(t, err, "account_not_found")
}

func TestLinuxMirrorSearchInvalidBodyBoundaryUsesBudgetedSource(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	msg := searchCorpus()[0]
	for uid := uint32(1); uid <= 2; uid++ {
		msg.subject = fmt.Sprintf("Mail%d", uid)
		commitMirrorSearchFixture(t, store, box, uid, msg, true)
	}
	if n, _, err := store.indexMirrorSearchBatch(t.Context(), profile, 0); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	for _, bad := range []int{-1, 1, 3} {
		r := newSearchTextRepresentations("é")
		r.bodyStart = bad
		if got := snippetForMatch(&r, "é"); got != "é" {
			t.Fatalf("boundary %d: %s", bad, got)
		}
	}
	if _, err := store.database.ExecContext(t.Context(), "UPDATE mirror_search_documents SET original='é',body_start=1"); err != nil {
		t.Fatal(err)
	}
	q := mail.Query{Text: "FOOBAR", MailboxRef: "inbox", MaxBytes: 1}
	prepared, err := mail.PrepareQuery(q)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), prepared)
	if _, ok := errors.AsType[*searchBudgetTooSmallError](err); !ok {
		t.Fatalf("unbudgeted source: %v", err)
	}
	q.MaxBytes = int64(len(searchCorpusRFC(msg)))
	first := runMirrorFixtureSearch(t, reader, q)
	if len(first.Messages) != 1 || first.NextCursor == "" || first.Coverage.ScannedBytes != q.MaxBytes || !strings.Contains(first.Messages[0].Snippet, "Foobar") {
		t.Fatalf("first: %+v", first)
	}
	q.Cursor = first.NextCursor
	next := runMirrorFixtureSearch(t, reader, q)
	if len(next.Messages) != 1 || next.Messages[0].Summary.Ref == first.Messages[0].Summary.Ref || next.NextCursor != "" || next.Coverage.ScannedBytes != q.MaxBytes {
		t.Fatalf("next: %+v", next)
	}
}

func TestLinuxMirrorPostingRepairAndSharedSourceAccountIsolation(t *testing.T) {
	store, reader, a := seedLinuxReadStore(t)
	ctx := t.Context()
	if err := reader.load(ctx); err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID = mirrorFixtureAccountB
	reader.profiles.Accounts = append(reader.profiles.Accounts, b)
	cat, err := buildMirrorCatalog([]transport.MailboxInfo{{WireName: "INBOX", DisplayPath: []string{"INBOX"}}}, b.MailboxPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, b, cat, 100); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		box := mirrorFixtureMailbox(t, store, id, "INBOX", 71)
		for i, msg := range searchCorpus()[1:3] {
			commitMirrorSearchFixture(t, store, box, uint32(i+1), msg, true)
		}
	}
	if n, _, err := store.indexMirrorSearchBatch(ctx, a, 0); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	aref, err := mailref.EncodeAccount(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	bref, err := mailref.EncodeAccount(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{aref, bref} {
		q := mail.Query{AccountRef: ref, Subject: "Charlie"}
		p := runMirrorFixtureSearch(t, reader, q)
		if len(p.Messages) != 1 {
			t.Fatal(p)
		}
		s := p.Messages[0].Summary
		if ref == aref && (s.AttachmentCount != 1 || s.AttachmentCountState == mail.AttachmentCountUnknown) || ref == bref && s.AttachmentCountState != mail.AttachmentCountUnknown {
			t.Fatalf("shared hash count crossed accounts: %+v", s)
		}
	}
	if _, err := store.database.ExecContext(ctx, "DELETE FROM mirror_search_fts"); err != nil {
		t.Fatal(err)
	}
	qa, qb := mail.Query{AccountRef: aref, Limit: 1}, mail.Query{AccountRef: bref, Limit: 1}
	qa.Cursor = runMirrorFixtureSearch(t, reader, qa).NextCursor
	qb.Cursor = runMirrorFixtureSearch(t, reader, qb).NextCursor
	if qa.Cursor == "" || qb.Cursor == "" {
		t.Fatal("expected both cursors")
	}
	if _, err := store.database.ExecContext(ctx, "CREATE TRIGGER stop_repair BEFORE UPDATE OF search_revision ON mirror_accounts BEGIN SELECT RAISE(ABORT,'rollback repair'); END"); err != nil {
		t.Fatal(err)
	}
	if n, _, err := store.indexMirrorSearchBatch(ctx, a, 0); n != 0 || err == nil {
		t.Fatalf("failed repair escaped: %d %v", n, err)
	}
	if len(runMirrorFixtureSearch(t, reader, qa).Messages) != 1 {
		t.Fatal("rollback lost cursor")
	}
	if _, err := store.database.ExecContext(ctx, "DROP TRIGGER stop_repair"); err != nil {
		t.Fatal(err)
	}
	if n, _, err := store.indexMirrorSearchBatch(ctx, a, 0); n != 2 || err != nil {
		t.Fatal(n, err)
	}
	pq, err := mail.PrepareQuery(qa)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(ctx, pq)
	requireMirrorReadCode(t, err, "search_cursor_stale")
	if len(runMirrorFixtureSearch(t, reader, qb).Messages) != 1 {
		t.Fatal("other account cursor lost")
	}
	if n, _, err := store.indexMirrorSearchBatch(ctx, a, 0); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestLinuxMirrorSearchCursorAccountIsolation(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for i, msg := range searchCorpus()[:2] {
		commitMirrorSearchFixture(t, store, box, uint32(i+1), msg, true)
	}
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	scoped := mail.Query{AccountRef: accountRef, Limit: 1}
	all := mail.Query{Limit: 1}
	scoped.Cursor = runMirrorFixtureSearch(t, reader, scoped).NextCursor
	all.Cursor = runMirrorFixtureSearch(t, reader, all).NextCursor
	if scoped.Cursor == "" || all.Cursor == "" {
		t.Fatal("missing continuation")
	}
	mirrorFixtureMailbox(t, store, mirrorFixtureAccountB, "INBOX", 75)
	tx, err := store.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), "DELETE FROM mirror_memberships WHERE uid=1"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	other := profile
	other.ID = mirrorFixtureAccountB
	reader.profiles.Accounts = append(reader.profiles.Accounts, other)
	if last := runMirrorFixtureSearch(t, reader, scoped); len(last.Messages) != 1 || last.NextCursor != "" {
		t.Fatalf("unrelated change broke continuation: %+v", last)
	}
	query, err := mail.PrepareQuery(all)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), query)
	requireMirrorReadCode(t, err, "search_cursor_stale")
}

func TestLinuxMirrorFallbackSearchPreservesStorageFault(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for i, message := range searchCorpus()[:2] {
		commitMirrorSearchFixture(t, store, box, uint32(i+1), message, true)
	}
	read := reader.readSearchDocument
	calls := 0
	reader.readSearchDocument = func(ctx context.Context, store *LinuxMirror, source mirrorSearchSource, maxBytes int64) (mirrorSearchDocument, int64, error) {
		calls++
		if calls == 2 {
			return mirrorSearchDocument{}, 1, syscall.EIO
		}
		return read(ctx, store, source, maxBytes)
	}
	prepared, err := mail.PrepareQuery(mail.Query{Text: "foobar", MailboxRef: "inbox"})
	if err != nil {
		t.Fatal(err)
	}
	page, err := reader.SearchMessages(t.Context(), prepared)
	var typed *Error
	if !errors.As(err, &typed) || typed.Code != CodeLinuxMirrorStore || !errors.Is(err, syscall.EIO) || calls != 2 ||
		page.Coverage.Complete || page.Coverage.SourcesComplete || page.Coverage.ScannedBytes <= 1 || page.NextCursor != "" || len(page.Messages) != 1 {
		t.Fatalf("read fault: page=%+v calls=%d err=%v", page, calls, err)
	}
	reader.readSearchDocument = read
	retry, err := reader.SearchMessages(t.Context(), prepared)
	if err != nil || len(retry.Messages) != 2 {
		t.Fatalf("search retry: %+v, %v", retry, err)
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
	for _, test := range []struct {
		name, projection string
		subqueries       int
	}{{"correlated", store.attachmentCountSQL(), 1}, {"joined", mirrorJoinedAttachmentCount, 0}} {
		rows, err := connection.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT m.uid,s.file_stamp,d.id,"+test.projection+" FROM mirror_memberships m"+mirrorSearchSourceJoins+" WHERE m.mailbox_id=?", box.ID)
		if err != nil {
			t.Fatal(err)
		}
		correlated := 0
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(errors.Join(err, rows.Close()))
			}
			if strings.Contains(detail, "CORRELATED SCALAR SUBQUERY") {
				correlated++
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || correlated != test.subqueries {
			t.Fatalf("%s subqueries=%d error=%v", test.name, correlated, err)
		}
		t.Logf("%s attachment count correlated subqueries=%d", test.name, correlated)
	}
	prepared, err := mail.PrepareQuery(mail.Query{Sender: "alice", Recipient: "christopher"})
	if err != nil {
		t.Fatal(err)
	}
	plan := newMirrorSearchPlan(prepared, scope, &box, "", nil)
	// Stored search columns answer without parsing; rows without them parse
	// their headers once per result row.
	for _, stored := range []bool{true, false} {
		if !stored {
			if _, err := connection.ExecContext(ctx, "UPDATE mirror_memberships SET search_version = NULL"); err != nil {
				t.Fatal(err)
			}
		}
		headerParses = 0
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
		wantParses := 0
		if !stored {
			wantParses = total
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil || total != 4 || headerParses != wantParses {
			t.Fatalf("stored=%t metadata results=%d, header parses=%d, error=%v", stored, total, headerParses, err)
		}
		t.Logf("stored=%t header predicate calls=%d rows=%d", stored, headerParses, total)
	}
	yes, no := true, false
	prepared.Query.Read, prepared.Query.Flagged = &yes, &no
	plan = newMirrorSearchPlan(prepared, scope, nil, "", nil)
	rows, err := connection.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT m.uid, "+plan.headerSQL+plan.from+plan.where+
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
	// Several mailboxes of one account walk the account's date index; only
	// equal dates are sorted. A scope across accounts is ordered by one part
	// per account, and each part walks its account's date index: since TASK
	// 1124 the case "several accounts" no longer sorts every row. The whole
	// statement of a text search, with the FTS filter and the page reader,
	// merges the walks without sorting or materializing a part.
	other := box
	other.ID, other.AccountID = box.ID+1, mirrorFixtureAccountB
	second := box
	second.ID = box.ID + 2
	for _, test := range []struct {
		name  string
		scope map[int64]LinuxMirrorMailbox
		parts int
		index string
	}{
		{"one account", map[int64]LinuxMirrorMailbox{box.ID: box, second.ID: second}, 1, "mirror_memberships_account_date"},
		{"several accounts", map[int64]LinuxMirrorMailbox{box.ID: box, other.ID: other}, 2, "mirror_memberships_mailbox_date"},
	} {
		ids := slices.Sorted(maps.Keys(test.scope))
		parts, _, err := mirrorSearchAccountParts(prepared, test.scope, ids)
		if err != nil || len(parts) != test.parts {
			t.Fatalf("%s: %d parts, %v; want %d", test.name, len(parts), err, test.parts)
		}
		keys, args := mirrorSearchKeys(parts, mirrorSearchSourceJoins, mirrorSearchDocumentFilter(mirrorSearchFTSDocuments), []any{`"oob"`},
			mail.DefaultSearchMaxMessages+1)
		explained := explainMirrorSearchSQL(t, connection, mirrorSearchStatement("ordered.membership_key", keys, mirrorSearchSourceJoins), args)
		if !strings.Contains(explained, test.index) || strings.Contains(explained, "USE TEMP B-TREE FOR ORDER BY") ||
			strings.Contains(explained, "MATERIALIZE") || (test.parts > 1) != strings.Contains(explained, "MERGE (UNION ALL)") {
			t.Fatalf("%s: statement without a merged ordered walk of %s:\n%s", test.name, test.index, explained)
		}
	}
	// A rare term starts from its index hits: the hits reach their
	// memberships through mirror_memberships_source and the memberships
	// without a current marker through mirror_memberships_search_marker; no
	// part walks the memberships of the scope.
	text, err := mail.PrepareQuery(mail.Query{Text: "oob"})
	if err != nil {
		t.Fatal(err)
	}
	accounts := fmt.Sprintf("[%q]", box.AccountID)
	hits := &mirrorSearchHits{boxes: scope, accounts: accounts, generation: 1, documents: mirrorSearchFTSDocuments, documentArgs: []any{`"oob"`}}
	keys, args := mirrorSearchKeys([]mirrorSearchPlan{newMirrorSearchPlan(text, scope, nil, "", hits)}, mirrorSearchSourceJoins, "", nil, 21)
	explained := explainMirrorSearchSQL(t, connection, keys, args)
	for _, index := range []string{"mirror_memberships_source", "mirror_memberships_search_marker"} {
		if !strings.Contains(explained, index) {
			t.Fatalf("hit-driven start without %s:\n%s", index, explained)
		}
	}
	for _, walk := range []string{"mirror_memberships_account_date", "mirror_memberships_mailbox_date"} {
		if strings.Contains(explained, walk) {
			t.Fatalf("hit-driven start walks the scope (%s):\n%s", walk, explained)
		}
	}
	if mirrorPlanScans(explained, "m", "h", "mirror_memberships") {
		t.Fatalf("hit-driven start scans memberships:\n%s", explained)
	}
	// The documents of a short term come from the vocabulary range and the
	// tail indexes, never from a scan of the documents or of the whole
	// vocabulary. The plan shows the bounds that reach the vocabulary only in
	// its index number, which also depends on the columns read, so a plain
	// range over the same column supplies the expected line.
	vocabularyRange := func(column string) string {
		return explainMirrorSearchSQL(t, connection, "SELECT "+column+" FROM mirror_search_vocab WHERE term >= ? AND term < ?", []any{"q", "q\xff"})
	}
	for _, term := range []string{"q", "qy"} {
		high := term + "\xff"
		documents, documentArgs := mirrorSearchShortDocuments, []any{term, high, term, high, accounts}
		want := []string{"mirror_search_documents_tail ", "mirror_search_documents_tail_pending"}
		if term == "q" {
			documents, documentArgs = documents+mirrorSearchShortLastDocuments, append(documentArgs, term)
			want = append(want, "mirror_search_documents_tail_last")
		}
		explained := explainMirrorSearchSQL(t, connection, documents, documentArgs)
		for _, index := range want {
			if !strings.Contains(explained+" ", index) {
				t.Fatalf("documents of %q without %s:\n%s", term, index, explained)
			}
		}
		if mirrorPlanScans(explained, "d", "mirror_search_documents") || !strings.Contains(explained, vocabularyRange("doc")) {
			t.Fatalf("documents of %q scan the documents or miss the vocabulary range:\n%s", term, explained)
		}
		hits := &mirrorSearchHits{boxes: scope, accounts: accounts, generation: 1, documents: documents, documentArgs: documentArgs}
		keys, args := mirrorSearchKeys([]mirrorSearchPlan{newMirrorSearchPlan(text, scope, nil, "", hits)}, mirrorSearchSourceJoins, "", nil, 21)
		if explained := explainMirrorSearchSQL(t, connection, keys, args); mirrorPlanScans(explained, "m", "h", "hd", "d", "mirror_memberships", "mirror_search_documents") {
			t.Fatalf("hit-driven start of %q scans memberships or documents:\n%s", term, explained)
		}
		// Counting its occurrences reads the same ranges.
		explained = explainMirrorSearchSQL(t, connection, mirrorSearchShortInstancesSQL, []any{term, high, mirrorSearchShortInstanceLimit})
		for _, index := range []string{"mirror_search_documents_tail ", "mirror_search_documents_tail_last "} {
			if !strings.Contains(explained, index) {
				t.Fatalf("occurrences of %q without %s:\n%s", term, index, explained)
			}
		}
		if mirrorPlanScans(explained, "mirror_search_documents") || !strings.Contains(explained, vocabularyRange("1")) {
			t.Fatalf("occurrences of %q scan the documents or miss the vocabulary range:\n%s", term, explained)
		}
	}
	// Its precondition counts complete documents without reading their text.
	if explained := explainMirrorSearchSQL(t, connection, mirrorSearchPostingsSQL, nil); !strings.Contains(explained, "mirror_search_documents_complete") {
		t.Fatalf("the posting check reads the documents:\n%s", explained)
	}
	// The scoped hit count looks memberships up by original.
	if explained := explainMirrorSearchSQL(t, connection, mirrorSearchScopedHitsSQL(mirrorSearchFTSDocuments), []any{`"oob"`, mirrorSearchHitReadLimit(mirrorSearchHitLimit), fmt.Sprintf("[%d]", box.ID), mirrorSearchHitLimit}); !strings.Contains(explained, "mirror_memberships_source") ||
		mirrorPlanScans(explained, "h", "mirror_memberships") {
		t.Fatalf("the scoped hit count does not look memberships up by original:\n%s", explained)
	}
	// The stale count reads the marker ranges, never every membership.
	if explained := explainMirrorSearchSQL(t, connection, mirrorSearchStaleCountSQL, []any{fmt.Sprintf("[%q]", box.AccountID), fmt.Sprintf("[%d]", box.ID), 1, 4096}); !strings.Contains(explained, "mirror_memberships_search_marker") ||
		mirrorPlanScans(explained, "h", "mirror_memberships") {
		t.Fatalf("the stale count does not read the marker ranges:\n%s", explained)
	}
	// The indexer's marker updates, the collection of removed memberships
	// and its eligibility check look memberships up by original.
	for _, statement := range []struct {
		name, sql string
		args      []any
	}{
		{"mark", mirrorSearchMarkSQL, []any{"complete", 1, box.AccountID, strings.Repeat("a", 64), "complete", 1}},
		{"link", mirrorSearchLinkSQL, []any{1, box.AccountID, strings.Repeat("a", 64), 1}},
		{"collect", mirrorCollectMembershipsSQL, []any{box.AccountID, strings.Repeat("a", 64)}},
		{"eligible", "SELECT 1 FROM mirror_sources s WHERE " + eligibleMirrorCollectionSource, []any{box.AccountID}},
	} {
		explained := explainMirrorSearchSQL(t, connection, statement.sql, statement.args)
		if !strings.Contains(explained, "mirror_memberships_source") || mirrorPlanScans(explained, "m", "mirror_memberships") {
			t.Fatalf("%s does not look memberships up by original:\n%s", statement.name, explained)
		}
	}
}

// mirrorShortTermDocuments returns the complete documents a short term's
// documents query selects.
func mirrorShortTermDocuments(t *testing.T, tx *sql.Tx, documents string, args []any) map[int64]bool {
	t.Helper()
	return mirrorDocumentSet(t, tx, `SELECT x.id FROM (`+documents+`) x CROSS JOIN mirror_search_documents d ON d.id = x.id WHERE d.state = 'complete'`, args...)
}

// mirrorShortTermTruth returns the complete documents whose folded text
// contains term, by reading every text.
func mirrorShortTermTruth(t *testing.T, tx *sql.Tx, term string) map[int64]bool {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), "SELECT id, original FROM mirror_search_documents WHERE state = 'complete'")
	if err != nil {
		t.Fatal(err)
	}
	found := map[int64]bool{}
	for rows.Next() {
		var id int64
		var original string
		if err := rows.Scan(&id, &original); err != nil {
			t.Fatal(errors.Join(err, rows.Close()))
		}
		if strings.Contains(foldSearchText(original), term) {
			found[id] = true
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return found
}

// mirrorShortTermInstances counts the occurrences of a short term: the
// vocabulary instances of the trigrams that start with it and the text ends
// that start or end with it.
func mirrorShortTermInstances(t *testing.T, tx *sql.Tx, term string) int {
	t.Helper()
	var instances, starting, ending int
	if err := tx.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM mirror_search_vocab WHERE substr(term, 1, length(?1)) = ?1),
(SELECT count(*) FROM mirror_search_documents WHERE substr(tail, 1, length(?1)) = ?1),
(SELECT count(*) FROM mirror_search_documents WHERE length(?1) = 1 AND substr(tail, -1) = ?1)`, term).Scan(&instances, &starting, &ending); err != nil {
		t.Fatal(err)
	}
	return instances + starting + ending
}

func mirrorDocumentSet(t *testing.T, tx *sql.Tx, query string, args ...any) map[int64]bool {
	t.Helper()
	rows, err := tx.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	found := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(errors.Join(err, rows.Close()))
		}
		found[id] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return found
}

// mirrorPlanScans reports whether a query plan scans one of the tables
// with these aliases instead of searching it.
func mirrorPlanScans(explained string, aliases ...string) bool {
	for line := range strings.SplitSeq(explained, "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "SCAN" && slices.Contains(aliases, fields[1]) {
			return true
		}
	}
	return false
}

func explainMirrorSearchSQL(t *testing.T, connection *sql.Conn, statement string, args []any) string {
	t.Helper()
	rows, err := connection.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(errors.Join(err, rows.Close()))
		}
		details = append(details, detail)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "\n")
}

func commitMirrorSearchFixture(t testing.TB, store *LinuxMirror, box LinuxMirrorMailbox, uid uint32, message searchCorpusMessage, materialize bool) {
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

// A reordered LIST response (mailboxes and flags) leaves the stored catalog
// and the account's search revision unchanged; a real change advances it.
func TestLinuxMirrorCatalogOrderDoesNotAdvanceSearchRevision(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	write := func(values ...transport.MailboxInfo) (string, int64) {
		t.Helper()
		catalog, err := buildMirrorCatalog(values, profile.MailboxPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.writeMirrorCatalog(t.Context(), profile, catalog, 101); err != nil {
			t.Fatal(err)
		}
		var entries string
		var revision int64
		if err := store.database.QueryRowContext(t.Context(), `SELECT c.entries, a.search_revision
FROM mirror_sync_catalog c JOIN mirror_accounts a ON a.id = c.account_id WHERE c.account_id = ?`, profile.ID).Scan(&entries, &revision); err != nil {
			t.Fatal(err)
		}
		return entries, revision
	}
	inbox := transport.MailboxInfo{WireName: "INBOX", DisplayPath: []string{"INBOX"}}
	sent := transport.MailboxInfo{WireName: "Sent", DisplayPath: []string{"Sent"}, Flags: []string{"\\Sent", "\\HasNoChildren", "\\Archive"}}
	reorderedSent := sent
	reorderedSent.Flags = []string{"\\Archive", "\\HasNoChildren", "\\Sent", "\\Sent"}
	archive := transport.MailboxInfo{WireName: "Archive", DisplayPath: []string{"Archive"}}
	firstEntries, firstRevision := write(inbox, sent, archive)
	permutedEntries, permutedRevision := write(archive, inbox, reorderedSent)
	if permutedEntries != firstEntries || permutedRevision != firstRevision {
		t.Fatalf("permuted LIST changed the catalog or revision %d -> %d:\n%s\n%s", firstRevision, permutedRevision, firstEntries, permutedEntries)
	}
	renamed := archive
	renamed.WireName, renamed.DisplayPath = "Archive2", []string{"Archive2"}
	if _, renamedRevision := write(inbox, sent, renamed); renamedRevision == firstRevision {
		t.Fatal("a renamed mailbox did not advance the search revision")
	}
}

// A source whose verified file stamp changed is hashed completely before its
// prefix is searched: those bytes are reported as verified_bytes and count
// against the search byte budget. The read-only search cannot renew the stamp,
// so the next search verifies again.
func TestLinuxMirrorSearchBudgetsSourceVerification(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 7)
	commitMirrorSearchFixture(t, store, box, 1, searchCorpus()[0], true)
	const prefix = 64
	reader.searchPrefixBytes = prefix
	var digest string
	var octets int64
	if err := store.database.QueryRowContext(t.Context(), "SELECT sha256, octet_length FROM mirror_sources").Scan(&digest, &octets); err != nil {
		t.Fatal(err)
	}
	if octets <= prefix {
		t.Fatalf("fixture source of %d bytes does not exceed the %d-byte prefix", octets, prefix)
	}
	query := mail.Query{Text: "foobar", MailboxRef: "inbox"}
	page := runMirrorFixtureSearch(t, reader, query)
	if page.Coverage.VerifiedBytes != 0 || page.Coverage.ScannedBytes != prefix {
		t.Fatalf("stamp-current search coverage = %+v", page.Coverage)
	}
	blob := filepath.Join(store.directory, "objects", profile.ID, digest[:2], digest)
	changed := time.Now().Add(time.Hour)
	if err := os.Chtimes(blob, changed, changed); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		page := runMirrorFixtureSearch(t, reader, query)
		if page.Coverage.VerifiedBytes != octets-prefix || page.Coverage.ScannedBytes != prefix {
			t.Fatalf("search %d after a stamp change: coverage = %+v, want %d verified bytes", attempt, page.Coverage, octets-prefix)
		}
	}
	query.MaxBytes = octets - 1
	prepared, err := mail.PrepareQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.SearchMessages(t.Context(), prepared)
	if _, ok := errors.AsType[*searchBudgetTooSmallError](err); !ok {
		t.Fatalf("a verification above the byte budget = %v, want search_budget_too_small", err)
	}
	// The sync blob audit renews the changed stamp with a compare-and-set
	// update; that alone keeps search cursors valid and ends the rehash, while
	// a health change still advances the revision.
	revision := func() int64 {
		t.Helper()
		var value int64
		if err := store.database.QueryRowContext(t.Context(), "SELECT search_revision FROM mirror_accounts WHERE id = ?", profile.ID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	stamp := func() (string, string) {
		t.Helper()
		var value, health string
		if err := store.database.QueryRowContext(t.Context(), "SELECT file_stamp, health FROM mirror_sources WHERE sha256 = ?", digest).Scan(&value, &health); err != nil {
			t.Fatal(err)
		}
		return value, health
	}
	before := revision()
	staleStamp, _ := stamp()
	if _, err := store.database.ExecContext(t.Context(), `INSERT OR IGNORE INTO mirror_sync_progress
(account_id, mailbox_id, uid_validity, covered_uid_next, history_complete, highest_mod_sequence) VALUES (?, ?, ?, 2, 1, '0')`,
		box.AccountID, box.ID, box.UIDValidity); err != nil {
		t.Fatal(err)
	}
	if audited, err := store.auditMirrorBlobs(t.Context(), box); err != nil || audited != 1 {
		t.Fatalf("blob audit = %d sources, %v; want 1", audited, err)
	}
	if renewedStamp, health := stamp(); renewedStamp == staleStamp || health != "verified" {
		t.Fatalf("blob audit left stamp %q (was %q) with health %s", renewedStamp, staleStamp, health)
	}
	if renewed := revision(); renewed != before {
		t.Fatalf("a stamp renewal advanced the account search revision %d -> %d", before, renewed)
	}
	query.MaxBytes = 0
	if page := runMirrorFixtureSearch(t, reader, query); page.Coverage.VerifiedBytes != 0 || page.Coverage.ScannedBytes != prefix {
		t.Fatalf("search after the stamp renewal: coverage = %+v, want no verification", page.Coverage)
	}
	if renewed := revision(); renewed != before {
		t.Fatalf("a search after the stamp renewal advanced the account search revision %d -> %d", before, renewed)
	}
	if _, err := store.database.ExecContext(t.Context(), "UPDATE mirror_sources SET health = 'corrupt' WHERE sha256 = ?", digest); err != nil {
		t.Fatal(err)
	}
	if revision() == before {
		t.Fatal("a source health change did not advance the account search revision")
	}
}

// A missing or unreadable original above the prefix costs only the prefix
// attempt and degrades the source instead of demanding its full size; a
// cancellation of the stamp check stays a cancellation.
func TestLinuxMirrorSearchDegradesUnreadableSourcesWithinBudget(t *testing.T) {
	for _, damage := range []string{"missing", "unreadable"} {
		t.Run(damage, func(t *testing.T) {
			store, reader, profile := seedLinuxReadStore(t)
			box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 7)
			commitMirrorSearchFixture(t, store, box, 1, searchCorpus()[0], true)
			const prefix = 64
			reader.searchPrefixBytes = prefix
			var digest, stamp string
			var octets int64
			if err := store.database.QueryRowContext(t.Context(), "SELECT sha256, file_stamp, octet_length FROM mirror_sources").Scan(&digest, &stamp, &octets); err != nil {
				t.Fatal(err)
			}
			if octets <= prefix {
				t.Fatalf("fixture source of %d bytes does not exceed the %d-byte prefix", octets, prefix)
			}
			blob := filepath.Join(store.directory, "objects", profile.ID, digest[:2], digest)
			if damage == "missing" {
				if err := os.Remove(blob); err != nil {
					t.Fatal(err)
				}
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root reads a mode 000 file")
				}
				if err := os.Chmod(blob, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(blob, 0o600) })
			}
			prepared, err := mail.PrepareQuery(mail.Query{Text: "foobar", MailboxRef: "inbox", MaxBytes: octets - 1})
			if err != nil {
				t.Fatal(err)
			}
			page, err := reader.SearchMessages(t.Context(), prepared)
			if err != nil || page.Coverage.SourcesComplete || page.Coverage.ScannedBytes > prefix {
				t.Fatalf("%s source: coverage %+v, error %v; want a degraded page within the prefix", damage, page.Coverage, err)
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := reader.searchSourceBytes(canceled, mirrorSearchSource{account: profile.ID, hash: digest, stamp: stamp, octets: octets}); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled stamp check = %v, want context.Canceled", err)
			}
		})
	}
}

// mirrorStoredSearchQueries covers each header field, the separator and NUL
// fallbacks, flag filters and their combinations.
func mirrorStoredSearchQueries() []mail.Query {
	yes, no := true, false
	return []mail.Query{
		{}, {Sender: "ana"}, {Sender: "ñúñez"}, {Sender: "quoted.local@"}, {Sender: "example"}, {Sender: "nobody"},
		{Sender: "nul"}, {Sender: "broken"}, {Recipient: "bob"}, {Recipient: "zoë"}, {Recipient: "dora"}, {Recipient: "carl@"},
		{Recipient: "nobody"}, {Subject: "grüße"}, {Subject: "äpfel"}, {Subject: "report"}, {Subject: "partial"},
		{Subject: "line\nbreak"}, {Subject: "line"}, {Subject: "nothing"}, {Sender: "example", Subject: "report"},
		{Sender: "partial", Recipient: "nobody"}, {Read: &yes}, {Read: &no}, {Flagged: &yes}, {Flagged: &no},
		{Read: &yes, Flagged: &yes}, {Sender: "example", Read: &no}, {Subject: "partial", Flagged: &yes},
	}
}

// seedMirrorStoredSearchFixture writes headers that exercise every stored
// search column and flag bit; it returns the number of rows.
func seedMirrorStoredSearchFixture(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox) int {
	t.Helper()
	date := int64(1_700_000_000)
	fixtures := []struct {
		header  string
		partial bool
		flags   []string
	}{
		{"From: =?UTF-8?Q?Ana_=C3=91=C3=BA=C3=B1ez?= <ana@example.com>\r\nTo: Bob <bob@example.com>\r\nSubject: =?UTF-8?Q?Gr=C3=BC=C3=9Fe?= aus Köln\r\n\r\n", false, []string{`\Seen`}},
		{"From: \"quoted.local\"@example.com\r\nTo: =?UTF-8?Q?Zo=C3=AB?= <zoe@example.com>, carl@example.com\r\nCc: Dora <dora@example.com>\r\nSubject: =?UTF-8?B?w4RwZmVs?=\r\n\r\n", false, []string{`\SEEN`, `\Flagged`}},
		{"From: <<broken\r\nTo: bob@example.com\r\nSubject: Report\r\n\r\n", false, []string{"$Label"}},
		{"From: Partial <p@example.com>\r\nSubject: Partial\r\n\r\n", true, []string{`\Flagged`}},
		{"From: Lines <l@example.com>\r\nSubject: =?UTF-8?Q?line=0Abreak?=\r\n\r\n", false, nil},
		{"From: =?UTF-8?Q?nul=00name?= <n@example.com>\r\nSubject: Report\r\n\r\n", false, []string{`\seen`}},
		{"From: Gone <gone@example.com>\r\nSubject: Report\r\n\r\n", false, []string{`\Deleted`, `\Seen`}},
		{"From: Bcc <b@example.com>\r\nTo: ,,,@@\r\nBcc: Dora <dora@example.com>\r\nSubject: Report\r\n\r\n", false, []string{`\Answered`}},
		{"no header separator", false, nil},
	}
	headers := make([]LinuxMirrorHeader, 0, len(fixtures))
	for index, fixture := range fixtures {
		received := date - int64(index)
		headers = append(headers, LinuxMirrorHeader{UID: uint32(index + 1), InternalDate: &received, Headers: []byte(fixture.header),
			HeaderPartial: fixture.partial, Flags: fixture.flags, MessageID: fmt.Sprintf("<stored-%d@example.invalid>", index)})
	}
	if err := store.CommitInventory(t.Context(), box, headers, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	return len(fixtures)
}

// mirrorStoredSearchResults runs every query and the mailbox totals and
// renders their results, coverage and order.
func mirrorStoredSearchResults(t *testing.T, store *LinuxMirror, reader *LinuxReadGateway, account string) []string {
	t.Helper()
	var results []string
	for _, query := range mirrorStoredSearchQueries() {
		query.ExactCount = true
		page := runMirrorFixtureSearch(t, reader, query)
		refs := make([]string, 0, len(page.Messages))
		for _, message := range page.Messages {
			refs = append(refs, message.Summary.Subject+"|"+message.Summary.MessageID)
		}
		// Read and Flagged are pointers; print their values, not addresses.
		read, flagged := query.Read, query.Flagged
		query.Read, query.Flagged = nil, nil
		results = append(results, fmt.Sprintf("%+v read=%s flagged=%s: %v %+v", query, mirrorOptionalBool(read),
			mirrorOptionalBool(flagged), refs, page.Coverage))
	}
	totals, err := store.mailboxTotalsForCatalog(t.Context(), account, []mirrorCatalogEntry{{ServerName: "INBOX", Selectable: true, Selected: true}})
	if err != nil {
		t.Fatal(err)
	}
	return append(results, fmt.Sprintf("totals %+v", totals))
}

func mirrorOptionalBool(value *bool) string {
	if value == nil {
		return "any"
	}
	return strconv.FormatBool(*value)
}

func countMirrorRowsWithoutFold(t *testing.T, store *LinuxMirror) int {
	t.Helper()
	var count int
	if err := store.database.QueryRowContext(t.Context(), `SELECT count(*) FROM mirror_memberships WHERE search_version IS NOT ?`,
		mirrorSearchFoldVersion).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Stored search columns return the results, coverage and order of the
// per-row evaluation, for all rows stored, none stored and a mix.
func TestLinuxMirrorStoredSearchColumnsMatchPerRowEvaluation(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	rows := seedMirrorStoredSearchFixture(t, store, box)
	if count := countMirrorRowsWithoutFold(t, store); count != 0 {
		t.Fatalf("%d of %d written rows lack the stored columns", count, rows)
	}
	var unstored int
	if err := store.database.QueryRowContext(t.Context(), `SELECT count(*) FROM mirror_memberships WHERE search_state & ? <> 0`,
		mirrorSearchUnstored).Scan(&unstored); err != nil || unstored != 1 {
		t.Fatalf("rows marked unstored: %d, %v; want the NUL sender", unstored, err)
	}
	stored := mirrorStoredSearchResults(t, store, reader, profile.ID)
	for _, mode := range []struct{ name, filter string }{{"no row stored", "1"}, {"odd rows stored", "uid % 2 = 0"}} {
		if _, err := store.database.ExecContext(t.Context(), "UPDATE mirror_memberships SET search_version = NULL WHERE "+mode.filter); err != nil {
			t.Fatal(err)
		}
		if evaluated := mirrorStoredSearchResults(t, store, reader, profile.ID); !slices.Equal(evaluated, stored) {
			t.Fatalf("%s differs from all rows stored:\n%s\nwant\n%s", mode.name, strings.Join(evaluated, "\n"), strings.Join(stored, "\n"))
		}
		if _, err := store.backfillMirrorSearchColumns(t.Context(), profile.ID, 1); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.ContainsFunc(stored, func(result string) bool { return strings.Contains(result, "Grüße aus Köln") }) {
		t.Fatalf("the fixture matched no non-ASCII subject:\n%s", strings.Join(stored, "\n"))
	}
}

// revertMirrorPairsDrop returns a store to the schema 16 shape, with the
// unused column set as schema 15 left it for recorded documents.
func revertMirrorPairsDrop(t *testing.T, database *sql.DB) {
	t.Helper()
	for _, statement := range []string{"ALTER TABLE mirror_search_documents ADD COLUMN pairs INTEGER NOT NULL DEFAULT 0 CHECK (pairs IN (0, 1))",
		"UPDATE mirror_search_documents SET pairs = 1", "PRAGMA user_version = 16"} {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// revertMirrorSearchTail returns a store to the schema 15 shape.
func revertMirrorSearchTail(t *testing.T, database *sql.DB) {
	t.Helper()
	revertMirrorPairsDrop(t, database)
	for _, statement := range []string{"DROP TABLE mirror_search_vocab", "DROP INDEX mirror_search_documents_tail", "DROP INDEX mirror_search_documents_tail_last",
		"DROP INDEX mirror_search_documents_tail_pending", "ALTER TABLE mirror_search_documents DROP COLUMN tail",
		"CREATE TABLE mirror_search_pairs (pair TEXT PRIMARY KEY) STRICT, WITHOUT ROWID",
		"CREATE INDEX mirror_search_documents_pairs_pending ON mirror_search_documents(account_id) WHERE pairs = 0", "PRAGMA user_version = 15"} {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// revertMirrorSearchPairs returns a store to the schema 14 shape.
func revertMirrorSearchPairs(t *testing.T, database *sql.DB) {
	t.Helper()
	revertMirrorSearchTail(t, database)
	for _, statement := range []string{"DROP TABLE mirror_search_pairs", "DROP INDEX mirror_search_documents_pairs_pending", "DROP INDEX mirror_search_documents_complete",
		"ALTER TABLE mirror_search_documents DROP COLUMN pairs", "PRAGMA user_version = 14"} {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// revertMirrorSearchMarker returns a store to the schema 13 shape: the two
// partial source indexes and the page trigger that every marker change
// fires.
func revertMirrorSearchMarker(t *testing.T, database *sql.DB) {
	t.Helper()
	revertMirrorSearchPairs(t, database)
	columns := strings.Fields("mailbox_id uid_validity uid internal_date flags message_id provider_object_id headers source_hash raw_state parse_state index_generation present declared_octets header_partial")
	comparisons := make([]string, len(columns))
	for index, column := range columns {
		comparisons[index] = "OLD." + column + " IS NOT NEW." + column
	}
	for _, statement := range []string{
		"DROP TRIGGER mirror_sources_search_marker_UPDATE", "DROP INDEX mirror_memberships_source", "DROP INDEX mirror_memberships_search_marker",
		"CREATE INDEX mirror_memberships_retired_source ON mirror_memberships(account_id, source_hash) WHERE present = 0 AND source_hash IS NOT NULL",
		"CREATE INDEX mirror_memberships_search_source ON mirror_memberships(account_id, source_hash) WHERE present = 1",
		"DROP TRIGGER mirror_memberships_page_UPDATE",
		"CREATE TRIGGER mirror_memberships_page_UPDATE AFTER UPDATE ON mirror_memberships WHEN " + strings.Join(comparisons, " OR ") +
			" BEGIN UPDATE mirror_accounts SET search_revision=search_revision+1 WHERE id=NEW.account_id; END",
		"PRAGMA user_version = 13",
	} {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// dropMirrorSearchColumns returns a store to the schema 11 shape.
func dropMirrorSearchColumns(t *testing.T, database *sql.DB) {
	t.Helper()
	revertMirrorSearchMarker(t, database)
	statements := []string{"DROP TRIGGER mirror_memberships_search_columns_INSERT", "DROP TRIGGER mirror_memberships_search_columns_UPDATE",
		"DROP TRIGGER mirror_memberships_flag_bits_UPDATE", "DROP INDEX mirror_memberships_search_backfill"}
	for _, column := range []string{"search_version", "search_state", "search_sender", "search_subject", "search_recipients", "flag_bits"} {
		statements = append(statements, "ALTER TABLE mirror_memberships DROP COLUMN "+column)
	}
	for _, statement := range append(statements, "PRAGMA user_version = 11") {
		if _, err := database.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(statement, err)
		}
	}
}

// A changed flag list renews only the flag bits; only changed headers refold
// the search fields.
func TestLinuxMirrorFlagUpdateRenewsOnlyFlagBits(t *testing.T) {
	ctx := t.Context()
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	if err := store.CommitInventory(ctx, box, []LinuxMirrorHeader{{UID: 1, Headers: []byte("From: Old <old@example.org>\r\nSubject: Before\r\n\r\n"),
		Flags: []string{`\Seen`}}}, nil); err != nil {
		t.Fatal(err)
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
	parses := 0
	if err := connection.Raw(func(driver any) error {
		return driver.(*sqlite3.SQLiteConn).RegisterFunc(mirrorSearchFieldsSQL, func(raw []byte) (string, error) {
			parses++
			return mirrorSearchFields(raw)
		}, true)
	}); err != nil {
		t.Fatal(err)
	}
	columns := func() (int, string) {
		var bits int
		var subject string
		if err := connection.QueryRowContext(ctx, "SELECT flag_bits, search_subject FROM mirror_memberships WHERE uid = 1").Scan(&bits, &subject); err != nil {
			t.Fatal(err)
		}
		return bits, subject
	}
	for _, test := range []struct {
		name       string
		flags      []string
		wantBits   int
		wantParses int
	}{{"changed flags", []string{`\Flagged`, `\Deleted`}, 6, 0}, {"unchanged flags", []string{`\Flagged`, `\Deleted`}, 6, 0}} {
		parses = 0
		transaction, err := connection.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if current, err := updateMirrorMembershipFlags(ctx, transaction, box, 1, test.flags); err != nil || !current {
			t.Fatal(errors.Join(err, transaction.Rollback()))
		}
		if err := transaction.Commit(); err != nil {
			t.Fatal(err)
		}
		if bits, subject := columns(); bits != test.wantBits || subject != "before" || parses != test.wantParses {
			t.Fatalf("%s: bits %d, subject %q, header parses %d", test.name, bits, subject, parses)
		}
	}
	parses = 0
	if _, err := connection.ExecContext(ctx, "UPDATE mirror_memberships SET headers = ? WHERE uid = 1",
		[]byte("From: New <new@example.org>\r\nSubject: After\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if bits, subject := columns(); bits != 6 || subject != "after" || parses != 1 {
		t.Fatalf("changed headers: bits %d, subject %q, header parses %d", bits, subject, parses)
	}
}

// A schema 11 store migrates, backfills in bounded runs that each leave the
// results unchanged, and new writes fill the columns at once.
func TestLinuxMirrorSearchColumnsMigrateAndBackfillInBoundedRuns(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	rows := seedMirrorStoredSearchFixture(t, store, box)
	for first := rows + 1; first <= 2*mirrorSearchBackfillBatch+rows; first += LinuxMirrorInventoryBatch {
		headers := make([]LinuxMirrorHeader, 0, LinuxMirrorInventoryBatch)
		for uid := first; uid < first+LinuxMirrorInventoryBatch && uid <= 2*mirrorSearchBackfillBatch+rows; uid++ {
			headers = append(headers, LinuxMirrorHeader{UID: uint32(uid), Headers: []byte(fmt.Sprintf("From: Bulk %d <bulk@example.org>\r\nSubject: Bulk\r\n\r\n", uid)),
				MessageID: fmt.Sprintf("<bulk-%d@example.invalid>", uid)})
		}
		if err := store.CommitInventory(t.Context(), box, headers, nil); err != nil {
			t.Fatal(err)
		}
	}
	total := 2*mirrorSearchBackfillBatch + rows
	want := mirrorStoredSearchResults(t, store, reader, profile.ID)
	dropMirrorSearchColumns(t, store.database)
	migrated, err := OpenLinuxMirror(t.Context(), statepaths.Paths{Data: filepath.Dir(store.directory)}, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	var version int
	if err := store.database.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != mirrorSchemaVersion {
		t.Fatalf("migrated version %d, %v; want %d", version, err, mirrorSchemaVersion)
	}
	for _, wantPending := range []int{total, total - mirrorSearchBackfillBatch, total - 2*mirrorSearchBackfillBatch} {
		if pending := countMirrorRowsWithoutFold(t, store); pending != wantPending {
			t.Fatalf("%d rows lack the fold, want %d", pending, wantPending)
		}
		if results := mirrorStoredSearchResults(t, store, reader, profile.ID); !slices.Equal(results, want) {
			t.Fatalf("results with %d rows pending differ:\n%s\nwant\n%s", wantPending, strings.Join(results, "\n"), strings.Join(want, "\n"))
		}
		remaining, err := store.backfillMirrorSearchColumns(t.Context(), profile.ID, 1)
		if err != nil || remaining != (wantPending > mirrorSearchBackfillBatch) {
			t.Fatalf("bounded run with %d pending: remaining %t, %v", wantPending, remaining, err)
		}
	}
	if pending := countMirrorRowsWithoutFold(t, store); pending != 0 {
		t.Fatalf("%d rows still lack the fold", pending)
	}
	if results := mirrorStoredSearchResults(t, store, reader, profile.ID); !slices.Equal(results, want) {
		t.Fatalf("backfilled results differ:\n%s\nwant\n%s", strings.Join(results, "\n"), strings.Join(want, "\n"))
	}
	flags := []string{`\Flagged`}
	uid := uint32(total + 1)
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{{UID: uid, Headers: []byte("From: New <new@example.org>\r\n\r\n"),
		Flags: flags}}, nil); err != nil {
		t.Fatal(err)
	}
	var bits, foldVersion int
	if err := store.database.QueryRowContext(t.Context(), `SELECT flag_bits, search_version FROM mirror_memberships WHERE uid = ?`, uid).
		Scan(&bits, &foldVersion); err != nil || bits != 2 || foldVersion != mirrorSearchFoldVersion {
		t.Fatalf("a new row stored flag bits %d and fold %d, %v", bits, foldVersion, err)
	}
}

func mirrorHitFixtureMessage(subject string, date *int64, body string) searchCorpusMessage {
	return searchCorpusMessage{subject: subject, received: date, content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" + body + "\r\n"}
}

func indexMirrorFixtureAccount(t *testing.T, store *LinuxMirror, profile accounts.Account) {
	t.Helper()
	for {
		count, _, err := store.indexMirrorSearchBatch(t.Context(), profile, 0)
		if err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			return
		}
	}
}

// mirrorSearchPages pages through a search with the given hit limit.
func mirrorSearchPages(t *testing.T, reader *LinuxReadGateway, query mail.Query, hitLimit int) []mail.SearchPage {
	t.Helper()
	reader.searchHitLimit = hitLimit
	var pages []mail.SearchPage
	for range 50 {
		page := runMirrorFixtureSearch(t, reader, query)
		pages = append(pages, page)
		if page.NextCursor == "" {
			return pages
		}
		query.Cursor = page.NextCursor
	}
	t.Fatalf("search %+v did not finish paging", query)
	return nil
}

// The hit-driven start returns the pages of the date walk: the same results,
// order, cursors and coverage for one mailbox, several mailboxes of one
// account and several accounts, over messages without an index document, a
// damaged original, a differing file stamp, a partial document, a removed
// message and a stale index generation. A search across accounts returns the
// rows of every account merged by date, missing dates last.
func TestLinuxMirrorSearchHitStartMatchesDateWalk(t *testing.T) {
	ctx := t.Context()
	store, reader, a := seedLinuxReadStore(t)
	if err := reader.load(ctx); err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID = mirrorFixtureAccountB
	reader.profiles.Accounts = append(reader.profiles.Accounts, b)
	catalog, err := buildMirrorCatalog([]transport.MailboxInfo{{WireName: "INBOX", DisplayPath: []string{"INBOX"}}}, b.MailboxPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, b, catalog, 100); err != nil {
		t.Fatal(err)
	}
	boxes := []LinuxMirrorMailbox{mirrorFixtureMailbox(t, store, a.ID, "INBOX", 71), mirrorFixtureMailbox(t, store, a.ID, "Private Drafts", 72),
		mirrorFixtureMailbox(t, store, b.ID, "INBOX", 73)}
	// Every message holds "commonterm" and its own token, every third one
	// "rarity"; message 3 of each INBOX has no date.
	commit := func(box int, uid uint32, extra string) {
		t.Helper()
		date := int64(1000 + 3*int(uid) + box)
		received := &date
		if uid == 3 && box != 1 {
			received = nil
		}
		body := fmt.Sprintf("commonterm tok%d%dx", box, uid)
		if uid%3 == 0 {
			body += " rarity"
		}
		commitMirrorSearchFixture(t, store, boxes[box], uid, mirrorHitFixtureMessage(fmt.Sprintf("hit-%d-%d", box, uid), received, body+extra), true)
	}
	for box, count := range []uint32{9, 5, 7} {
		for uid := uint32(1); uid <= count; uid++ {
			extra := ""
			if box == 2 && uid == 6 {
				extra = " \x00" // a partial document
			}
			commit(box, uid, extra)
		}
	}
	indexMirrorFixtureAccount(t, store, a)
	indexMirrorFixtureAccount(t, store, b)
	// "wq" occurs only in this message without an index document.
	commit(0, 10, " rarity wq")
	commit(2, 8, " rarity")
	hash := func(box int, uid uint32) string {
		t.Helper()
		var digest string
		if err := store.database.QueryRowContext(ctx, "SELECT source_hash FROM mirror_memberships WHERE account_id = ? AND mailbox_id = ? AND uid = ?",
			boxes[box].AccountID, boxes[box].ID, uid).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE mirror_sources SET health = 'corrupt' WHERE account_id = ? AND sha256 = ?", []any{a.ID, hash(0, 6)}},
		{"UPDATE mirror_sources SET file_stamp = 'changed' WHERE account_id = ? AND sha256 = ?", []any{a.ID, hash(1, 3)}},
		{"UPDATE mirror_memberships SET present = 0 WHERE account_id = ? AND mailbox_id = ? AND uid = 9", []any{a.ID, boxes[0].ID}},
	} {
		if _, err := store.database.ExecContext(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	aref, err := mailref.EncodeAccount(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	bref, err := mailref.EncodeAccount(b.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The rare and absent terms take the hit-driven start; the frequent
	// term exceeds a small limit and keeps the date walk.
	transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var generation int64
	if err := transaction.QueryRowContext(ctx, "SELECT index_generation FROM mirror_identity").Scan(&generation); err != nil {
		t.Fatal(err)
	}
	// The stale count covers the present memberships of the scoped mailboxes
	// only: each mailbox has some, the others of the scope more.
	stale := func(boxes ...LinuxMirrorMailbox) int {
		t.Helper()
		count := 0
		for _, box := range boxes {
			var current int
			if err := transaction.QueryRowContext(ctx, `SELECT count(*) FROM mirror_memberships WHERE account_id = ? AND mailbox_id = ?
AND present = 1 AND index_generation <> ?`, box.AccountID, box.ID, generation).Scan(&current); err != nil {
				t.Fatal(err)
			}
			count += current
		}
		return count
	}
	all := stale(boxes...)
	drafts := stale(boxes[1])
	if drafts == 0 || stale(boxes[0]) == 0 || all <= drafts+1 {
		t.Fatalf("stale memberships per mailbox %d, %d, %d; want some in each, more elsewhere than in Drafts", stale(boxes[0]), drafts, stale(boxes[2]))
	}
	scope := func(boxes ...LinuxMirrorMailbox) string {
		ids := make([]string, len(boxes))
		for index, box := range boxes {
			ids[index] = strconv.FormatInt(box.ID, 10)
		}
		return "[" + strings.Join(ids, ",") + "]"
	}
	var common int
	if err := transaction.QueryRowContext(ctx, `SELECT count(*) FROM (`+mirrorSearchFTSDocuments+`)`, `"commonterm"`).Scan(&common); err != nil || common <= 8 {
		t.Fatalf("commonterm has %d hits, %v; want more than 8", common, err)
	}
	for _, test := range []struct {
		fts               string
		boxes             string
		hitLimit, staleLt int
		want              bool
	}{
		{`"rarity"`, scope(boxes...), mirrorSearchHitLimit, mirrorSearchStaleLimit, true},
		{`"absentterm"`, scope(boxes...), mirrorSearchHitLimit, mirrorSearchStaleLimit, true},
		{`"commonterm"`, scope(boxes...), 8, mirrorSearchStaleLimit, false},
		// With as many hits in the index as the limit, the count in the scope
		// decides, and Drafts holds only some of them.
		{`"commonterm"`, scope(boxes[1]), common, mirrorSearchStaleLimit, true},
		{"", scope(boxes...), mirrorSearchHitLimit, mirrorSearchStaleLimit, true},
		{"", scope(boxes...), mirrorSearchHitLimit, all, false},
		{"", scope(boxes...), mirrorSearchHitLimit, all + 1, true},
		{"", scope(boxes...), 0, mirrorSearchStaleLimit, false},
		// Stale memberships of other mailboxes of the scoped accounts do not
		// count against the limit.
		{"", scope(boxes[1]), mirrorSearchHitLimit, drafts + 1, true},
		{"", scope(boxes[1]), mirrorSearchHitLimit, drafts, false},
		{"", scope(boxes[0]), mirrorSearchHitLimit, stale(boxes[0]), false},
	} {
		hits := mirrorSearchHits{boxes: test.boxes, accounts: fmt.Sprintf("[%q,%q]", a.ID, b.ID), generation: generation}
		if test.fts != "" {
			hits.documents, hits.documentArgs = mirrorSearchFTSDocuments, []any{test.fts}
		}
		start, _, err := mirrorSearchHitStart(ctx, transaction, hits, test.hitLimit, test.staleLt)
		if err != nil || start != test.want {
			t.Fatalf("hit-driven start for %s in %s with limits %d and %d = %t, %v; want %t", test.fts, test.boxes, test.hitLimit, test.staleLt, start, err, test.want)
		}
	}
	// The documents of a short term are exactly the complete documents whose
	// folded text contains it, whether it occurs in a trigram or only at the
	// end, and a term with as many occurrences as the limit has none. The
	// occurrences at the end of a text count too.
	for _, term := range []string{"qz", "ü", "wq", "ra", "x", "r", "y", "ty", "z", "e"} {
		documents, documentArgs, err := mirrorSearchShortCandidates(ctx, transaction, term, fmt.Sprintf("[%q,%q]", a.ID, b.ID), 1<<30)
		if err != nil || documents == "" {
			t.Fatalf("documents of %q: %q, %v", term, documents, err)
		}
		if got, want := mirrorShortTermDocuments(t, transaction, documents, documentArgs), mirrorShortTermTruth(t, transaction, term); !maps.Equal(got, want) {
			t.Fatalf("documents of %q = %v, want %v", term, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
		instances := mirrorShortTermInstances(t, transaction, term)
		for _, limit := range []int{instances, instances + 1} {
			if documents, _, err := mirrorSearchShortCandidates(ctx, transaction, term, fmt.Sprintf("[%q]", a.ID), limit); err != nil || (documents != "") != (limit > instances) {
				t.Fatalf("documents of %q with %d occurrences at limit %d = %q, %v", term, instances, limit, documents, err)
			}
		}
	}
	if err := transaction.Rollback(); err != nil {
		t.Fatal(err)
	}
	var queries []mail.Query
	for _, scope := range []mail.Query{{AccountRef: aref, MailboxRef: "inbox"}, {AccountRef: aref}, {}} {
		for _, text := range []string{"rarity", "absentterm", "commonterm", "tok03x", "tok26x", "qz", "ü", "ra", "commonterm qz", "wq"} {
			for _, exact := range []bool{false, true} {
				query := scope
				query.Text, query.Limit, query.ExactCount = text, 2, exact
				queries = append(queries, query)
			}
		}
	}
	// merged returns the subjects of a search over both accounts as the
	// rows of each account's search sorted by date, missing dates last.
	merged := func(text string) []string {
		t.Helper()
		type row struct {
			date    sql.NullInt64
			rowid   int64
			subject string
		}
		var rows []row
		for _, ref := range []string{aref, bref} {
			for _, page := range mirrorSearchPages(t, reader, mail.Query{AccountRef: ref, Text: text, Limit: 100}, 0) {
				for _, message := range page.Messages {
					item := row{subject: message.Summary.Subject}
					if err := store.database.QueryRowContext(ctx, "SELECT internal_date, rowid FROM mirror_memberships WHERE message_id = ? AND present = 1",
						"<"+item.subject+"@example.invalid>").Scan(&item.date, &item.rowid); err != nil {
						t.Fatal(err)
					}
					rows = append(rows, item)
				}
			}
		}
		slices.SortFunc(rows, func(x, y row) int {
			if x.date.Valid != y.date.Valid {
				if x.date.Valid {
					return -1
				}
				return 1
			}
			if order := cmp.Compare(y.date.Int64, x.date.Int64); order != 0 {
				return order
			}
			return cmp.Compare(y.rowid, x.rowid)
		})
		subjects := make([]string, len(rows))
		for index, item := range rows {
			subjects[index] = item.subject
		}
		return subjects
	}
	for _, phase := range []string{"indexed", "stale generation"} {
		if phase == "stale generation" {
			if _, err := store.database.ExecContext(ctx, "UPDATE mirror_identity SET index_generation = index_generation + 1"); err != nil {
				t.Fatal(err)
			}
		}
		for _, query := range queries {
			walk := mirrorSearchPages(t, reader, query, 0)
			hits := mirrorSearchPages(t, reader, query, mirrorSearchHitLimit)
			if !reflect.DeepEqual(walk, hits) {
				t.Fatalf("%s: %+v: hit-driven start differs from the date walk:\n%+v\nwant\n%+v", phase, query, hits, walk)
			}
		}
		for _, text := range []string{"rarity", "commonterm", "ra"} {
			var subjects []string
			for _, page := range mirrorSearchPages(t, reader, mail.Query{Text: text, Limit: 2}, mirrorSearchHitLimit) {
				for _, message := range page.Messages {
					subjects = append(subjects, message.Summary.Subject)
				}
			}
			if want := merged(text); !slices.Equal(subjects, want) || len(want) < 5 {
				t.Fatalf("%s: search over both accounts for %s = %v, want %v", phase, text, subjects, want)
			}
		}
		page := mirrorSearchPages(t, reader, mail.Query{Text: "wq", Limit: 2}, mirrorSearchHitLimit)[0]
		if len(page.Messages) != 1 || page.Messages[0].Summary.Subject != "hit-0-10" {
			t.Fatalf("%s: wq, only in a message without an index document, found %+v", phase, page.Messages)
		}
	}
}

// Each statement that ends the qualification of an indexed message resets
// its search marker, so the hit-driven start still visits that message: the
// pages equal the date walk's for a term only in that message and for a term
// only in another message, whose coverage counts the visit.
func TestLinuxMirrorSearchMarkerFollowsInvalidations(t *testing.T) {
	target := mirrorHitFixtureMessage("target", nil, "commonterm zebracorn")
	blob := func(store *LinuxMirror, account, digest string) string {
		return filepath.Join(store.directory, "objects", account, digest[:2], digest)
	}
	touch := func(t *testing.T, path string) {
		t.Helper()
		changed := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, changed, changed); err != nil {
			t.Fatal(err)
		}
	}
	audit := func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox) {
		t.Helper()
		if _, err := store.database.ExecContext(t.Context(), `INSERT OR IGNORE INTO mirror_sync_progress
(account_id, mailbox_id, uid_validity, covered_uid_next, history_complete, highest_mod_sequence) VALUES (?, ?, ?, 5, 1, '0')`,
			box.AccountID, box.ID, box.UIDValidity); err != nil {
			t.Fatal(err)
		}
		if audited, err := store.auditMirrorBlobs(t.Context(), box); err != nil || audited == 0 {
			t.Fatalf("blob audit = %d sources, %v", audited, err)
		}
	}
	for _, site := range []struct {
		name  string
		act   func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, digest string)
		found bool
		// revision reports whether the action advances the account's
		// search revision.
		revision bool
	}{
		{"index failure of the original", func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, digest string) {
			var stamp string
			if err := store.database.QueryRowContext(t.Context(), "SELECT file_stamp FROM mirror_sources WHERE sha256 = ?", digest).Scan(&stamp); err != nil {
				t.Fatal(err)
			}
			if err := store.recordMirrorSearchSourceFailure(t.Context(), mirrorSearchSource{account: box.AccountID, hash: digest, stamp: stamp}, os.ErrPermission); err != nil {
				t.Fatal(err)
			}
		}, false, true},
		{"source commit with a new stamp", func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, digest string) {
			touch(t, blob(store, box.AccountID, digest))
			raw := searchCorpusRFC(target)
			if _, err := store.CommitSource(t.Context(), mirrorFixtureKey(box, 1), box.Revision, strings.NewReader(raw), int64(len(raw)), 0); err != nil {
				t.Fatal(err)
			}
		}, true, false},
		{"source audit with a renewed stamp", func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, digest string) {
			touch(t, blob(store, box.AccountID, digest))
			audit(t, store, box)
		}, true, false},
		{"source audit of a missing original", func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, digest string) {
			if err := os.Remove(blob(store, box.AccountID, digest)); err != nil {
				t.Fatal(err)
			}
			audit(t, store, box)
		}, false, true},
		{"index generation bump", func(t *testing.T, store *LinuxMirror, _ LinuxMirrorMailbox, _ string) {
			// The first transaction of a rebuild, before any document is
			// indexed again.
			if _, err := store.database.ExecContext(t.Context(), "UPDATE mirror_identity SET index_generation = index_generation + 1, search_revision = search_revision + 1"); err != nil {
				t.Fatal(err)
			}
		}, true, false},
		{"collection of the removed message", func(t *testing.T, store *LinuxMirror, box LinuxMirrorMailbox, _ string) {
			// The window [1, 2) observes uid 1 as removed.
			if err := store.commitSyncWindow(t.Context(), box, nil, 1, 2, mirrorSyncProgress{coveredUIDNext: 5, historyDone: true}); err != nil {
				t.Fatal(err)
			}
			paths, err := statepaths.Default()
			if err != nil {
				t.Fatal(err)
			}
			if deferred, err := store.collectAbsentMirrorSources(t.Context(), paths, box.AccountID, ""); err != nil || deferred != nil {
				t.Fatalf("collection = %+v, %v", deferred, err)
			}
		}, false, true},
	} {
		t.Run(site.name, func(t *testing.T) {
			ctx := t.Context()
			store, reader, profile := seedLinuxReadStore(t)
			box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
			commitMirrorSearchFixture(t, store, box, 1, target, true)
			for uid := uint32(2); uid <= 4; uid++ {
				date := int64(uid)
				commitMirrorSearchFixture(t, store, box, uid, mirrorHitFixtureMessage(fmt.Sprintf("other-%d", uid), &date, fmt.Sprintf("commonterm tok%dx", uid)), true)
			}
			indexMirrorFixtureAccount(t, store, profile)
			var digest string
			var revision int64
			marker := func() bool {
				t.Helper()
				var current bool
				if err := store.database.QueryRowContext(ctx, `SELECT COALESCE(source_hash, ''), m.index_generation = i.index_generation, a.search_revision
FROM mirror_memberships m CROSS JOIN mirror_identity i JOIN mirror_accounts a ON a.id = m.account_id WHERE m.uid = 1`).Scan(&digest, &current, &revision); err != nil {
					t.Fatal(err)
				}
				return current
			}
			if !marker() || digest == "" {
				t.Fatal("the target message is not indexed")
			}
			before := revision
			site.act(t, store, box, digest)
			if marker() {
				t.Fatal("the invalidating action kept the target's search marker")
			}
			if advanced := revision != before; advanced != site.revision {
				t.Fatalf("search revision %d -> %d, want advanced %t", before, revision, site.revision)
			}
			for _, text := range []string{"zebracorn", "tok3x"} {
				query := mail.Query{Text: text, Limit: 5}
				walk := mirrorSearchPages(t, reader, query, 0)
				hits := mirrorSearchPages(t, reader, query, mirrorSearchHitLimit)
				if !reflect.DeepEqual(walk, hits) {
					t.Fatalf("%s: hit-driven start differs from the date walk:\n%+v\nwant\n%+v", text, hits, walk)
				}
			}
			page := runMirrorFixtureSearch(t, reader, mail.Query{Text: "zebracorn", Limit: 5})
			if found := len(page.Messages) == 1; found != site.found {
				t.Fatalf("target found %t, want %t: %+v", found, site.found, page)
			}
		})
	}
}

// A mirror at schema 13 migrates to 14: the two partial source indexes give
// way to mirror_memberships_source, mirror_memberships_search_marker exists,
// and a marker that is set without a qualified document is reset once while
// a qualified one stays.
func TestLinuxMirrorSearchMarkerMigration(t *testing.T) {
	ctx := t.Context()
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for uid := uint32(1); uid <= 3; uid++ {
		date := int64(uid)
		commitMirrorSearchFixture(t, store, box, uid, mirrorHitFixtureMessage(fmt.Sprintf("migrated-%d", uid), &date, fmt.Sprintf("commonterm tok%dx", uid)), true)
	}
	indexMirrorFixtureAccount(t, store, profile)
	commitMirrorSearchFixture(t, store, box, 4, mirrorHitFixtureMessage("unindexed", nil, "commonterm"), true)
	revertMirrorSearchMarker(t, store.database)
	// Under schema 13 a renewed stamp kept the marker; uid 4 has no document.
	for _, statement := range []string{"UPDATE mirror_sources SET file_stamp = 'renewed' WHERE sha256 = (SELECT source_hash FROM mirror_memberships WHERE uid = 2)",
		"UPDATE mirror_memberships SET parse_state = 'complete', index_generation = (SELECT index_generation FROM mirror_identity) WHERE uid = 4"} {
		if _, err := store.database.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	var version int
	var indexes, markers string
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, `SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_schema
WHERE type IN ('index', 'trigger') AND name IN ('mirror_memberships_retired_source', 'mirror_memberships_search_source',
'mirror_memberships_source', 'mirror_memberships_search_marker', 'mirror_sources_search_marker_UPDATE') ORDER BY name)`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, `SELECT group_concat(m.uid || ':' || (m.index_generation = i.index_generation), ',')
FROM (SELECT uid, index_generation FROM mirror_memberships ORDER BY uid) m CROSS JOIN mirror_identity i`).Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if version != mirrorSchemaVersion || indexes != "mirror_memberships_search_marker,mirror_memberships_source,mirror_sources_search_marker_UPDATE" ||
		markers != "1:1,2:0,3:1,4:0" {
		t.Fatalf("migrated version %d with objects %s and current markers %s", version, indexes, markers)
	}
}

// The stale and hit counts of the hit-driven start stop at their read bounds
// of mirrorSearchStaleReadFactor x limit and mirrorSearchHitReadLimit, so
// stale memberships and hits of other mailboxes bound their cost without
// counting against the scoped mailboxes below those bounds.
func TestLinuxMirrorSearchHitStartReadBounds(t *testing.T) {
	ctx := t.Context()
	store, _, profile := seedLinuxReadStore(t)
	inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	date := int64(1000)
	commitMirrorSearchFixture(t, store, inbox, 1, mirrorHitFixtureMessage("indexed", &date, "indexed"), true)
	indexMirrorFixtureAccount(t, store, profile)
	const unindexed = mirrorSearchStaleReadFactor + 1
	for uid := uint32(1); uid <= unindexed; uid++ {
		commitMirrorSearchFixture(t, store, drafts, uid, mirrorHitFixtureMessage(fmt.Sprintf("draft-%d", uid), &date, "draft"), true)
	}
	check := func(phase, fts string, cases []struct {
		boxes                string
		hitLimit, staleLimit int
		want                 bool
	}) {
		t.Helper()
		transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var generation int64
		err = transaction.QueryRowContext(ctx, "SELECT index_generation FROM mirror_identity").Scan(&generation)
		for _, test := range cases {
			if err != nil {
				break
			}
			var start bool
			hits := mirrorSearchHits{boxes: test.boxes, accounts: fmt.Sprintf("[%q]", profile.ID), generation: generation}
			if fts != "" {
				hits.documents, hits.documentArgs = mirrorSearchFTSDocuments, []any{fts}
			}
			start, _, err = mirrorSearchHitStart(ctx, transaction, hits, test.hitLimit, test.staleLimit)
			if err == nil && start != test.want {
				err = fmt.Errorf("%s: hit-driven start in %s with limits %d and %d = %t, want %t", phase, test.boxes, test.hitLimit, test.staleLimit, start, test.want)
			}
		}
		if err := errors.Join(err, transaction.Rollback()); err != nil {
			t.Fatal(err)
		}
	}
	inboxScope, draftsScope := fmt.Sprintf("[%d]", inbox.ID), fmt.Sprintf("[%d]", drafts.ID)
	check("stale", "", []struct {
		boxes                string
		hitLimit, staleLimit int
		want                 bool
	}{
		{inboxScope, mirrorSearchHitLimit, 1, false},
		{inboxScope, mirrorSearchHitLimit, 2, true},
		{draftsScope, mirrorSearchHitLimit, 2, false},
		{draftsScope, mirrorSearchHitLimit, unindexed + 1, true},
	})
	// Indexed, the drafts become hits of "draft" outside INBOX: below the hit
	// read bound of mirrorSearchHitReadLimit they do not count against INBOX,
	// at it they decide for the date walk: limit 4 reads 5 hits, limit 5
	// reads 6.
	indexMirrorFixtureAccount(t, store, profile)
	check("hits", `"draft"`, []struct {
		boxes                string
		hitLimit, staleLimit int
		want                 bool
	}{
		{inboxScope, unindexed - 1, mirrorSearchStaleLimit, false},
		{inboxScope, unindexed, mirrorSearchStaleLimit, true},
		{draftsScope, unindexed, mirrorSearchStaleLimit, false},
		{draftsScope, unindexed + 1, mirrorSearchStaleLimit, true},
	})
}

// The tail is the last two code points of the folded text, all of it when
// shorter. Folding the whole text first matters where normalization joins
// the last characters: the folded last two raw characters would keep one
// character too few.
func TestLinuxMirrorSearchTail(t *testing.T) {
	for _, test := range []struct{ name, text, want string }{
		{"empty", "", ""},
		{"one character", "Q", "q"},
		{"two characters", "Qy", "qy"},
		{"ascii", "commonterm QZ", "qz"},
		{"non-ascii", "grüße aus kÖln", "ln"},
		{"combining accent", "café", "fé"},
		{"two combining sequences", "ZéÉ", "éé"},
	} {
		if got := mirrorSearchTail(foldSearchText(test.text)); got != test.want {
			t.Fatalf("%s: tail of %q = %q, want %q", test.name, test.text, got, test.want)
		}
		raw := []rune(test.text)
		if cut := foldSearchText(string(raw[max(len(raw)-2, 0):])); strings.Contains(test.name, "combining") && cut == test.want {
			t.Fatalf("%s: the folded raw cut %q equals the tail, so the case proves nothing", test.name, cut)
		}
	}
}

// The texts and tails of TestLinuxMirrorSearchTailMigrateAndBackfill.
var mirrorTailFixture = []struct{ body, tail string }{
	{"commonterm tok1x", "1x"},
	{"commonterm tok2x qz", "qz"},
	{"commonterm tok3x café", "fé"},
	{"commonterm tok4x ZéÉ", "éé"},
}

// A search of several terms reads only the documents that hold every rare
// short term and, while they are few, its longer terms, whatever the order of
// the terms and whether it starts from its hits or walks the dates; it finds
// the same messages either way. The messages without a current index entry
// stay candidates.
func TestLinuxMirrorSearchChoosesRareTerm(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	const messages, unindexed = 12, 3
	commit := func(uid uint32, extra string) {
		t.Helper()
		date := int64(uid)
		commitMirrorSearchFixture(t, store, box, uid, mirrorHitFixtureMessage(fmt.Sprintf("choice-%d", uid), &date, "commonterm rent"+extra+" end"), true)
	}
	// Every message holds "commonterm" and "re"; the rare terms meet only in
	// the oldest one.
	for uid := uint32(1); uid <= messages; uid++ {
		commit(uid, map[uint32]string{1: " qz ŧ midterm", 2: " qz", 3: " ŧ midterm", 4: " midterm"}[uid])
	}
	indexMirrorFixtureAccount(t, store, profile)
	for uid := uint32(messages + 1); uid <= messages+unindexed; uid++ {
		commit(uid, map[uint32]string{messages + 1: " qz"}[uid])
	}
	aref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()
	const all = 1 << 30
	frequent := mirrorShortTermInstances(t, transaction, "re")
	if rare := mirrorShortTermInstances(t, transaction, "qz"); rare == 0 || rare >= frequent {
		t.Fatalf("qz has %d vocabulary instances and re %d; want some, and fewer", rare, frequent)
	}
	const unfiltered, every = "no filter", "1 2 3 4 5 6 7 8 9 10 11 12"
	for _, test := range []struct {
		text                  string
		short                 bool
		longLimit, shortLimit int
		messages              string // the UIDs of the chosen documents
	}{
		{"qz re", true, all, frequent, "1 2"},
		{"re qz", true, all, frequent, "1 2"},
		{"re", true, all, frequent, unfiltered},
		{"re", true, all, frequent + 1, every},
		{"re qz", true, all, frequent + 1, "1 2"},
		{"ŧ re", true, all, frequent, "1 3"},
		{"ŧ qz", true, all, frequent, "1"},
		{"qz ŧ", true, all, frequent, "1"},
		// The longer terms take part only while they are few.
		{"midterm qz", true, 4, frequent, "1"},
		{"qz midterm", true, 4, frequent, "1"},
		{"midterm qz", true, 3, frequent, "1 2"},
		{"commonterm qz", true, messages + 1, frequent, "1 2"},
		{"commonterm qz", true, messages, frequent, "1 2"},
		{"qz commonterm re", true, messages, frequent, "1 2"},
		{"commonterm re", true, messages, frequent, every},
		{"commonterm", true, messages, frequent, every},
		{"commonterm midterm re", true, messages, frequent, "1 3 4"},
		{"commonterm midterm qz", true, messages, frequent, "1"},
		// Before schema 16 no short term has documents.
		{"midterm qz", false, all, frequent, "1 3 4"},
		{"qz", false, messages, frequent, unfiltered},
	} {
		documents, args, err := mirrorSearchDocuments(ctx, transaction, normalizedSearchTerms(test.text), test.short, fmt.Sprintf("[%q]", profile.ID), test.longLimit, test.shortLimit)
		chosen := unfiltered
		if err == nil && documents != "" {
			err = transaction.QueryRowContext(ctx, `SELECT COALESCE(group_concat(uid, ' '), '') FROM (SELECT m.uid FROM (`+documents+`) x
JOIN mirror_search_documents d ON d.id = x.id JOIN mirror_memberships m ON m.account_id = d.account_id AND m.source_hash = d.source_hash ORDER BY m.uid)`, args...).Scan(&chosen)
		}
		if err != nil || chosen != test.messages {
			t.Fatalf("documents of %q with limits %d and %d belong to messages %q, %v; want %q", test.text, test.longLimit, test.shortLimit, chosen, err, test.messages)
		}
	}
	many := strings.Fields("a b c d e f g h i j ab cd xyz \x00a")
	if got, want := mirrorSearchShortTerms(many), strings.Fields("ab cd a b c d e f"); !slices.Equal(got, want) {
		t.Fatalf("short terms of %q = %q, want %q", many, got, want)
	}
	if err := transaction.Rollback(); err != nil {
		t.Fatal(err)
	}
	subjects := func(pages []mail.SearchPage) []string {
		var found []string
		for _, page := range pages {
			for _, message := range page.Messages {
				found = append(found, message.Summary.Subject)
			}
		}
		return found
	}
	for _, test := range []struct {
		text       string
		want       []string
		candidates int
	}{
		{"commonterm qz", []string{"choice-13", "choice-2", "choice-1"}, 2 + unindexed},
		{"qz commonterm", []string{"choice-13", "choice-2", "choice-1"}, 2 + unindexed},
		{"re qz", []string{"choice-13", "choice-2", "choice-1"}, 2 + unindexed},
		{"commonterm midterm qz", []string{"choice-1"}, 1 + unindexed},
		{"ŧ qz", []string{"choice-1"}, 1 + unindexed},
		{"qz ŧ", []string{"choice-1"}, 1 + unindexed},
	} {
		query := mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: test.text, Limit: 20}
		// Without a hit-driven start, because it is off or because too many
		// messages are unindexed, the same documents filter the date walk.
		for _, start := range []struct{ hits, stale int }{{mirrorSearchHitLimit, mirrorSearchStaleLimit}, {0, mirrorSearchStaleLimit}, {mirrorSearchHitLimit, 1}} {
			reader.searchStaleLimit, reader.searchLongLimit, reader.searchShortLimit = start.stale, messages, frequent
			pages := mirrorSearchPages(t, reader, query, start.hits)
			if found := subjects(pages); len(pages) != 1 || !slices.Equal(found, test.want) || pages[0].Coverage.CandidateMessages != test.candidates ||
				pages[0].Coverage.Backend != "linux_fts5" || pages[0].Coverage.CandidateMessagesExact || !pages[0].Coverage.Complete {
				t.Fatalf("%s with start limits %+v found %v among %+v; want %v among %d candidates", test.text, start, found, pages[0].Coverage, test.want, test.candidates)
			}
		}
		// With the longer terms always taking part the search finds the same.
		reader.searchStaleLimit, reader.searchLongLimit, reader.searchShortLimit = mirrorSearchStaleLimit, all, frequent
		if found := subjects(mirrorSearchPages(t, reader, query, mirrorSearchHitLimit)); !slices.Equal(found, test.want) {
			t.Fatalf("%s with the documents of its longer terms found %v, want %v", test.text, found, test.want)
		}
	}
	// A frequent short term alone reads every message and counts it exactly.
	reader.searchShortLimit = frequent
	if page := mirrorSearchPages(t, reader, mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: "re", Limit: 20}, mirrorSearchHitLimit)[0]; page.Coverage.Backend != "linux_mirror" ||
		!page.Coverage.CandidateMessagesExact || page.Coverage.CandidateMessages != messages+unindexed || len(page.Messages) != messages+unindexed {
		t.Fatalf("re found %d messages among %+v", len(page.Messages), page.Coverage)
	}
}

// A search for very frequent terms reads the newest messages before the index
// hits of its terms. Its pages equal those of the walk that reads only the
// hits, in results, order, cursors and coverage, wherever the first stage
// ends: over indexed messages that lack one of the terms, messages without an
// index entry, and missing and equal dates.
func TestLinuxMirrorSearchNewestFirstMatchesFilteredWalk(t *testing.T) {
	ctx := t.Context()
	store, reader, a := seedLinuxReadStore(t)
	if err := reader.load(ctx); err != nil {
		t.Fatal(err)
	}
	b := a
	b.ID = mirrorFixtureAccountB
	reader.profiles.Accounts = append(reader.profiles.Accounts, b)
	catalog, err := buildMirrorCatalog([]transport.MailboxInfo{{WireName: "INBOX", DisplayPath: []string{"INBOX"}}}, b.MailboxPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, b, catalog, 100); err != nil {
		t.Fatal(err)
	}
	boxes := []LinuxMirrorMailbox{mirrorFixtureMailbox(t, store, a.ID, "INBOX", 71), mirrorFixtureMailbox(t, store, a.ID, "Private Drafts", 72),
		mirrorFixtureMailbox(t, store, b.ID, "INBOX", 73)}
	// The MATCH expression of nine terms leaves out the eighth, "manyhh".
	const many = "manyaa manybb manycc manydd manyee manyff manygg manyhh manylongest"
	// In each mailbox the newest message, the last of those without a date and
	// one between them lack the terms but have an index entry; message 5 lacks
	// them without one.
	lacking, unindexed := []uint32{4, 5, 10, 13}, []uint32{5, 6, 11, 12}
	commit := func(box int, uid uint32) {
		t.Helper()
		date := int64(1000 + uid/2)
		received := &date
		if uid == 4 || uid == 7 {
			received = nil
		}
		body := "plain"
		if !slices.Contains(lacking, uid) {
			body += " commonterm " + strings.Replace(many, " manyhh", "", 1)
		}
		if uid%3 == 0 {
			body += " re manyhh"
		}
		message := mirrorHitFixtureMessage(fmt.Sprintf("newest-%d-%d", box, uid), received, body)
		if uid%4 == 1 {
			message.content = "Content-Type: multipart/mixed; boundary=edge\r\n\r\n--edge\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + body +
				"\r\n--edge\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=data.bin\r\n\r\ndata\r\n--edge--\r\n"
		}
		commitMirrorSearchFixture(t, store, boxes[box], uid, message, true)
	}
	for _, indexed := range []bool{true, false} {
		for box := range boxes {
			for uid := uint32(1); uid <= 13; uid++ {
				if slices.Contains(unindexed, uid) != indexed {
					commit(box, uid)
				}
			}
		}
		if indexed {
			indexMirrorFixtureAccount(t, store, a)
			indexMirrorFixtureAccount(t, store, b)
		}
	}
	aref, err := mailref.EncodeAccount(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	const hitLimit = 4
	attached := true
	// The short term and the count of the longer ones never narrow these
	// searches, so every one takes the documents of its longer terms.
	reader.searchLongLimit, reader.searchShortLimit, reader.searchShortSharedLimit = 1, 1, 0
	texts := []mail.Query{{Text: "commonterm"}, {Text: "commonterm re"}, {Text: many}, {Text: "commonterm", HasAttachment: &attached}}
	for _, query := range texts {
		var matched int
		if err := store.database.QueryRowContext(ctx, `SELECT count(*) FROM (`+mirrorSearchFTSDocuments+`)`,
			mirrorSearchFTSExpression(normalizedSearchTerms(query.Text))).Scan(&matched); err != nil || matched < mirrorSearchHitReadLimit(hitLimit) {
			t.Fatalf("%q has %d hits, %v; want at least %d", query.Text, matched, err, mirrorSearchHitReadLimit(hitLimit))
		}
	}
	bounds := []struct{ messages, bytes int }{{1, 1 << 20}, {5, 1 << 20}, {1000, 1 << 20}, {1000, 600}}
	compare := func(query mail.Query) []mail.SearchPage {
		t.Helper()
		reader.searchNewestMessages = 0
		want := mirrorSearchPages(t, reader, query, hitLimit)
		for _, bound := range bounds {
			reader.searchNewestMessages, reader.searchNewestBytes = bound.messages, bound.bytes
			if got := mirrorSearchPages(t, reader, query, hitLimit); !reflect.DeepEqual(got, want) {
				t.Fatalf("%+v with a first stage of %+v:\n%+v\nwant\n%+v", query, bound, got, want)
			}
		}
		return want
	}
	for _, scope := range []mail.Query{{AccountRef: aref, MailboxRef: "inbox"}, {AccountRef: aref}, {}} {
		for _, text := range texts {
			query := scope
			query.Text, query.HasAttachment, query.Limit = text.Text, text.HasAttachment, 100
			whole := compare(query)
			hits := len(whole[0].Messages)
			if len(whole) != 1 || hits < 2 || whole[0].Coverage.Backend != "linux_fts5" || hits >= whole[0].Coverage.CandidateMessages {
				t.Fatalf("%+v found %d messages among %+v; want some candidates that do not match", query, hits, whole[0].Coverage)
			}
			// A page that holds exactly the hits continues only for a further
			// candidate.
			query.Limit = hits
			compare(query)
			query.Limit, query.ExactCount = 2, true
			compare(query)
			query.ExactCount, query.MaxMessages = false, 3
			compare(query)
			// One page reads one or two of the originals without an index entry.
			query.MaxMessages, query.MaxBytes = 0, 1200
			if pages := compare(query); len(pages) < 2 {
				t.Fatalf("%+v fits one page: %+v", query, pages)
			}
		}
	}
	// The first stage decides by the stored text and not by the index: without
	// the term in the text only the messages without an index entry are left.
	if _, err := store.database.ExecContext(ctx, `UPDATE mirror_search_documents SET original = replace(original, 'manyaa', 'onlytext')`); err != nil {
		t.Fatal(err)
	}
	for _, messages := range []int{0, 1000} {
		reader.searchNewestMessages, reader.searchNewestBytes = messages, 1<<20
		page := mirrorSearchPages(t, reader, mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: "manyaa", Limit: 100}, hitLimit)[0]
		if onlyUnindexed := page.Coverage.CandidateMessages == len(unindexed); onlyUnindexed != (messages > 0) {
			t.Fatalf("a first stage of %d messages left %d candidates, of which %d have no index entry", messages, page.Coverage.CandidateMessages, len(unindexed))
		}
	}
}

// A search for short terms with too many occurrences for a filter reads the
// newest messages as before. When they do not end its page, the documents that
// hold every term within its share of a higher bound narrow the rest, by a
// start from them or by a filter of the date walk, whatever the order of the
// terms. It finds the same messages in the same order and reads fewer.
func TestLinuxMirrorSearchShortTermsBeyondNewest(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	const messages = 14
	// Every message repeats "re"; all but 14 and 5 hold "commonterm". Message
	// 4 has no date and is therefore the last one.
	held := map[uint32]string{1: "wj kf", 2: "wj qz ty", 3: "wj", 4: "wj", 5: "wj", 6: "wj", 14: "kf"}
	repeats := map[string]int{"wj": 2, "kf": 6, "qz": 40, "ty": 150, "vx": 6}
	commit := func(box LinuxMirrorMailbox, uid uint32, name, terms string) {
		t.Helper()
		date := int64(1000 + uid)
		received := &date
		if uid == 4 {
			received = nil
		}
		body := strings.Repeat("re ", 20)
		if uid != 14 && uid != 5 {
			body += "commonterm "
		}
		for term := range strings.FieldsSeq(terms) {
			body += strings.Repeat(term+" ", repeats[term])
		}
		commitMirrorSearchFixture(t, store, box, uid, mirrorHitFixtureMessage(fmt.Sprintf("%s-%d", name, uid), received, body+"end"), true)
	}
	unindexed := []uint32{3, 13}
	for uid := uint32(1); uid <= messages; uid++ {
		if !slices.Contains(unindexed, uid) {
			commit(inbox, uid, "inbox", held[uid])
		}
	}
	for uid := uint32(1); uid <= 6; uid++ {
		commit(drafts, uid, "drafts", "vx")
	}
	indexMirrorFixtureAccount(t, store, profile)
	for _, uid := range unindexed {
		commit(inbox, uid, "inbox", held[uid])
	}
	aref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Every short term is beyond the first bound. Alone each but "re" is
	// within the shared one, and beside a second term "ty" is not.
	const firstLimit, sharedLimit, newest = 5, 200, 3
	transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for term, want := range map[string][2]int{"wj": {firstLimit, sharedLimit / 2}, "kf": {firstLimit, sharedLimit / 2}, "qz": {firstLimit, sharedLimit / 2},
		"vx": {firstLimit, sharedLimit / 2}, "ty": {sharedLimit / 2, sharedLimit}, "re": {sharedLimit, 1 << 30}} {
		if instances := mirrorShortTermInstances(t, transaction, term); instances < want[0] || instances >= want[1] {
			t.Fatalf("%s has %d vocabulary instances, want %d to %d", term, instances, want[0], want[1]-1)
		}
	}
	if err := transaction.Rollback(); err != nil {
		t.Fatal(err)
	}
	reader.searchLongLimit, reader.searchShortLimit = 1, firstLimit
	today := func(query mail.Query, hitLimit int) []mail.SearchPage {
		t.Helper()
		reader.searchNewestMessages, reader.searchShortSharedLimit = 0, 0
		return mirrorSearchPages(t, reader, query, hitLimit)
	}
	narrowed := func(query mail.Query, hitLimit, newest int) []mail.SearchPage {
		t.Helper()
		reader.searchNewestMessages, reader.searchShortSharedLimit = newest, sharedLimit
		return mirrorSearchPages(t, reader, query, hitLimit)
	}
	subjects := func(pages []mail.SearchPage) []string {
		var found []string
		for _, page := range pages {
			for _, message := range page.Messages {
				found = append(found, message.Summary.Subject)
			}
		}
		return found
	}
	// With startLimit every chosen term starts from its documents, with
	// walkLimit those of more than one message filter the date walk.
	const startLimit, walkLimit = 8, 2
	for _, test := range []struct {
		text string
		want []string
		// The messages read by a page that holds every result, for the start
		// and for the filtered walk; 0 reads what it read before.
		start, walk int
	}{
		// The three newest messages, the documents of the term and message 3,
		// which has no index entry.
		{"qz", []string{"inbox-2"}, newest + 2, newest + 2},
		{"wj", []string{"inbox-6", "inbox-5", "inbox-3", "inbox-2", "inbox-1", "inbox-4"}, newest + 6, newest + 6},
		{"re qz", []string{"inbox-2"}, newest + 2, newest + 2},
		{"qz re", []string{"inbox-2"}, newest + 2, newest + 2},
		{"ty", []string{"inbox-2"}, newest + 2, newest + 2},
		{"kf", []string{"inbox-14", "inbox-1"}, newest + 2, newest + 2},
		// Both are within their shares and only message 1 holds both.
		{"wj kf", []string{"inbox-1"}, newest + 2, newest + 2},
		{"kf wj", []string{"inbox-1"}, newest + 2, newest + 2},
		// Only the other mailbox holds it.
		{"vx", nil, newest + 1, newest + 1},
		// Beyond the share of one of two terms and beyond the whole bound.
		{"re ty", []string{"inbox-2"}, 0, 0},
		{"re", []string{"inbox-14", "inbox-13", "inbox-12", "inbox-11", "inbox-10", "inbox-9", "inbox-8", "inbox-7", "inbox-6", "inbox-5", "inbox-3",
			"inbox-2", "inbox-1", "inbox-4"}, 0, 0},
		// The longer term skips message 14 of the first stage; the filtered
		// walk keeps its filter too and so does not read message 5.
		{"commonterm qz", []string{"inbox-2"}, newest + 1, newest + 1},
		{"commonterm wj", []string{"inbox-6", "inbox-3", "inbox-2", "inbox-1", "inbox-4"}, newest + 5, newest + 4},
	} {
		for hitLimit, read := range map[int]int{startLimit: test.start, walkLimit: test.walk} {
			query := mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: test.text, Limit: 100}
			want, got := today(query, hitLimit), narrowed(query, hitLimit, newest)
			if !slices.Equal(subjects(want), test.want) || !slices.Equal(subjects(got), test.want) {
				t.Fatalf("%s at hit limit %d found %v, before %v; want %v", test.text, hitLimit, subjects(got), subjects(want), test.want)
			}
			if read == 0 {
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s at hit limit %d without a chosen term:\n%+v\nwant\n%+v", test.text, hitLimit, got, want)
				}
			} else if coverage := got[0].Coverage; len(got) != 1 || coverage.CandidateMessages != read || read >= want[0].Coverage.CandidateMessages ||
				coverage.Backend != "linux_fts5" || coverage.CandidateMessagesExact || !coverage.Complete {
				t.Fatalf("%s at hit limit %d read %d messages, before %d; want %d: %+v", test.text, hitLimit, coverage.CandidateMessages,
					want[0].Coverage.CandidateMessages, read, coverage)
			}
			// A first stage that covers the mailbox changes nothing.
			if got := narrowed(query, hitLimit, 1000); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s at hit limit %d within the first stage:\n%+v\nwant\n%+v", test.text, hitLimit, got, want)
			}
			for _, scope := range []string{"inbox", ""} {
				for _, paged := range []mail.Query{{Limit: 1}, {Limit: 2}, {Limit: 2, ExactCount: true}, {Limit: 100, MaxMessages: 4}, {Limit: 100, MaxBytes: 1500}} {
					paged.AccountRef, paged.MailboxRef, paged.Text = aref, scope, test.text
					if want, got := subjects(today(paged, hitLimit)), subjects(narrowed(paged, hitLimit, newest)); !slices.Equal(got, want) {
						t.Fatalf("%+v at hit limit %d found %v over its pages, want %v", paged, hitLimit, got, want)
					}
				}
			}
		}
	}
	// A page that ends with the last message of the first stage, by its results
	// or by its message budget, only looks for one more message and stays the
	// same.
	for _, full := range []mail.Query{{Limit: 1}, {Limit: 100, MaxMessages: 1}} {
		full.AccountRef, full.MailboxRef, full.Text = aref, "inbox", "kf"
		if want, got := today(full, startLimit)[0], narrowed(full, startLimit, 1)[0]; want.NextCursor == "" || !reflect.DeepEqual(got, want) {
			t.Fatalf("a page full at the end of the first stage:\n%+v\nwant\n%+v", got, want)
		}
	}
	// So does one whose byte budget ends there: the second message has no
	// index entry, and its original does not fit.
	budget := mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: "kf", Limit: 100, MaxBytes: 1}
	reader.searchHitLimit, reader.searchNewestMessages, reader.searchShortSharedLimit = startLimit, 0, 0
	want := runMirrorFixtureSearch(t, reader, budget)
	reader.searchNewestMessages, reader.searchShortSharedLimit = 2, sharedLimit
	if got := runMirrorFixtureSearch(t, reader, budget); want.NextCursor == "" || !reflect.DeepEqual(got, want) {
		t.Fatalf("a page over its byte budget at the end of the first stage:\n%+v\nwant\n%+v", got, want)
	}
}

// A search with short terms whose newest messages forecast a full page reads
// further before it narrows the rest. A page that ends there equals the page
// without narrowing; the search narrows at once when the messages or the text
// forecast for the rest exceed twice the bounds of the first stage, and after
// three times those bounds when the forecast was wrong.
func TestLinuxMirrorSearchReadsFurtherBeforeNarrowing(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	const messages, newest = 20, 4
	// The four newest messages hold "wj" and "kf" twice. "wj" goes on as
	// densely, "kf" returns only in message 2, where "qz" is.
	held := map[uint32]string{20: "wj kf", 18: "wj kf", 16: "wj", 14: "wj", 12: "wj", 10: "wj", 8: "wj", 6: "wj", 2: "wj kf qz"}
	for uid := uint32(1); uid <= messages; uid++ {
		date := int64(1000 + uid)
		body := "commonterm "
		for term := range strings.FieldsSeq(held[uid]) {
			body += strings.Repeat(term+" ", 6)
		}
		// Every text has the same length.
		body += strings.Repeat("x", 100-len(body))
		commitMirrorSearchFixture(t, store, box, uid, mirrorHitFixtureMessage(fmt.Sprintf("further-%02d", uid), &date, body), true)
	}
	indexMirrorFixtureAccount(t, store, profile)
	var shortest, longest int
	if err := store.database.QueryRowContext(ctx, "SELECT min(length(CAST(original AS BLOB))), max(length(CAST(original AS BLOB))) FROM mirror_search_documents").Scan(&shortest, &longest); err != nil ||
		shortest != longest {
		t.Fatalf("texts of %d to %d bytes, %v; want one length", shortest, longest, err)
	}
	aref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	search := func(text string, limit, hitLimit, newest, newestBytes int) []mail.SearchPage {
		t.Helper()
		reader.searchLongLimit, reader.searchShortLimit, reader.searchShortSharedLimit = 1, 5, 1000
		reader.searchNewestMessages, reader.searchNewestBytes = newest, newestBytes
		return mirrorSearchPages(t, reader, mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: text, Limit: limit}, hitLimit)
	}
	subjects := func(pages []mail.SearchPage) []string {
		var found []string
		for _, page := range pages {
			for _, message := range page.Messages {
				found = append(found, message.Summary.Subject)
			}
		}
		return found
	}
	const unbounded = 1 << 20
	for _, test := range []struct {
		text         string
		limit, bytes int
		// The messages the first page reads; 0 reads the page without
		// narrowing.
		read int
	}{
		// Two matches in four messages forecast eight more messages for four
		// missing matches, the bound, and ten for five.
		{"wj", 6, unbounded, 0},
		{"wj", 7, unbounded, newest + 6},
		// The same for the text of eight messages.
		{"wj", 6, newest * longest, 0},
		{"wj", 6, newest*longest - 1, newest + 5},
		// The forecast is wrong: twelve messages further the search narrows.
		{"kf", 6, unbounded, newest + 12 + 1},
		{"kf", 6, newest * longest, newest + 12 + 1},
		{"kf", 7, unbounded, newest + 1},
		// No match forecasts nothing.
		{"qz", 1, unbounded, newest + 1},
		{"qz", 6, unbounded, newest + 1},
		// Beside a longer term in every message.
		{"commonterm wj", 6, unbounded, 0},
		{"commonterm wj", 7, unbounded, newest + 6},
		{"commonterm kf", 6, unbounded, newest + 12 + 1},
	} {
		// The documents of "wj" start the search or filter its date walk.
		for _, hitLimit := range []int{10, 2} {
			// The newest messages alone cover the mailbox.
			want := search(test.text, test.limit, hitLimit, 1000, unbounded)
			got := search(test.text, test.limit, hitLimit, newest, test.bytes)
			if len(subjects(want)) == 0 || !slices.Equal(subjects(got), subjects(want)) {
				t.Fatalf("%+v at hit limit %d found %v, want %v", test, hitLimit, subjects(got), subjects(want))
			}
			if test.read == 0 {
				if !reflect.DeepEqual(got[0], want[0]) {
					t.Fatalf("%+v at hit limit %d:\n%+v\nwant\n%+v", test, hitLimit, got[0], want[0])
				}
			} else if coverage := got[0].Coverage; coverage.CandidateMessages != test.read || coverage.Backend != "linux_fts5" || coverage.CandidateMessagesExact {
				t.Fatalf("%+v at hit limit %d read %+v", test, hitLimit, coverage)
			}
		}
	}
}

// Schema 17 drops the column that schema 16 left unused and keeps every
// document with its tail; a new store never has it.
func TestLinuxMirrorPairsDropMigration(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for index, item := range mirrorTailFixture {
		date := int64(index + 1)
		commitMirrorSearchFixture(t, store, box, uint32(index+1), mirrorHitFixtureMessage(fmt.Sprintf("tail-%d", index+1), &date, item.body), true)
	}
	indexMirrorFixtureAccount(t, store, profile)
	state := func() string {
		t.Helper()
		var version, columns int
		var documents string
		if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
			t.Fatal(err)
		}
		if err := store.database.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM pragma_table_info('mirror_search_documents') WHERE name = 'pairs'),
(SELECT group_concat(id || ':' || state || ':' || tail || ':' || original, '|') FROM (SELECT * FROM mirror_search_documents ORDER BY id))`).Scan(&columns, &documents); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("version %d, %d pairs columns: %s", version, columns, documents)
	}
	fresh := state()
	if !strings.HasPrefix(fresh, fmt.Sprintf("version %d, 0 pairs columns: ", mirrorSchemaVersion)) {
		t.Fatalf("new store: %s", fresh)
	}
	revertMirrorPairsDrop(t, store.database)
	if reverted := state(); !strings.HasPrefix(reverted, "version 16, 1 pairs columns: ") {
		t.Fatalf("reverted store: %s", reverted)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != fresh {
		t.Fatalf("migrated store:\n%s\nwant\n%s", got, fresh)
	}
	aref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	date := int64(9)
	commitMirrorSearchFixture(t, store, box, 9, mirrorHitFixtureMessage("tail-9", &date, "commonterm qz"), true)
	indexMirrorFixtureAccount(t, store, profile)
	if pages := mirrorSearchPages(t, reader, mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: "qz", Limit: 5}, mirrorSearchHitLimit); len(pages[0].Messages) != 2 ||
		pages[0].Coverage.CandidateMessages != 2 {
		t.Fatalf("qz after the migration and a new document: %+v", pages)
	}
}

// A schema 15 store migrates with every document without a tail; until the
// bounded backfill records them, each is a candidate of every short term,
// and afterwards an absent short term visits no indexed message while a
// short term that only ends a text, also after a combining accent, finds it.
// Every search returns the date walk's pages throughout.
func TestLinuxMirrorSearchTailMigrateAndBackfill(t *testing.T) {
	ctx := t.Context()
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for index, item := range mirrorTailFixture {
		date := int64(index + 1)
		commitMirrorSearchFixture(t, store, box, uint32(index+1), mirrorHitFixtureMessage(fmt.Sprintf("tail-%d", index+1), &date, item.body), true)
	}
	indexMirrorFixtureAccount(t, store, profile)
	revertMirrorSearchTail(t, store.database)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	aref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending := func() int {
		t.Helper()
		var count int
		if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents WHERE tail IS NULL").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	check := func(phase string, wantCandidates int) {
		t.Helper()
		transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		// The documents without a tail of this account are no candidates in
		// another account.
		var candidates [2]int
		for index, account := range []string{profile.ID, mirrorFixtureAccountB} {
			documents, args, err := mirrorSearchShortCandidates(ctx, transaction, "qj", fmt.Sprintf("[%q]", account), 1<<30)
			if err != nil {
				t.Fatal(errors.Join(err, transaction.Rollback()))
			}
			candidates[index] = len(mirrorShortTermDocuments(t, transaction, documents, args))
		}
		if err := transaction.Rollback(); err != nil || candidates != [2]int{wantCandidates, 0} {
			t.Fatalf("%s: qj has %v candidate documents here and in another account, %v; want %d and 0", phase, candidates, err, wantCandidates)
		}
		for _, text := range []string{"qj", "qz", "fé", "é", "z", "commonterm qj", "x"} {
			query := mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: text, Limit: 2}
			walk := mirrorSearchPages(t, reader, query, 0)
			hits := mirrorSearchPages(t, reader, query, mirrorSearchHitLimit)
			if !reflect.DeepEqual(walk, hits) {
				t.Fatalf("%s: %s: hit-driven start differs from the date walk:\n%+v\nwant\n%+v", phase, text, hits, walk)
			}
			found, want := 0, 0
			for _, page := range hits {
				found += len(page.Messages)
			}
			for _, item := range mirrorTailFixture {
				if match, _ := containsAllSearchTerms(item.body, normalizedSearchTerms(text)); match {
					want++
				}
			}
			if found != want {
				t.Fatalf("%s: %s found %d messages, want %d", phase, text, found, want)
			}
		}
		if page := mirrorSearchPages(t, reader, mail.Query{AccountRef: aref, MailboxRef: "inbox", Text: "qj", Limit: 2}, mirrorSearchHitLimit)[0]; page.Coverage.CandidateMessages != wantCandidates ||
			page.Coverage.CandidateMessagesExact || page.Coverage.Backend != "linux_fts5" {
			t.Fatalf("%s: qj visited %d messages, want %d as a lower bound from linux_fts5: %+v", phase, page.Coverage.CandidateMessages, wantCandidates, page.Coverage)
		}
	}
	var version int
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != mirrorSchemaVersion || pending() != len(mirrorTailFixture) {
		t.Fatalf("migrated version %d with %d documents without a tail, %v", version, pending(), err)
	}
	check("unrecorded", len(mirrorTailFixture))
	// A transaction stops at its document bound and after the document that
	// reaches its byte bound; documents then remain.
	for _, bounds := range []struct{ documents, bytes, left int }{{2, 1 << 30, 2}, {10, 1, 1}} {
		if remaining, err := store.backfillMirrorSearchTails(ctx, profile.ID, 1, bounds.documents, bounds.bytes); err != nil || !remaining || pending() != bounds.left {
			t.Fatalf("backfill bounded by %d documents and %d bytes: remaining %t with %d left, %v; want %d", bounds.documents, bounds.bytes, remaining, pending(), err, bounds.left)
		}
	}
	check("partly recorded", 1)
	if remaining, err := store.backfillMirrorSearchTails(ctx, profile.ID, 1, mirrorSearchTailBatch, mirrorSearchTailBytes); err != nil || remaining || pending() != 0 {
		t.Fatalf("bounded backfill: remaining %t with %d left, %v", remaining, pending(), err)
	}
	for index, item := range mirrorTailFixture {
		var tail string
		if err := store.database.QueryRowContext(ctx, `SELECT d.tail FROM mirror_memberships m CROSS JOIN mirror_search_documents d
ON d.account_id = m.account_id AND d.source_hash = m.source_hash WHERE m.account_id = ? AND m.uid = ?`, profile.ID, index+1).Scan(&tail); err != nil || tail != item.tail {
			t.Fatalf("UID %d has tail %q, %v; want %q", index+1, tail, err, item.tail)
		}
	}
	check("recorded", 0)
	// A document removed from the index leaves the vocabulary in the same
	// statement, so it is no candidate of a term in its trigrams any more.
	var removed int64
	if err := store.database.QueryRowContext(ctx, `SELECT d.id FROM mirror_memberships m CROSS JOIN mirror_search_documents d
ON d.account_id = m.account_id AND d.source_hash = m.source_hash WHERE m.account_id = ? AND m.uid = 1`, profile.ID).Scan(&removed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.ExecContext(ctx, "DELETE FROM mirror_search_fts WHERE rowid = ?", removed); err != nil {
		t.Fatal(err)
	}
	transaction, err := store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	documents, args, err := mirrorSearchShortCandidates(ctx, transaction, "co", fmt.Sprintf("[%q]", profile.ID), 1<<30)
	if err != nil {
		t.Fatal(errors.Join(err, transaction.Rollback()))
	}
	got, want := mirrorShortTermDocuments(t, transaction, documents, args), mirrorShortTermTruth(t, transaction, "co")
	if err := transaction.Rollback(); err != nil || len(want) != len(mirrorTailFixture) || got[removed] || len(got) != len(want)-1 {
		t.Fatalf("documents of co after removing %d from the index: %v of %v, %v", removed, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)), err)
	}
}
