//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport/imapclient"
)

func TestLinuxMirrorRenameUsesObjectAndGenerationWithoutCombiningMailboxes(t *testing.T) {
	ctx := t.Context()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	old, err := store.ObserveMailbox(ctx, LinuxMirrorMailbox{AccountID: mirrorFixtureAccountA, ServerName: "Old",
		ObjectID: "object-a", Selectable: true, UIDValidity: 41})
	if err != nil {
		t.Fatal(err)
	}
	taken, err := store.ObserveMailbox(ctx, LinuxMirrorMailbox{AccountID: mirrorFixtureAccountA, ServerName: "Taken",
		ObjectID: "object-b", Selectable: true, UIDValidity: 41})
	if err != nil {
		t.Fatal(err)
	}
	for _, mailbox := range []LinuxMirrorMailbox{old, taken} {
		if err := store.CommitInventory(ctx, mailbox, []LinuxMirrorHeader{{UID: 8, MessageID: mailbox.ObjectID}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	renamedEntry := mirrorCatalogEntry{ServerName: "Renamed", Selectable: true}
	takenEntry := mirrorCatalogEntry{ServerName: "Taken", Selectable: true}
	profile := accounts.Account{ID: mirrorFixtureAccountA, Revision: 1,
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit, Username: "fixture"}}
	if err := store.writeMirrorCatalog(ctx, profile, mirrorCatalog{entries: []mirrorCatalogEntry{renamedEntry, takenEntry}}, 1); err != nil {
		t.Fatal(err)
	}
	selection := imapclient.MirrorSelection{MailboxID: "object-a", UIDValidity: 41}
	matched, err := store.syncMailboxIdentity(ctx, profile.ID, renamedEntry, selection)
	if err != nil || matched.ID != old.ID || matched.Revision <= old.Revision || matched.UIDValidity != old.UIDValidity {
		t.Fatalf("rename did not match the stale catalog entry by object and generation: %+v, %v", matched, err)
	}
	matched.ServerName = renamedEntry.ServerName
	renamed, err := store.ObserveMailbox(ctx, matched)
	if err != nil || renamed.ID != old.ID || renamed.ObjectID != old.ObjectID || renamed.UIDValidity != old.UIDValidity {
		t.Fatalf("rename did not keep the original mailbox generation: %+v, %v", renamed, err)
	}
	occupied, err := store.syncMailboxIdentity(ctx, profile.ID, takenEntry, selection)
	if err != nil || occupied.ID != taken.ID {
		t.Fatalf("catalog did not resolve the occupied name for the collision check: %+v, %v", occupied, err)
	}
	occupied.ObjectID = selection.MailboxID
	if _, err := store.ObserveMailbox(ctx, occupied); !errors.Is(err, ErrLinuxMirrorStale) {
		t.Fatalf("same-name collision reused a distinct object at the same UIDVALIDITY: %v", err)
	}
	for _, mailbox := range []LinuxMirrorMailbox{renamed, taken} {
		membership, err := store.Membership(ctx, mirrorFixtureKey(mailbox, 8))
		if err != nil || membership.Header.MessageID != mailbox.ObjectID {
			t.Fatalf("a rename or collision changed mailbox %q membership: %+v, %v", mailbox.ServerName, membership, err)
		}
	}
}

func TestLinuxMirrorMigratesV1WithOriginalAndPendingEvidence(t *testing.T) {
	paths, identity := seedLinuxMirrorV1(t)
	if store, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorReadOnly); !errors.Is(err, ErrLinuxMirrorSchema) {
		if store != nil {
			err = errors.Join(err, store.Close())
		}
		t.Fatalf("read-only open should leave the predecessor unchanged: %v", err)
	}
	verifyLinuxMirrorMigration(t, paths, identity)

	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		return
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	probe, _ := seedLinuxMirrorV1(t)
	trace, output, err := runMirrorTrace(t, t.Context(), tracer, probe, "initialize", "")
	if err != nil || !strings.Contains(output, "initialize committed") {
		t.Fatalf("could not trace v1 migration: %s, %v", output, err)
	}
	calls := mirrorTraceWorker(t, trace)
	for _, test := range []struct {
		name      string
		syscall   string
		anchor    string
		committed bool
	}{
		{"before migration WAL publication", "pwrite64", "/mail.sqlite3-wal>", false},
		{"after migration commit", "write", "MAILCLI_MIRROR_FINISHED", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths, identity := seedLinuxMirrorV1(t)
			target := mirrorTraceTarget(t, calls, test.syscall, test.anchor, false)
			fault := fmt.Sprintf("%s:error=EIO:signal=SIGKILL:when=%d", target.operation, target.occurrence)
			trace, output, err := runMirrorTrace(t, t.Context(), tracer, paths, "initialize", fault)
			if err == nil || !strings.Contains(trace, "killed by SIGKILL") || !strings.Contains(trace, test.anchor) ||
				strings.Contains(output, "initialize committed") {
				t.Fatalf("fault did not stop the real migration at %q: %s, %v\n%s", test.anchor, output, err, trace)
			}
			opened, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorReadOnly)
			if test.committed {
				if err != nil {
					t.Fatalf("fresh open could not see the committed v2 schema: %v", err)
				}
				if err := opened.Close(); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, ErrLinuxMirrorSchema) {
				if opened != nil {
					err = errors.Join(err, opened.Close())
				}
				t.Fatalf("the first uncommitted migration write changed the readable version: %v", err)
			}
			verifyLinuxMirrorMigration(t, paths, identity)
		})
	}
}

