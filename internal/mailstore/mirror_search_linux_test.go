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
	"syscall"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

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
	var rows int
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("partial documents=%d %v", rows, err)
	}
	if _, err := store.database.ExecContext(ctx, "DROP TRIGGER fail_second"); err != nil {
		t.Fatal(err)
	}
	n, _, err = store.indexMirrorSearchBatch(ctx, profile, 0)
	if err != nil || n != 4 {
		t.Fatalf("retry indexed %d documents: %v", n, err)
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
	plan := newMirrorSearchPlan(prepared, scope, &box, "")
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
	plan = newMirrorSearchPlan(prepared, scope, nil, "")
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
	// equal dates are sorted. A scope across accounts sorts every row.
	for _, test := range []struct {
		name, account string
		ordered       bool
	}{{"one account", box.AccountID, true}, {"several accounts", "", false}} {
		plan := newMirrorSearchPlan(prepared, fmt.Sprintf("[%d,%d]", box.ID, box.ID+1), nil, test.account)
		rows, err := connection.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT m.uid"+plan.from+plan.where+
			" ORDER BY m.internal_date DESC, m.rowid DESC LIMIT ?", append(append([]any{}, plan.args...), 21)...)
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
		explained := strings.Join(details, "\n")
		ordered := strings.Contains(explained, "mirror_memberships_account_date") && !strings.Contains(explained, "USE TEMP B-TREE FOR ORDER BY")
		if ordered != test.ordered {
			t.Fatalf("%s: ordered walk %t, want %t:\n%s", test.name, ordered, test.ordered, explained)
		}
	}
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

// dropMirrorSearchColumns returns a store to the schema 11 shape.
func dropMirrorSearchColumns(t *testing.T, database *sql.DB) {
	t.Helper()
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
