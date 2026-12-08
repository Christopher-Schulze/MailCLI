//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

const (
	accessPathMailboxes     = 32
	accessPathMessages      = 3125 // per mailbox: 100,000 memberships
	accessPathSources       = 16000
	accessPathCatalogExtras = 1024 - accessPathMailboxes
)

// seedMirrorAccessPathFixture writes 100,000 memberships in 32 listed
// mailboxes plus 992 empty ones: half complete with one of 16,000 verified,
// indexed originals, and the rest missing, deferred or unavailable. Every
// 16th message has no internal date.
func seedMirrorAccessPathFixture(b *testing.B, store *LinuxMirror, profile accounts.Account) ([]LinuxMirrorMailbox, mirrorCatalog) {
	b.Helper()
	ctx := b.Context()
	entries := make([]transport.MailboxInfo, 0, accessPathMailboxes+accessPathCatalogExtras)
	boxes := make([]LinuxMirrorMailbox, 0, accessPathMailboxes)
	for i := range accessPathMailboxes + accessPathCatalogExtras {
		name := fmt.Sprintf("Folder%04d", i)
		entries = append(entries, transport.MailboxInfo{WireName: name, Delimiter: "/", DisplayPath: []string{name}})
		box := mirrorFixtureMailbox(b, store, profile.ID, name, 61)
		if i < accessPathMailboxes {
			boxes = append(boxes, box)
		}
	}
	catalog, err := buildMirrorCatalog(entries, profile.MailboxPolicy)
	if err != nil {
		b.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, profile, catalog, 101); err != nil {
		b.Fatal(err)
	}
	hashes := make([]string, accessPathSources)
	for i := range hashes {
		sum := sha256.Sum256(fmt.Appendf(nil, "access-path-source-%d", i))
		hashes[i] = hex.EncodeToString(sum[:])
	}
	// Chunks keep each fixture transaction well inside the write deadline.
	for start := 0; start < accessPathSources; start += 2000 {
		if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			for i := start; i < start+2000; i++ {
				hash := hashes[i]
				if _, err := tx.ExecContext(ctx, `INSERT INTO mirror_sources (account_id, sha256, octet_length) VALUES (?, ?, ?)`,
					profile.ID, hash, 4096+2*i); err != nil {
					return err
				}
				var id int64
				if err := tx.QueryRowContext(ctx, `INSERT INTO mirror_search_documents
(account_id, source_hash, file_stamp, generation, original, body_start, attachment_count, state)
SELECT ?, ?, '', index_generation, ?, 0, 0, 'complete' FROM mirror_identity RETURNING id`,
					profile.ID, hash, fmt.Sprintf("subject %d body", i)).Scan(&id); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO mirror_search_fts (rowid, folded) VALUES (?, ?)`, id, fmt.Sprintf("subject %d body", i)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	for index, box := range boxes {
		if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			statement, err := tx.PrepareContext(ctx, `INSERT INTO mirror_memberships
(account_id, mailbox_id, uid_validity, uid, internal_date, flags, message_id, headers, observed_revision, declared_octets,
 source_hash, raw_state, parse_state, index_generation)
SELECT ?, ?, ?, ?, ?, '[]', ?, CAST(? AS BLOB), ?, ?, ?, ?, ?, CASE WHEN ? THEN index_generation ELSE 0 END FROM mirror_identity`)
			if err != nil {
				return err
			}
			defer func() { _ = statement.Close() }()
			for uid := 1; uid <= accessPathMessages; uid++ {
				var date any = int64(1_700_000_000 + uid*60 + index)
				if uid%16 == 0 {
					date = nil
				}
				state, hash, parse := "missing", any(nil), "pending"
				switch slot := uid % 20; {
				case slot < 10:
					state, hash, parse = "complete", hashes[(index*accessPathMessages+uid)%accessPathSources], "complete"
				case slot < 13:
					state = "deferred"
				case slot < 15:
					state = "unavailable"
				}
				if _, err := statement.ExecContext(ctx, profile.ID, box.ID, box.UIDValidity, uid, date,
					fmt.Sprintf("<m%d-%d@example.invalid>", index, uid), "Subject: fixture\r\n\r\n", box.Revision,
					1000+(uid*7919)%500_000, hash, state, parse, parse == "complete"); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			b.Fatal(err)
		}
	}
	return boxes, catalog
}

// BenchmarkLinuxMirrorAccessPaths times the six mirror access paths of a
// steady-state sync and list against 100,000 memberships. Setup and
// assertions of the expected rows stay outside the timed loop.
func BenchmarkLinuxMirrorAccessPaths(b *testing.B) {
	store, reader, profile := seedLinuxReadStore(b)
	boxes, catalog := seedMirrorAccessPathFixture(b, store, profile)
	ctx := b.Context()
	var pageCount, pageSize int64
	if _, err := store.database.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		b.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		b.Fatal(err)
	}
	box := boxes[7]
	for _, name := range []string{"list-one-mailbox", "catalog-refresh-1024", "index-work-unchanged", "source-quota-miss", "raw-queue", "deferred-queue"} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			defer b.ReportMetric(float64(pageCount*pageSize), "database_B")
			for b.Loop() {
				switch name {
				case "list-one-mailbox":
					page, err := reader.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: box.ServerName, Limit: 20})
					if err != nil || len(page.Messages) != 20 || page.NextCursor == "" {
						b.Fatalf("list page: %d %v", len(page.Messages), err)
					}
				case "catalog-refresh-1024":
					if err := store.writeMirrorCatalog(ctx, profile, catalog, 101); err != nil {
						b.Fatal(err)
					}
				case "index-work-unchanged":
					for _, current := range boxes {
						jobs, err := store.pendingMirrorSearchDocuments(ctx, profile.ID, current.ID)
						if err != nil || len(jobs) != 0 {
							b.Fatalf("unchanged mailbox has %d index jobs: %v", len(jobs), err)
						}
					}
				case "source-quota-miss":
					for miss := range 64 {
						_, err := store.reusableMirrorSource(ctx, profile.ID, strings.NewReader(""), int64(4097+2*miss))
						if !errors.Is(err, ErrLinuxMirrorSourceQuota) {
							b.Fatalf("size miss: %v", err)
						}
					}
				case "raw-queue", "deferred-queue":
					jobs, err := store.pendingMirrorSources(ctx, box, mirrorSourceJob{}, mirrorSourceJob{}, 64, name == "deferred-queue")
					if err != nil || len(jobs) != 64 {
						b.Fatalf("%s: %d jobs: %v", name, len(jobs), err)
					}
				}
			}
		})
	}
}

// A one-mailbox list binds that mailbox directly. Its pages keep the shared
// order across equal dates, NULL dates and cursor continuation, and never
// include the other listed mailbox.
func TestLinuxMirrorSingleMailboxListOrder(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	early, late := int64(100), int64(300)
	for _, commit := range []struct {
		box     LinuxMirrorMailbox
		headers []LinuxMirrorHeader
	}{
		{inbox, []LinuxMirrorHeader{readFixtureHeader(1, &early, "one", ""), readFixtureHeader(2, &late, "two", ""),
			readFixtureHeader(3, nil, "three", ""), readFixtureHeader(4, &late, "four", ""), readFixtureHeader(5, nil, "five", "")}},
		{drafts, []LinuxMirrorHeader{readFixtureHeader(6, &late, "draft", ""), readFixtureHeader(7, nil, "undated draft", "")}},
	} {
		if err := store.CommitInventory(t.Context(), commit.box, commit.headers, nil); err != nil {
			t.Fatal(err)
		}
	}
	ctx := mail.WithOfflineRead(t.Context())
	request := mail.ListMessagesRequest{MailboxRef: "INBOX", Limit: 2}
	for _, want := range [][]uint32{{4, 2}, {1, 5}, {3}} {
		page, err := reader.ListMessages(ctx, request)
		if err != nil || !slices.Equal(readFixtureUIDs(t, page.Messages), want) || (page.NextCursor == "") != (want[0] == 3) {
			t.Fatalf("page after %q: %v, %v", request.Cursor, readFixtureUIDs(t, page.Messages), err)
		}
		request.Cursor = page.NextCursor
	}
}

// A catalog refresh marks exactly the listed mailboxes the server stopped
// naming; a local "Inbox" still matches the canonical incoming INBOX.
func TestLinuxMirrorCatalogMarksOnlyUnlistedMailboxes(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	for _, name := range []string{"Inbox", "Keep", "Gone"} {
		mirrorFixtureMailbox(t, store, profile.ID, name, 61)
	}
	catalog, err := buildMirrorCatalog([]transport.MailboxInfo{
		{WireName: "inbox", Delimiter: "/", DisplayPath: []string{"INBOX"}},
		{WireName: "Keep", Delimiter: "/", DisplayPath: []string{"Keep"}},
	}, profile.MailboxPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.writeMirrorCatalog(t.Context(), profile, catalog, 102); err != nil {
		t.Fatal(err)
	}
	rows, err := store.database.QueryContext(t.Context(), `SELECT server_name, catalog_state, inventory_complete FROM mirror_mailboxes
WHERE account_id = ? ORDER BY server_name`, profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	var states []string
	for rows.Next() {
		var name, state string
		var complete int
		if err := rows.Scan(&name, &state, &complete); err != nil {
			t.Fatal(errors.Join(err, rows.Close()))
		}
		states = append(states, fmt.Sprintf("%s=%s/%d", name, state, complete))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Gone=missing/0", "Inbox=listed/0", "Keep=listed/0"}; !slices.Equal(states, want) {
		t.Fatalf("catalog states = %v, want %v", states, want)
	}
}

// A server that changes only the case of a role flag produces the identical
// stored catalog and no account search revision.
func TestLinuxMirrorCatalogStoresCanonicalRoleFlags(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	stored := func(flag string) (string, int64) {
		t.Helper()
		catalog, err := buildMirrorCatalog([]transport.MailboxInfo{
			{WireName: "INBOX", Delimiter: "/", DisplayPath: []string{"INBOX"}},
			{WireName: "Sent", Delimiter: "/", DisplayPath: []string{"Sent"}, Flags: []string{flag, `\HasNoChildren`}},
		}, profile.MailboxPolicy)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.writeMirrorCatalog(t.Context(), profile, catalog, 102); err != nil {
			t.Fatal(err)
		}
		var entries string
		var revision int64
		if err := store.database.QueryRowContext(t.Context(), `SELECT c.entries, a.search_revision FROM mirror_sync_catalog c
JOIN mirror_accounts a ON a.id = c.account_id WHERE c.account_id = ?`, profile.ID).Scan(&entries, &revision); err != nil {
			t.Fatal(err)
		}
		return entries, revision
	}
	canonical, before := stored(`\Sent`)
	lower, after := stored(`\sent`)
	if lower != canonical || after != before || !strings.Contains(canonical, `"\\Sent"`) {
		t.Fatalf("role case change: entries %s -> %s, revision %d -> %d", canonical, lower, before, after)
	}
}

// An original already indexed for one mailbox is only linked when it appears
// in another: the pass succeeds even though the retained original is gone.
func TestLinuxMirrorSearchLinksIndexedOriginalWithoutReread(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	ctx := t.Context()
	inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	message := searchCorpus()[0]
	commitMirrorSearchFixture(t, store, inbox, 1, message, true)
	if indexed, _, err := store.RefreshSearchIndex(ctx, paths, profile, false); err != nil || indexed != 1 {
		t.Fatalf("first delivery indexed %d: %v", indexed, err)
	}
	commitMirrorSearchFixture(t, store, drafts, 1, message, true)
	second, err := store.Membership(ctx, mirrorFixtureKey(drafts, 1))
	if err != nil || second.SourceHash == "" || second.ParseState != "pending" {
		t.Fatalf("second delivery: %+v, %v", second, err)
	}
	digest := second.SourceHash
	if err := os.Remove(filepath.Join(store.directory, "objects", profile.ID, digest[:2], digest)); err != nil {
		t.Fatal(err)
	}
	if indexed, _, err := store.RefreshSearchIndex(ctx, paths, profile, false); err != nil || indexed != 1 {
		t.Fatalf("second delivery linked %d: %v", indexed, err)
	}
	var health string
	if err := store.database.QueryRowContext(ctx, `SELECT health FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
		profile.ID, digest).Scan(&health); err != nil || health != "verified" {
		t.Fatalf("linking reread the original: health %q, %v", health, err)
	}
	identity, err := store.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	linked, err := store.Membership(ctx, mirrorFixtureKey(drafts, 1))
	if err != nil || linked.ParseState != "complete" || linked.IndexGeneration != identity.IndexGeneration {
		t.Fatalf("linked membership: %+v, %v", linked, err)
	}
}

// A mailbox index pass takes only that mailbox's pending originals.
func TestLinuxMirrorMailboxIndexPassStaysInMailbox(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	ctx := t.Context()
	inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 72)
	commitMirrorSearchFixture(t, store, inbox, 1, searchCorpus()[0], true)
	commitMirrorSearchFixture(t, store, drafts, 1, searchCorpus()[1], true)
	for _, pass := range []struct {
		box     LinuxMirrorMailbox
		pending []LinuxMirrorMailbox
	}{{drafts, []LinuxMirrorMailbox{inbox}}, {inbox, nil}} {
		if indexed, more, err := store.indexMirrorSearchBatch(ctx, profile, pass.box.ID); err != nil || indexed != 1 || more {
			t.Fatalf("%s pass indexed %d (more %t): %v", pass.box.ServerName, indexed, more, err)
		}
		for _, box := range pass.pending {
			member, err := store.Membership(ctx, mirrorFixtureKey(box, 1))
			if err != nil || member.ParseState != "pending" {
				t.Fatalf("%s pass touched %s: %+v, %v", pass.box.ServerName, box.ServerName, member, err)
			}
		}
	}
}