func TestLinuxMirrorV4MigrationKeepsInventoryAndRequalifiesModificationSequence(t *testing.T) {
	ctx := t.Context()
	paths, identity := seedLinuxMirrorV1(t)
	database := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: filepath.Join(paths.Data, "mirror", mirrorDatabaseName)})
	defer func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	}()
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()
	for _, statement := range []string{mirrorSyncSchemaSQL, mirrorReadSchemaSQL} {
		if _, err := transaction.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := initializeMirrorSearch(ctx, transaction); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_sync_progress
(account_id, mailbox_id, uid_validity, covered_uid_next, history_complete, highest_mod_sequence)
VALUES (?, 1, 41, 3, 1, '18446744073709551615')`, mirrorFixtureAccountA); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	verifyLinuxMirrorMigration(t, paths, identity)
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	mailbox, err := store.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	progress, err := store.syncProgress(ctx, mailbox)
	if err != nil || progress != (mirrorSyncProgress{coveredUIDNext: 3, historyDone: true}) {
		t.Fatalf("migration lost covered history or accepted an old modification sequence: %+v, %v", progress, err)
	}
}

func seedLinuxMirrorV1(t *testing.T) (statepaths.Paths, LinuxMirrorIdentity) {
	t.Helper()
	ctx := t.Context()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	storeID, err := paths.EnsureStoreID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(paths.Data, "mirror")
	root, err := privatefile.OpenDirectory(ctx, directory, true)
	if err != nil {
		t.Fatal(err)
	}
	database := sql.OpenDB(&sqliteConnector{
		driver: &sqlite3.SQLiteDriver{}, dsn: filepath.Join(directory, mirrorDatabaseName),
	})
	defer func() {
		if err := errors.Join(database.Close(), root.Close()); err != nil {
			t.Error(err)
		}
	}()
	if err := createMirrorDatabaseFile(root); err != nil {
		t.Fatal(err)
	}
	source := strings.NewReader(mirrorFixtureSource)
	publication, err := privatefile.PublishBlob(ctx, root, mirrorFixtureAccountA, source, int64(source.Len()))
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()
	if err := initializeMirrorV1(ctx, transaction, storeID); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO mirror_accounts VALUES (?, ?)`, []any{mirrorFixtureAccountA, len(mirrorFixtureSource)}},
		{`INSERT INTO mirror_mailboxes (id, account_id, server_name, delimiter, roles, selectable, uid_validity, revision)
VALUES (1, ?, 'INBOX', '/', '[]', 1, 41, 1)`, []any{mirrorFixtureAccountA}},
		{`INSERT INTO mirror_mailbox_generations VALUES (?, 1, 41)`, []any{mirrorFixtureAccountA}},
		{`INSERT INTO mirror_sources VALUES (?, ?, ?)`, []any{mirrorFixtureAccountA, publication.Digest, len(mirrorFixtureSource)}},
		{`INSERT INTO mirror_memberships
(account_id, mailbox_id, uid_validity, uid, flags, message_id, headers, observed_revision, source_hash, raw_state)
VALUES (?, 1, 41, 1, '[]', 'original', X'', 1, ?, 'complete'),
       (?, 1, 41, 2, '[]', 'pending', X'', 1, NULL, 'missing')`, []any{mirrorFixtureAccountA, publication.Digest, mirrorFixtureAccountA}},
		{`INSERT INTO mirror_effects VALUES (?, 'prior-effect', 1, 'observing', 'unknown', X'7072696f72')`, []any{mirrorFixtureAccountA}},
	} {
		if _, err := transaction.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(ctx, "PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	identity, err := readMirrorBinding(ctx, database, storeID)
	if err != nil {
		t.Fatal(err)
	}
	return paths, identity
}

func verifyLinuxMirrorMigration(t *testing.T, paths statepaths.Paths, expected LinuxMirrorIdentity) {
	t.Helper()
	store, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	identity, err := store.Identity(t.Context())
	if err != nil || identity != expected {
		t.Fatalf("migration changed the store or reference epoch: %+v, %v", identity, err)
	}
	mailbox, err := store.Mailbox(t.Context(), mirrorFixtureAccountA, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.RawSource(t.Context(), mirrorFixtureKey(mailbox, 1))
	if err != nil || string(original) != mirrorFixtureSource {
		t.Fatalf("migration changed the prior raw source: %v", err)
	}
	pending, err := store.Membership(t.Context(), mirrorFixtureKey(mailbox, 2))
	if err != nil || pending.RawState != LinuxMirrorRawMissing || pending.IndexGeneration != 0 || pending.ParseState != "pending" {
		t.Fatalf("migration changed pending work: %+v, %v", pending, err)
	}
	var evidence []byte
	if err := store.database.QueryRowContext(t.Context(), `SELECT evidence FROM mirror_effects WHERE account_id = ? AND operation_id = ?`,
		mirrorFixtureAccountA, "prior-effect").Scan(&evidence); err != nil || string(evidence) != "prior" {
		t.Fatalf("migration changed uncertain effect evidence: %v", err)
	}
}

func TestLinuxMirrorDoctorRoutesLegacySchemasToSearchInitialization(t *testing.T) {
	for _, version := range []int{2, 3} {
		t.Run(fmt.Sprintf("schema %d", version), func(t *testing.T) {
			ctx := t.Context()
			paths, identity := seedLinuxMirrorV1(t)
			database := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: filepath.Join(paths.Data, "mirror", mirrorDatabaseName)})
			statements := []string{mirrorSyncSchemaSQL}
			if version == 3 {
				statements = append(statements, mirrorReadSchemaSQL)
			}
			statements = append(statements, fmt.Sprintf("PRAGMA user_version = %d", version))
			for _, statement := range statements {
				if _, err := database.ExecContext(ctx, statement); err != nil {
					t.Fatal(errors.Join(err, database.Close()))
				}
			}
			if err := database.Close(); err != nil {
				t.Fatal(err)
			}
			searchCheck := func(step string) mail.Check {
				t.Helper()
				store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
				if err != nil {
					t.Fatalf("%s: open: %v", step, err)
				}
				defer func() {
					if err := store.Close(); err != nil {
						t.Error(err)
					}
				}()
				checks, err := store.LocalDiagnostics(ctx, nil)
				if err != nil {
					t.Fatalf("%s: diagnostics: %v", step, err)
				}
				for _, check := range checks {
					if check.Name == "search_index" {
						return check
					}
				}
				t.Fatalf("%s: no search_index check in %+v", step, checks)
				return mail.Check{}
			}
			legacy := searchCheck("legacy schema")
			if legacy.Status != "warn" || legacy.Code != CodeLinuxMirrorStore || !strings.Contains(legacy.Detail, "mailcli sync --index-only --json") {
				t.Fatalf("legacy search_index check = %+v", legacy)
			}
			// The writable open performed by sync --index-only initializes the
			// search schema; afterwards the diagnosis and the search guard agree.
			verifyLinuxMirrorMigration(t, paths, identity)
			current := searchCheck("initialized schema")
			if current.Status != "pass" || current.Code != "" || !strings.Contains(current.Detail, "Active local search generation") {
				t.Fatalf("initialized search_index check = %+v", current)
			}
		})
	}
}

