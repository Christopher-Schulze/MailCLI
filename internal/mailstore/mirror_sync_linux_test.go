//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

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