// A version 9 store gains the queue and size indexes and loses the shared raw
// job index, with its data unchanged.
func TestLinuxMirrorAccessPathMigrationFromVersion9(t *testing.T) {
	paths, identity := seedLinuxMirrorV1(t)
	verifyLinuxMirrorMigration(t, paths, identity)
	file := filepath.Join(paths.Data, "mirror", mirrorDatabaseName)
	execute := func(statements ...string) {
		t.Helper()
		database := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: file})
		for _, statement := range statements {
			if _, err := database.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(errors.Join(err, database.Close()))
			}
		}
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
	}
	schema12 := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: file})
	dropMirrorSearchColumns(t, schema12)
	if err := schema12.Close(); err != nil {
		t.Fatal(err)
	}
	execute("DROP INDEX mirror_memberships_raw_queue", "DROP INDEX mirror_memberships_deferred_queue",
		"DROP INDEX mirror_sources_verified_length", `CREATE INDEX mirror_memberships_current_source
    ON mirror_memberships(account_id, mailbox_id, uid_validity, uid DESC)
    WHERE present = 1 AND raw_state IN ('missing', 'deferred', 'unavailable')`, "PRAGMA user_version = 9")
	verifyLinuxMirrorMigration(t, paths, identity)
	database := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: file})
	defer func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	}()
	var version int
	var indexes string
	if err := database.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(t.Context(), `SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master
WHERE type = 'index' AND name IN ('mirror_memberships_current_source', 'mirror_memberships_raw_queue',
'mirror_memberships_deferred_queue', 'mirror_sources_verified_length') ORDER BY name)`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if version != mirrorSchemaVersion || indexes != "mirror_memberships_deferred_queue,mirror_memberships_raw_queue,mirror_sources_verified_length" {
		t.Fatalf("migrated version %d with indexes %s", version, indexes)
	}
}