// sync --check confirms its snapshot with the checked mailbox's revision:
// writes that touch only another account keep it valid, while changes to the
// checked account, mailbox or index generation reject it.
func TestLinuxMirrorCheckRevisionIgnoresOtherAccounts(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	mailbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	if err := store.CommitInventory(t.Context(), mailbox, []LinuxMirrorHeader{readFixtureHeader(1, nil, "one", "")}, nil); err != nil {
		t.Fatal(err)
	}
	snapshot := func() mirrorComparisonSnapshot {
		t.Helper()
		current, err := store.Mailbox(t.Context(), profile.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		taken, err := store.readMirrorComparison(t.Context(), current, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		return taken
	}
	exec := func(statement string, arguments ...any) {
		t.Helper()
		if _, err := store.database.ExecContext(t.Context(), statement, arguments...); err != nil {
			t.Fatal(err)
		}
	}
	taken := snapshot()
	other := mirrorFixtureMailbox(t, store, mirrorFixtureAccountB, "INBOX", 9)
	if err := store.CommitInventory(t.Context(), other, []LinuxMirrorHeader{readFixtureHeader(5, nil, "other", "")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.confirmMirrorComparison(t.Context(), taken); err != nil {
		t.Fatalf("a write to another account invalidated the check: %v", err)
	}
	for _, change := range []struct {
		name  string
		apply func()
	}{
		{"membership flags", func() {
			exec(`UPDATE mirror_memberships SET flags = '["\\Seen"]' WHERE account_id = ? AND uid = 1`, profile.ID)
		}},
		{"membership presence", func() {
			exec(`UPDATE mirror_memberships SET present = 0 WHERE account_id = ? AND uid = 1`, profile.ID)
		}},
		{"raw state", func() {
			exec(`UPDATE mirror_memberships SET raw_state = 'deferred' WHERE account_id = ? AND uid = 1`, profile.ID)
		}},
		{"mailbox observation", func() {
			current, err := store.Mailbox(t.Context(), profile.ID, "INBOX")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.ObserveMailbox(t.Context(), current); err != nil {
				t.Fatal(err)
			}
		}},
		{"inventory completeness", func() {
			exec(`UPDATE mirror_mailboxes SET inventory_complete = 1 - inventory_complete WHERE account_id = ? AND id = ?`, profile.ID, mailbox.ID)
		}},
		{"index generation", func() {
			exec(`UPDATE mirror_identity SET index_generation = index_generation + 1`)
		}},
	} {
		taken := snapshot()
		change.apply()
		if err := store.confirmMirrorComparison(t.Context(), taken); !errors.Is(err, ErrLinuxMirrorStale) {
			t.Fatalf("%s did not invalidate the check: %v", change.name, err)
		}
	}
}

// The deferred retry pass rotates through the whole queue across syncs: it
// resumes after the persisted position, wraps once and never repeats a
// candidate within one pass; a new mailbox generation starts over.
func TestLinuxMirrorDeferredQueueRotatesAcrossPasses(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	mailbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	const candidates = 200
	headers := make([]LinuxMirrorHeader, 0, candidates)
	for uid := uint32(1); uid <= candidates; uid++ {
		header := readFixtureHeader(uid, nil, fmt.Sprintf("m%d", uid), "")
		octets := int64(1000 + uid%7)
		header.DeclaredOctets = &octets
		headers = append(headers, header)
	}
	if err := store.CommitInventory(t.Context(), mailbox, headers, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.write(t.Context(), func(ctx context.Context, transaction *sql.Tx) error {
		if _, err := transaction.ExecContext(ctx, `UPDATE mirror_memberships SET raw_state = 'deferred' WHERE account_id = ?`, profile.ID); err != nil {
			return err
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, mirrorSyncProgress{coveredUIDNext: candidates + 1, historyDone: true})
	}); err != nil {
		t.Fatal(err)
	}
	pass := func() []uint32 {
		t.Helper()
		var attempted []uint32
		processed, err := store.walkMirrorQueue(t.Context(), mailbox, linuxSyncDeferredLimit, true, func(jobs []mirrorSourceJob) (int, bool, error) {
			for _, job := range jobs {
				attempted = append(attempted, job.uid)
			}
			return len(jobs), false, nil
		})
		if err != nil || processed != len(attempted) {
			t.Fatalf("deferred pass = %d attempts, %v", processed, err)
		}
		seen := make(map[uint32]bool, len(attempted))
		for _, uid := range attempted {
			if seen[uid] {
				t.Fatalf("one pass retried uid %d twice: %v", uid, attempted)
			}
			seen[uid] = true
		}
		return attempted
	}
	first := pass()
	if len(first) != linuxSyncDeferredLimit || first[0] != 196 {
		t.Fatalf("first pass = %v, want %d attempts starting at the smallest key", first, linuxSyncDeferredLimit)
	}
	covered := map[uint32]bool{}
	for _, uid := range first {
		covered[uid] = true
	}
	passes := 1
	for ; len(covered) < candidates && passes < 10; passes++ {
		for _, uid := range pass() {
			covered[uid] = true
		}
	}
	if want := (candidates + linuxSyncDeferredLimit - 1) / linuxSyncDeferredLimit; passes != want {
		t.Fatalf("rotation covered all %d candidates after %d passes, want %d", candidates, passes, want)
	}
	next, err := store.deferredMirrorCursor(t.Context(), mailbox)
	if err != nil || next.uid == 0 {
		t.Fatalf("rotation position was not persisted: %+v, %v", next, err)
	}
	generation := mailbox
	generation.UIDValidity++
	if reset, err := store.deferredMirrorCursor(t.Context(), generation); err != nil || reset != (mirrorSourceJob{}) {
		t.Fatalf("a new UIDVALIDITY generation kept the old position: %+v, %v", reset, err)
	}
}

// The deferred rotation persists the reached position when the caller
// cancels, and never moves past a job that failed with a transient error.
func TestLinuxMirrorDeferredCursorKeepsReachedPosition(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	mailbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	const candidates = 20
	headers := make([]LinuxMirrorHeader, 0, candidates)
	for uid := uint32(1); uid <= candidates; uid++ {
		header := readFixtureHeader(uid, nil, fmt.Sprintf("m%d", uid), "")
		octets := int64(1000 + uid)
		header.DeclaredOctets = &octets
		headers = append(headers, header)
	}
	if err := store.CommitInventory(t.Context(), mailbox, headers, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.write(t.Context(), func(ctx context.Context, transaction *sql.Tx) error {
		if _, err := transaction.ExecContext(ctx, `UPDATE mirror_memberships SET raw_state = 'deferred' WHERE account_id = ?`, profile.ID); err != nil {
			return err
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, mirrorSyncProgress{coveredUIDNext: candidates + 1, historyDone: true})
	}); err != nil {
		t.Fatal(err)
	}
	persisted := func() mirrorSourceJob {
		t.Helper()
		cursor, err := store.deferredMirrorCursor(t.Context(), mailbox)
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}

	ctx, cancel := context.WithCancel(t.Context())
	var reached mirrorSourceJob
	_, err := store.walkMirrorQueue(ctx, mailbox, linuxSyncDeferredLimit, true, func(jobs []mirrorSourceJob) (int, bool, error) {
		reached = jobs[1]
		cancel()
		return 2, false, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || reached.uid == 0 || persisted() != reached {
		t.Fatalf("canceled pass: error %v, persisted %+v, want the reached job %+v", err, persisted(), reached)
	}

	transient := errors.New("IMAP connection reset")
	var gap error
	var finished, failed mirrorSourceJob
	_, err = store.walkMirrorQueue(t.Context(), mailbox, linuxSyncDeferredLimit, true, func(jobs []mirrorSourceJob) (int, bool, error) {
		finished, failed = jobs[0], jobs[1]
		return attemptMirrorJobs(jobs, true, &gap, func(remaining []mirrorSourceJob) (int, []error, error) {
			if remaining[0] == failed {
				return 0, nil, transient
			}
			return 1, nil, nil
		})
	})
	if !errors.Is(err, transient) || gap != nil || persisted() != finished {
		t.Fatalf("transient failure: error %v, persisted %+v, want the last finished job %+v before the failed %+v", err, persisted(), finished, failed)
	}
}

// A source batch defers a source over the account quota and goes on, defers
// a source whose delivered bytes cross the free-space reserve and ends there,
// and stops before a source whose membership is gone with the sources before
// it committed.
func TestLinuxMirrorSourceBatchDefersQuotaAndStopsBeforeStaleSource(t *testing.T) {
	ample := mirrorSpace{fs: unix.Statfs_t{Bsize: 4096, Bavail: 1 << 30}}
	// One free byte more than the first source: the second crosses the reserve.
	tight := mirrorSpace{fs: unix.Statfs_t{Bsize: 1, Bavail: uint64(len(mirrorFixtureSource)) + 1}}
	for _, test := range []struct {
		name         string
		thirdUID     uint32
		ceiling      int64
		space        mirrorSpace
		wantHandled  int
		wantDeferred []uint32
		wantCause    error
		wantErr      error
		wantComplete []uint32
	}{
		{"all sources", 3, 0, ample, 2, nil, nil, nil, []uint32{2, 3}},
		{"second source over the quota", 3, int64(len(mirrorPreviousSource) + len(mirrorFixtureSource)), ample, 2, []uint32{3},
			ErrLinuxMirrorSourceQuota, nil, []uint32{2}},
		{"second source crosses the free-space reserve with its delivered bytes", 3, 0, tight, 2, []uint32{3},
			ErrLinuxMirrorSpace, nil, []uint32{2}},
		{"second membership gone", 9, 0, ample, 1, nil, nil, ErrLinuxMirrorStale, []uint32{2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			store, err := OpenLinuxMirror(ctx, mirrorProcessFixture(t), LinuxMirrorOpenExisting)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			}()
			mailbox, err := store.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
			if err != nil {
				t.Fatal(err)
			}
			result := store.commitSourceBatch(ctx, mailbox.Revision, []mirrorBatchSource{
				{key: mirrorFixtureKey(mailbox, 2), data: []byte(mirrorFixtureSource)},
				{key: mirrorFixtureKey(mailbox, test.thirdUID), data: []byte(mirrorBatchSecondSource)},
			}, test.ceiling, test.space)
			var deferred []uint32
			for _, deferral := range result.deferred {
				if !errors.Is(deferral.cause, test.wantCause) {
					t.Fatalf("deferral cause %v", deferral.cause)
				}
				deferred = append(deferred, deferral.key.UID)
			}
			if result.handled != test.wantHandled || !errors.Is(result.err, test.wantErr) || (test.wantErr == nil) != (result.err == nil) ||
				fmt.Sprint(deferred) != fmt.Sprint(test.wantDeferred) {
				t.Fatalf("batch handled %d, deferred %v, error %v", result.handled, deferred, result.err)
			}
			for _, uid := range []uint32{2, 3} {
				_, err := store.RawSource(ctx, mirrorFixtureKey(mailbox, uid))
				if complete := slices.Contains(test.wantComplete, uid); complete != (err == nil) {
					t.Fatalf("UID %d source complete=%t, error %v", uid, complete, err)
				}
			}
		})
	}
}

// One batch syncs each blob once, every changed directory once and commits
// once. A process killed between the directory sync and the commit leaves
// both sources pending and a fresh batch completes them; one killed after the
// commit leaves both complete, and repeating the batch adds no source.
func TestLinuxMirrorSourceBatchSyncsOnceAndSurvivesKills(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		return
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	shards := map[string]bool{}
	for _, source := range []string{mirrorFixtureSource, mirrorBatchSecondSource} {
		shards[fmt.Sprintf("%x", sha256.Sum256([]byte(source)))[:2]] = true
	}
	// Existing shards keep directory creation, which syncs its parent, out
	// of the counts.
	batchFixture := func(t *testing.T) statepaths.Paths {
		t.Helper()
		paths := mirrorProcessFixture(t)
		for shard := range shards {
			if err := os.Mkdir(filepath.Join(paths.Data, "mirror", "objects", mirrorFixtureAccountA, shard), 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				t.Fatal(err)
			}
		}
		return paths
	}
	type syncCounts struct{ blobs, shardDirectories, accountDirectory, wal int }
	traced := func(action string) ([]mirrorTraceCall, syncCounts) {
		trace, output, err := runMirrorTrace(t, ctx, tracer, batchFixture(t), action, "")
		if err != nil || !strings.Contains(output, action+" committed") {
			t.Fatalf("could not trace %s: %s, %v", action, output, err)
		}
		calls := mirrorTraceWorker(t, trace)
		count := func(syscalls, anchor string) int {
			total := 0
			for _, call := range calls {
				if slices.Contains(strings.Fields(syscalls), call.operation) && strings.Contains(call.line, anchor) {
					total++
				}
			}
			return total
		}
		counts := syncCounts{blobs: count("fsync", "/.incoming."), accountDirectory: count("fsync", "/"+mirrorFixtureAccountA+">"),
			wal: count("fsync fdatasync", "/mail.sqlite3-wal>")}
		for shard := range shards {
			counts.shardDirectories += count("fsync", "/"+mirrorFixtureAccountA+"/"+shard+">")
		}
		return calls, counts
	}
	// The single-source path is the reference for one commit and one
	// account directory sync.
	_, single := traced("source")
	calls, batch := traced("batch")
	if single.blobs != 1 || single.shardDirectories != 1 || single.accountDirectory != 1 || single.wal < 1 ||
		batch != (syncCounts{blobs: 2, shardDirectories: len(shards), accountDirectory: 1, wal: single.wal}) {
		t.Fatalf("one source synced %+v; a batch of two synced %+v, want two blobs, %d shards and the single source's directory and WAL syncs",
			single, batch, len(shards))
	}

	inspect := func(t *testing.T, paths statepaths.Paths, state string) {
		t.Helper()
		for _, uid := range []string{"2", "3"} {
			fresh, err := mirrorChildCommand(t, ctx, paths, "inspect", uid, nil).CombinedOutput()
			if err != nil || !strings.Contains(string(fresh), "raw "+state) {
				t.Fatalf("UID %s is not %s: %s, %v", uid, state, fresh, err)
			}
		}
	}
	for _, test := range []struct {
		name, syscall, anchor, state string
	}{
		{"between directory sync and commit", "pwrite64", "/mail.sqlite3-wal>", "pending"},
		{"after commit", "write", "MAILCLI_MIRROR_FINISHED", "complete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths := batchFixture(t)
			target := mirrorTraceTarget(t, calls, test.syscall, test.anchor, false)
			injection := fmt.Sprintf("%s:error=EIO:signal=SIGKILL:when=%d", target.operation, target.occurrence)
			trace, output, err := runMirrorTrace(t, ctx, tracer, paths, "batch", injection)
			if err == nil || !strings.Contains(trace, "killed by SIGKILL") || strings.Contains(output, "batch committed") {
				t.Fatalf("fault %s did not kill the batch: %s, %v\n%s", injection, output, err, trace)
			}
			inspect(t, paths, test.state)
			if output, err := mirrorChildCommand(t, ctx, paths, "batch", "2", nil).CombinedOutput(); err != nil ||
				!strings.Contains(string(output), "batch committed") {
				t.Fatalf("a fresh batch did not complete: %s, %v", output, err)
			}
			inspect(t, paths, "complete")
			store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					t.Error(err)
				}
			}()
			var sources, accountBytes int64
			if err := store.database.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM mirror_sources WHERE account_id = ?),
(SELECT source_bytes FROM mirror_accounts WHERE id = ?)`, mirrorFixtureAccountA, mirrorFixtureAccountA).Scan(&sources, &accountBytes); err != nil {
				t.Fatal(err)
			}
			wantBytes := int64(len(mirrorPreviousSource) + len(mirrorFixtureSource) + len(mirrorBatchSecondSource))
			if sources != 3 || accountBytes != wantBytes {
				t.Fatalf("mirror holds %d sources of %d bytes, want 3 of %d", sources, accountBytes, wantBytes)
			}
			if _, err := store.LocalDiagnostics(ctx, nil); err != nil {
				t.Fatalf("diagnostics after the repeated batch: %v", err)
			}
		})
	}
}