// A version 10 store loses the 15 global search revision triggers and keeps
// its per-account revision triggers, search results and search tokens; a
// fresh store never has the global triggers.
func TestLinuxMirrorTriggerCleanupMigrationFromVersion10(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	for index, message := range searchCorpus() {
		commitMirrorSearchFixture(t, store, box, uint32(index+1), message, true)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil {
		t.Fatal(err)
	}
	countTriggers := func(pattern string) int {
		t.Helper()
		var count int
		if err := store.database.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_schema
WHERE type = 'trigger' AND name GLOB ?`, pattern).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	const globalTriggers = "mirror_*_search_[IUD]*"
	pageTriggers := countTriggers("mirror_*_page_*")
	if count := countTriggers(globalTriggers); count != 0 || pageTriggers == 0 {
		t.Fatalf("fresh store has %d global and %d page triggers, want 0 and some", count, pageTriggers)
	}
	queries := []mail.Query{{Text: "istanbul", ExactCount: true}, {Subject: "Charlie"}, {Text: "oob", ExactCount: true}}
	before := make([]mail.SearchPage, len(queries))
	for index, query := range queries {
		before[index] = runMirrorFixtureSearch(t, reader, query)
	}
	// Rebuild the version 10 shape: no schema 12 columns, and the schema 4
	// triggers on five tables.
	dropMirrorSearchColumns(t, store.database)
	for _, table := range []string{"mirror_memberships", "mirror_mailboxes", "mirror_sync_catalog", "mirror_sources", "mirror_search_documents"} {
		for _, operation := range []string{"INSERT", "UPDATE", "DELETE"} {
			if _, err := store.database.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER %s_search_%s AFTER %s ON %s BEGIN
UPDATE mirror_identity SET search_revision = search_revision + 1 WHERE singleton = 1; END`, table, operation, operation, table)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := store.database.ExecContext(t.Context(), "PRAGMA user_version = 10"); err != nil {
		t.Fatal(err)
	}
	if count := countTriggers(globalTriggers); count != 15 {
		t.Fatalf("version 10 fixture has %d global triggers, want 15", count)
	}
	migrated, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorCreate)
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
	if count := countTriggers(globalTriggers); count != 0 || countTriggers("mirror_*_page_*") != pageTriggers {
		t.Fatalf("migration left %d global triggers or changed the %d page triggers", count, pageTriggers)
	}
	for index, query := range queries {
		if after := runMirrorFixtureSearch(t, reader, query); !reflect.DeepEqual(before[index], after) {
			t.Fatalf("search %+v changed across the migration:\nbefore %+v\nafter  %+v", query, before[index], after)
		}
	}
	var global int64
	if err := store.database.QueryRowContext(t.Context(), "SELECT search_revision FROM mirror_identity WHERE singleton = 1").Scan(&global); err != nil {
		t.Fatal(err)
	}
	commitMirrorSearchFixture(t, store, box, 99, searchCorpus()[0], true)
	var afterWrite int64
	if err := store.database.QueryRowContext(t.Context(), "SELECT search_revision FROM mirror_identity WHERE singleton = 1").Scan(&afterWrite); err != nil || afterWrite != global {
		t.Fatalf("a write after the migration moved the global search revision from %d to %d: %v", global, afterWrite, err)
	}
}
