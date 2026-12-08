//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	mirrorFixtureAccountA = "00000000-0000-4000-8000-000000000001"
	mirrorFixtureAccountB = "00000000-0000-4000-8000-000000000002"
	mirrorFixtureSource   = "Message-ID: <same@example.invalid>\r\n\r\nfixture\r\n"
)

func TestLinuxMirrorAcceptsTrustedBaseAliasesAndSealsPrivateSubtree(t *testing.T) {
	for _, name := range []string{"home alias", "XDG alias", "private subtree symlink", "shared writer", "private setgid"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			physical := filepath.Join(root, "physical")
			alias := filepath.Join(root, "alias")
			if err := os.Mkdir(physical, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("physical", alias); err != nil {
				t.Fatal(err)
			}
			home := physical
			environment := make(map[string]string)
			switch name {
			case "home alias":
				home = alias
			case "XDG alias":
				environment["XDG_DATA_HOME"] = alias
			}
			paths, err := statepaths.Resolve(home, func(variable string) string { return environment[variable] })
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(physical, ".local", "share", "mailcli")
			if name == "XDG alias" {
				want = filepath.Join(physical, "mailcli")
			}
			if paths.Data != want {
				t.Fatalf("data root %q, want %q", paths.Data, want)
			}
			switch name {
			case "private subtree symlink":
				if err := os.MkdirAll(filepath.Dir(paths.Data), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(physical, paths.Data); err != nil {
					t.Fatal(err)
				}
			case "shared writer":
				mirror := filepath.Join(paths.Data, "mirror")
				if err := os.MkdirAll(mirror, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(mirror, 0o770); err != nil {
					t.Fatal(err)
				}
			case "private setgid":
				mirror := filepath.Join(paths.Data, "mirror")
				if err := os.MkdirAll(mirror, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(mirror, 0o700|os.ModeSetgid); err != nil {
					t.Fatal(err)
				}
				if info, err := os.Stat(mirror); err != nil || info.Mode()&os.ModeSetgid == 0 {
					t.Fatalf("fixture lacks its setgid directory: %v", err)
				}
			}
			store, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorCreate)
			if name == "shared writer" {
				if store != nil || !errors.Is(err, privatefile.ErrUnsafe) {
					t.Fatalf("group-writable mirror accepted: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(paths.Data, "mirror", mirrorDatabaseName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("database opened in the group-writable mirror: %v", err)
				}
				return
			}
			if name == "private subtree symlink" {
				if store != nil || !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
					t.Fatalf("private subtree substitution was accepted: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(physical, "mirror", mirrorDatabaseName)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("database opened through private subtree alias: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Identity(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLinuxMirrorRevalidatesRestoredBlobPrefixAndIndexStamp(t *testing.T) {
	ctx := t.Context()
	paths := mirrorProcessFixture(t)
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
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
	if err := store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		return writeMirrorSyncProgress(ctx, transaction, mailbox, mirrorSyncProgress{coveredUIDNext: 4, historyDone: true})
	}); err != nil {
		t.Fatal(err)
	}
	key := mirrorFixtureKey(mailbox, 2)
	source := make([]byte, mirrorSearchReadLimit+(1<<10))
	header := "From: sender@example.invalid\r\nSubject: Copied original\r\nMessage-ID: <copied@example.invalid>\r\n\r\n"
	offset := copy(source, header)
	for offset < len(source) {
		offset += copy(source[offset:], "bounded source verification fixture body\r\n")
	}
	digest, err := store.CommitSource(ctx, key, mailbox.Revision, bytes.NewReader(source), int64(len(source)), 0)
	if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256(source)) {
		t.Fatalf("unexpected original digest %s: %v", digest, err)
	}
	blob := filepath.Join(store.directory, "objects", key.AccountID, digest[:2], digest)
	replace := func(payload []byte) {
		t.Helper()
		old, err := os.Stat(blob)
		if err != nil {
			t.Fatal(err)
		}
		copied := filepath.Join(t.TempDir(), "copied")
		if err := os.WriteFile(copied, payload, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(copied, blob); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(blob)
		if err != nil || os.SameFile(info, old) {
			t.Fatalf("fixture did not replace the blob inode: %v", err)
		}
	}
	identity := func() (stamp, health string) {
		t.Helper()
		if err := store.database.QueryRowContext(ctx, `SELECT file_stamp, health FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
			key.AccountID, digest).Scan(&stamp, &health); err != nil {
			t.Fatal(err)
		}
		return stamp, health
	}
	oldStamp, _ := identity()
	replace(source)
	member, err := store.Membership(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	gateway := &LinuxReadGateway{store: store}
	prefix, err := gateway.readLocalPrefix(ctx, member, 4096)
	if err != nil || !bytes.Equal(prefix, source[:4096]) {
		t.Fatalf("copied original failed prefix verification: %v", err)
	}
	original, err := store.RawSource(ctx, key)
	if err != nil || !bytes.Equal(original, source) {
		t.Fatalf("copied original failed exact raw verification: %v", err)
	}
	if _, _, err := store.indexMirrorSearchBatch(ctx, accounts.Account{ID: key.AccountID}, mailbox.ID); err != nil {
		t.Fatal(err)
	}
	newStamp, health := identity()
	if newStamp == oldStamp || health != "verified" {
		t.Fatalf("indexing did not persist the independently verified replacement: health=%s", health)
	}
	var indexedStamp string
	if err := store.database.QueryRowContext(ctx, `SELECT file_stamp FROM mirror_search_documents
WHERE account_id = ? AND source_hash = ?`, key.AccountID, digest).Scan(&indexedStamp); err != nil || indexedStamp != newStamp {
		t.Fatalf("index and source stamp diverged: %v", err)
	}
	pinned, size, err := store.openRawSource(ctx, key)
	if err != nil || size != int64(len(source)) {
		t.Fatalf("verified stream could not pin the original: %v", err)
	}
	writer, err := os.OpenFile(blob, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(errors.Join(err, pinned.Close()))
	}
	_, err = writer.WriteAt([]byte{source[0] ^ 1}, 0)
	if err := errors.Join(err, writer.Close()); err != nil {
		t.Fatal(errors.Join(err, pinned.Close()))
	}
	count, readErr := pinned.Read(make([]byte, 4096))
	if closeErr := pinned.Close(); count != 0 || !errors.Is(readErr, privatefile.ErrChanged) || closeErr != nil {
		t.Fatalf("changed inode yielded %d trusted bytes: %v / %v", count, readErr, closeErr)
	}
	source[len(source)-1] ^= 1
	replace(source)
	if prefix, err := gateway.readLocalPrefix(ctx, member, 4096); prefix != nil || !errors.Is(err, privatefile.ErrBlobHash) {
		t.Fatalf("corruption outside the prefix exposed trusted bytes: %v", err)
	}
	if whole, err := gateway.readLocalPrefix(ctx, member, member.SourceLength); whole != nil || !errors.Is(err, privatefile.ErrBlobHash) {
		t.Fatalf("a whole read without the stamp exposed corrupt bytes: %v", err)
	}
	if raw, err := store.RawSource(ctx, key); raw != nil || !errors.Is(err, privatefile.ErrBlobHash) {
		t.Fatalf("corruption exposed raw bytes: %v", err)
	}
	if _, err := store.auditMirrorBlobs(ctx, mailbox); err != nil {
		t.Fatal(err)
	}
	corruptStamp, health := identity()
	if health != "corrupt" || corruptStamp != "" {
		t.Fatalf("corrupt copy received a verified stamp: health=%s", health)
	}
}

func TestLinuxMirrorCollectionPreservesDurableReferences(t *testing.T) {
	for _, test := range []struct {
		name  string
		keeps bool
	}{
		{"retired unique content", false},
		{"live duplicate", true},
		{"draft attachment", true},
		{"retained effect", true},
		{"former generation", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			paths := mirrorProcessFixture(t)
			store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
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
			digest := seedMirrorCollectionSource(t, store, mailbox, test.name == "live duplicate")
			objectPath := filepath.Join(store.directory, "objects", mailbox.AccountID, digest[:2], digest)
			switch test.name {
			case "draft attachment":
				service := mail.NewServiceWithTransport(nil, filepath.Join(paths.Data, "drafts"), mail.SendTransport{})
				if _, err := service.CreateDraft(ctx, mail.CreateDraftRequest{Kind: mail.DraftKindNew,
					Input: mail.DraftInput{Attachments: []string{objectPath}, Subject: "Synthetic retained source",
						To: []mail.Recipient{{Address: "draft-fixture@example.invalid"}}}}); err != nil {
					t.Fatal(err)
				}
			case "retained effect":
				identity, err := store.Identity(ctx)
				if err != nil {
					t.Fatal(err)
				}
				intent := mirrorEffectIntent{Epoch: identity.ReferenceEpoch, Source: mirrorFixtureKey(mailbox, 2), Command: "MOVE", Destination: "Archive"}
				number, err := intent.operationID()
				if err != nil {
					t.Fatal(err)
				}
				if err := store.saveEffect(ctx, number, mirrorEffectRecord{phase: mirrorEffectSettled, certainty: "complete",
					effect: mirrorEffect{Intent: intent}}, false); err != nil {
					t.Fatal(err)
				}
			case "former generation":
				mailbox.UIDValidity++
				if _, err := store.ObserveMailbox(ctx, mailbox); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if deferred, err := store.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, ""); err != nil || deferred != nil {
					t.Fatal(deferred, err)
				}
				want := int64(len(mirrorPreviousSource))
				if test.keeps {
					want += int64(len(mirrorFixtureSource))
					payload, err := os.ReadFile(objectPath)
					if err != nil || string(payload) != mirrorFixtureSource {
						t.Fatalf("reachable object bytes were lost: %v", err)
					}
				} else if _, err := os.Lstat(objectPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unreferenced test object still occupies space: %v", err)
				}
				assertMirrorCollectionBytes(t, store, want)
			}
		})
	}
}

// Unreadable draft state defers collection with its reason and keeps every
// candidate; once the drafts are readable the same source is collected.
func TestLinuxMirrorCollectionDefersOnUnreadableDrafts(t *testing.T) {
	ctx := t.Context()
	paths := mirrorProcessFixture(t)
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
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
	digest := seedMirrorCollectionSource(t, store, mailbox, false)
	objectPath := filepath.Join(store.directory, "objects", mailbox.AccountID, digest[:2], digest)
	drafts := filepath.Join(paths.Data, "drafts")
	if err := os.MkdirAll(drafts, 0o700); err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(drafts, "draft_000000000000000000000000.json")
	if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	deferred, err := store.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, "")
	if err != nil || deferred == nil || deferred.State != "deferred" || deferred.Reason != "draft_store_unreadable" {
		t.Fatalf("unreadable drafts = %+v, %v", deferred, err)
	}
	if payload, err := os.ReadFile(objectPath); err != nil || string(payload) != mirrorFixtureSource {
		t.Fatalf("a deferred pass removed a candidate: %v", err)
	}
	assertMirrorCollectionBytes(t, store, int64(len(mirrorPreviousSource)+len(mirrorFixtureSource)))
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if deferred, err := store.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, ""); err != nil || deferred != nil {
		t.Fatalf("readable drafts = %+v, %v", deferred, err)
	}
	if _, err := os.Lstat(objectPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("collection after recovery kept the object: %v", err)
	}
}

// A draft directory change during the dependency scan defers collection as
// incomplete, not as an unreadable store, and keeps every candidate.
func TestLinuxMirrorCollectionDefersOnConcurrentDraftChange(t *testing.T) {
	ctx := t.Context()
	paths := mirrorProcessFixture(t)
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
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
	digest := seedMirrorCollectionSource(t, store, mailbox, false)
	objectPath := filepath.Join(store.directory, "objects", mailbox.AccountID, digest[:2], digest)
	drafts := filepath.Join(paths.Data, "drafts")
	if err := os.MkdirAll(drafts, 0o700); err != nil {
		t.Fatal(err)
	}
	for index := range 3000 {
		ref := fmt.Sprintf("draft_%024d", index)
		if err := os.WriteFile(filepath.Join(drafts, ref+".json"), fmt.Appendf(nil, `{"ref":%q}`, ref), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	watch, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.InotifyAddWatch(watch, drafts, unix.IN_OPEN); err != nil {
		_ = unix.Close(watch)
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() {
		defer func() { _ = unix.Close(watch) }()
		buffer := make([]byte, 64<<10)
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			if _, err := unix.Poll([]unix.PollFd{{Fd: int32(watch), Events: unix.POLLIN}}, 100); err != nil && !errors.Is(err, unix.EINTR) {
				changed <- err
				return
			}
			// Any named open below the drafts directory is a draft record.
			if count, err := unix.Read(watch, buffer); err == nil && count > unix.SizeofInotifyEvent &&
				(*unix.InotifyEvent)(unsafe.Pointer(&buffer[0])).Len > 0 {
				changed <- os.WriteFile(filepath.Join(drafts, "concurrent-change"), nil, 0o600)
				return
			}
		}
		changed <- errors.New("the scan opened no draft record")
	}()
	deferred, err := store.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, "")
	if changeErr := <-changed; changeErr != nil {
		t.Fatal(changeErr)
	}
	if err != nil || deferred == nil || deferred.State != "deferred" || deferred.Reason != "draft_dependencies_incomplete" {
		t.Fatalf("draft change during the scan = %+v, %v", deferred, err)
	}
	if payload, err := os.ReadFile(objectPath); err != nil || string(payload) != mirrorFixtureSource {
		t.Fatalf("a deferred pass removed a candidate: %v", err)
	}
}

func TestLinuxMirrorCollectionCannotAttachAnUnlinkedOriginal(t *testing.T) {
	ctx := t.Context()
	paths := mirrorProcessFixture(t)
	collector, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
	if err != nil {
		t.Fatal(errors.Join(err, collector.Close()))
	}
	defer func() {
		if err := errors.Join(publisher.Close(), collector.Close()); err != nil {
			t.Error(err)
		}
	}()
	mailbox, err := collector.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	digest := seedMirrorCollectionSource(t, collector, mailbox, false)
	length := int64(len(mirrorFixtureSource))
	published, err := privatefile.PublishBlob(ctx, publisher.root, mailbox.AccountID, strings.NewReader(mirrorFixtureSource), length)
	if err != nil || published.Digest != digest {
		t.Fatalf("publisher could not reuse the original before attachment: %v", err)
	}
	if deferred, err := collector.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, ""); err != nil || deferred != nil {
		t.Fatal(deferred, err)
	}
	key := mirrorFixtureKey(mailbox, 3)
	for _, reuseOnly := range []bool{false, true} {
		if err := publisher.attachPublishedMirrorSource(ctx, key, mailbox.Revision, published, length, 0, reuseOnly); !errors.Is(err, ErrLinuxMirrorStale) {
			t.Fatalf("publisher attached an object removed before its transaction (reuse only %t): %v", reuseOnly, err)
		}
	}
	assertMirrorCollectionBytes(t, publisher, int64(len(mirrorPreviousSource)))
	if _, err := publisher.RawSource(ctx, key); !errors.Is(err, ErrLinuxMirrorSourceMissing) {
		t.Fatalf("failed attachment changed raw coverage: %v", err)
	}
	if got, err := publisher.CommitSource(ctx, key, mailbox.Revision, strings.NewReader(mirrorFixtureSource), length, 0); err != nil || got != digest {
		t.Fatalf("ordinary source retry did not restore verified bytes: %v", err)
	}
	if deferred, err := collector.collectAbsentMirrorSources(ctx, paths, mailbox.AccountID, ""); err != nil || deferred != nil {
		t.Fatal(deferred, err)
	}
	if got, err := publisher.RawSource(ctx, key); err != nil || string(got) != mirrorFixtureSource {
		t.Fatalf("collection released the concurrent publisher's live source: %v", err)
	}
	assertMirrorCollectionBytes(t, publisher, int64(len(mirrorPreviousSource))+length)
}

func seedMirrorCollectionSource(t *testing.T, store *LinuxMirror, mailbox LinuxMirrorMailbox, duplicate bool) string {
	t.Helper()
	ctx := t.Context()
	length := int64(len(mirrorFixtureSource))
	digest, err := store.CommitSource(ctx, mirrorFixtureKey(mailbox, 2), mailbox.Revision, strings.NewReader(mirrorFixtureSource), length, 0)
	if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorFixtureSource))) {
		t.Fatalf("failed to seed candidate source: %v", err)
	}
	if duplicate {
		if other, err := store.CommitSource(ctx, mirrorFixtureKey(mailbox, 3), mailbox.Revision,
			strings.NewReader(mirrorFixtureSource), length, 0); err != nil || other != digest {
			t.Fatalf("failed to seed live duplicate: %v", err)
		}
	}
	if err := store.commitSyncWindow(ctx, mailbox, nil, 2, 3, mirrorSyncProgress{coveredUIDNext: 4, historyDone: true}); err != nil {
		t.Fatal(err)
	}
	return digest
}

func assertMirrorCollectionBytes(t *testing.T, store *LinuxMirror, want int64) {
	t.Helper()
	var accounted, total int64
	err := store.database.QueryRowContext(t.Context(), `SELECT source_bytes, (SELECT COALESCE(sum(octet_length), 0)
FROM mirror_sources WHERE account_id = mirror_accounts.id) FROM mirror_accounts WHERE id = ?`, mirrorFixtureAccountA).Scan(&accounted, &total)
	if err != nil || accounted != want || total != want {
		t.Fatalf("retained source bytes accounted=%d, represented=%d, want=%d: %v", accounted, total, want, err)
	}
}

func TestLinuxMirrorUsesLinkedSQLiteAndStableIdentity(t *testing.T) {
	ctx := context.Background()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	if _, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh read-only store: %v", err)
	}
	if _, err := os.Lstat(paths.Data); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("opening an absent mirror created durable state")
	}
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := store.Identity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	boundID, err := paths.ReadStoreID(ctx)
	if err != nil || identity.StoreID != boundID || !mailref.ValidUUID(identity.ReferenceEpoch) || identity.IndexGeneration != 1 {
		t.Fatalf("mirror identity does not match its private root: %+v, %v", identity, err)
	}
	var version, sourceID, mode string
	if err := store.database.QueryRowContext(ctx, "SELECT sqlite_version(), sqlite_source_id()").Scan(&version, &sourceID); err != nil {
		t.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode = %q, error = %v", mode, err)
	}
	var synchronous int
	if err := store.database.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil || synchronous != 2 {
		t.Fatalf("synchronous mode = %d, want SQLite FULL (2): %v", synchronous, err)
	}
	linkedVersion, linkedNumber, linkedSource := sqlite3.Version()
	if version != linkedVersion || linkedNumber < mirrorMinimumSQLite || sourceID != linkedSource {
		t.Fatalf("SQLite identity mismatch: %s %s", version, sourceID)
	}
	t.Logf("SQLite version %s, source %s", version, sourceID)
	connection, err := store.database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.mirror_fts_probe USING fts5(content);
INSERT INTO mirror_fts_probe VALUES ('preserved message')`); err != nil {
		t.Fatal(err)
	}
	var matches int
	if err := connection.QueryRowContext(ctx, "SELECT count(*) FROM mirror_fts_probe WHERE content MATCH ?", "preserved").Scan(&matches); err != nil || matches != 1 {
		t.Fatalf("real FTS query found %d matches: %v", matches, err)
	}
	if err := errors.Join(connection.Close(), store.Close()); err != nil {
		t.Fatal(err)
	}
	readonly, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := readonly.Close(); err != nil {
			t.Error(err)
		}
	}()
	if got, err := readonly.Identity(ctx); err != nil || got != identity {
		t.Fatalf("reopening changed the reference identity: %+v, %v", got, err)
	}
	if err := readonly.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		_, err := transaction.ExecContext(ctx, "UPDATE mirror_identity SET index_generation = 2")
		return err
	}); !errors.Is(err, ErrLinuxMirrorReadOnly) {
		t.Fatalf("read-only mirror write: %v", err)
	}
}

func TestLinuxMirrorRejectsFutureSchemaAndSymlinkedWAL(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, string)
		want    error
	}{
		{"future schema", func(t *testing.T, directory string) {
			database := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: filepath.Join(directory, mirrorDatabaseName)})
			_, err := database.ExecContext(context.Background(), fmt.Sprintf("PRAGMA user_version = %d", mirrorSchemaVersion+1))
			if err := errors.Join(err, database.Close()); err != nil {
				t.Fatal(err)
			}
		}, ErrLinuxMirrorSchema},
		{"symlinked WAL", func(t *testing.T, directory string) {
			target := filepath.Join(t.TempDir(), "preserve")
			if err := os.WriteFile(target, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(directory, mirrorDatabaseName+"-wal")); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if contents, err := os.ReadFile(target); err != nil || string(contents) != "fixture" {
					t.Fatal("mirror modified an unrelated file through a substituted WAL")
				}
			})
		}, privatefile.ErrUnsafe},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
			store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
			if err != nil {
				t.Fatal(err)
			}
			directory := store.directory
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			test.prepare(t, directory)
			for _, mode := range []LinuxMirrorOpenMode{LinuxMirrorOpenExisting, LinuxMirrorCreate, LinuxMirrorReadOnly} {
				if reopened, err := OpenLinuxMirror(ctx, paths, mode); !errors.Is(err, test.want) {
					if reopened != nil {
						err = errors.Join(err, reopened.Close())
					}
					t.Fatalf("open mode %d: %v, want %v", mode, err, test.want)
				}
			}
		})
	}
}

func TestLinuxMirrorSeparatesMembershipsAccountsAndGenerations(t *testing.T) {
	ctx := t.Context()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	inbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	label := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "Tags/Work", 41)
	foreign := mirrorFixtureMailbox(t, store, mirrorFixtureAccountB, "INBOX", 41)
	epoch := int64(0)
	checkpoint := uint32(3)
	headers := []LinuxMirrorHeader{
		{UID: 1, InternalDate: &epoch, Flags: []string{"\\Seen"}, MessageID: "<same@example.invalid>", Headers: []byte("Subject: One\r\n")},
		{UID: 2, InternalDate: &epoch, MessageID: "<same@example.invalid>"},
		{UID: 3},
	}
	for _, mailbox := range []LinuxMirrorMailbox{inbox, label, foreign} {
		progress := LinuxMirrorInventory{CheckpointUID: &checkpoint, Complete: true}
		if err := store.CommitInventory(ctx, mailbox, headers, &progress); err != nil {
			t.Fatal(err)
		}
	}
	observed, err := store.Mailbox(ctx, mirrorFixtureAccountA, inbox.ServerName)
	if err != nil || !observed.Inventory.Complete || observed.Inventory.CheckpointUID == nil ||
		*observed.Inventory.CheckpointUID != checkpoint || !slices.Equal(observed.Roles, inbox.Roles) {
		t.Fatalf("inventory checkpoint or mailbox roles changed: %+v, %v", observed, err)
	}
	var digest string
	for _, mailbox := range []LinuxMirrorMailbox{inbox, label, foreign} {
		first := mirrorFixtureKey(mailbox, 1)
		second := mirrorFixtureKey(mailbox, 2)
		sourceLength := int64(len(mirrorFixtureSource))
		committed, err := store.CommitSource(ctx, first, mailbox.Revision, strings.NewReader(mirrorFixtureSource), sourceLength, 0)
		if err != nil || (digest != "" && committed != digest) {
			t.Fatalf("storage for %+v: %q, %v", first, committed, err)
		}
		digest = committed
		a, errA := store.Membership(ctx, first)
		b, errB := store.Membership(ctx, second)
		c, errC := store.Membership(ctx, mirrorFixtureKey(mailbox, 3))
		if err := errors.Join(errA, errB, errC); err != nil {
			t.Fatal(err)
		}
		if a.Key == b.Key || a.Header.MessageID != b.Header.MessageID || a.Header.InternalDate == nil ||
			b.Header.InternalDate == nil || *a.Header.InternalDate != *b.Header.InternalDate ||
			string(a.Header.Headers) != "Subject: One\r\n" || c.Header.InternalDate != nil ||
			c.Header.MessageID != "" || b.RawState != LinuxMirrorRawMissing {
			t.Fatalf("distinct membership evidence was conflated: %+v, %+v, %+v", a, b, c)
		}
		payload, err := store.RawSource(ctx, first)
		if err != nil || string(payload) != mirrorFixtureSource {
			t.Fatalf("original bytes for %+v: %v", first, err)
		}
	}
	blobA := filepath.Join(store.directory, "objects", mirrorFixtureAccountA, digest[:2], digest)
	blobB := filepath.Join(store.directory, "objects", mirrorFixtureAccountB, digest[:2], digest)
	infoA, errA := os.Stat(blobA)
	infoB, errB := os.Stat(blobB)
	if err := errors.Join(errA, errB); err != nil || os.SameFile(infoA, infoB) ||
		infoA.Mode().Perm() != 0o600 || infoB.Mode().Perm() != 0o600 {
		t.Fatalf("same digest was not an account-local private object: %v", err)
	}
	var sources, memberships int
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_sources").Scan(&sources); err != nil || sources != 2 {
		t.Fatalf("physical source rows = %d: %v", sources, err)
	}
	if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_memberships").Scan(&memberships); err != nil || memberships != 9 {
		t.Fatalf("membership rows = %d: %v", memberships, err)
	}
	crossAccount := mirrorFixtureKey(inbox, 1)
	crossAccount.AccountID = mirrorFixtureAccountB
	if _, err := store.RawSource(ctx, crossAccount); !errors.Is(err, ErrLinuxMirrorNotFound) {
		t.Fatalf("cross-account source lookup: %v", err)
	}
	updated := inbox
	updated.UIDValidity = 42
	fresh, err := store.ObserveMailbox(ctx, updated)
	if err != nil || fresh.ID != inbox.ID || fresh.Revision != inbox.Revision+1 ||
		fresh.Inventory.Complete || fresh.Inventory.CheckpointUID != nil {
		t.Fatalf("UIDVALIDITY did not reset coverage: %+v, %v", fresh, err)
	}
	if err := store.CommitInventory(ctx, inbox, headers, nil); !errors.Is(err, ErrLinuxMirrorStale) {
		t.Fatalf("stale header observation: %v", err)
	}
	stale := mirrorFixtureKey(inbox, 1)
	if _, err := store.RawSource(ctx, stale); !errors.Is(err, ErrLinuxMirrorNotFound) {
		t.Fatalf("former generation still resolved: %v", err)
	}
	oldSource := strings.NewReader(mirrorFixtureSource)
	if _, err := store.CommitSource(ctx, stale, inbox.Revision, oldSource, int64(oldSource.Len()), 0); !errors.Is(err, ErrLinuxMirrorStale) ||
		oldSource.Len() != len(mirrorFixtureSource) {
		t.Fatalf("stale source consumed input or committed: %v", err)
	}
	if err := store.CommitInventory(ctx, fresh, headers[:1], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RawSource(ctx, mirrorFixtureKey(fresh, 1)); !errors.Is(err, ErrLinuxMirrorSourceMissing) {
		t.Fatalf("reused UID borrowed an earlier generation's source: %v", err)
	}
	fresh.UIDValidity = inbox.UIDValidity
	if _, err := store.ObserveMailbox(ctx, fresh); !errors.Is(err, ErrLinuxMirrorStale) {
		t.Fatalf("retired generation was reactivated: %v", err)
	}
}

func TestLinuxMirrorKeepsRawAndCoverageOnRejectedPublication(t *testing.T) {
	ctx := t.Context()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	inbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	if err := store.CommitInventory(ctx, inbox, []LinuxMirrorHeader{{UID: 1}, {UID: 2}}, nil); err != nil {
		t.Fatal(err)
	}
	first, second := mirrorFixtureKey(inbox, 1), mirrorFixtureKey(inbox, 2)
	for _, test := range []struct {
		name   string
		length int64
		budget int64
		want   error
	}{
		{"oversize", LinuxMirrorMaximumSource + 1, 0, ErrLinuxMirrorSourceLimit},
		{"account budget", int64(len(mirrorFixtureSource)), 1, ErrLinuxMirrorSourceQuota},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := strings.NewReader(mirrorFixtureSource)
			if _, err := store.CommitSource(ctx, first, inbox.Revision, input, test.length, test.budget); !errors.Is(err, test.want) {
				t.Fatalf("source result: %v, want %v", err, test.want)
			}
			member, err := store.Membership(ctx, first)
			if err != nil || member.RawState != LinuxMirrorRawMissing {
				t.Fatalf("rejected raw publication changed coverage: %+v, %v", member, err)
			}
			if input.Len() != len(mirrorFixtureSource) {
				t.Fatal("a source rejected by its advertised size was read")
			}
		})
	}
	if err := store.CommitRawGap(ctx, second, inbox.Revision, LinuxMirrorRawDeferred); err != nil {
		t.Fatal(err)
	}
	original := strings.NewReader(mirrorFixtureSource)
	digest, err := store.CommitSource(ctx, first, inbox.Revision, original, int64(original.Len()), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitRawGap(ctx, first, inbox.Revision, LinuxMirrorRawOversize); err != nil {
		t.Fatal(err)
	}
	different := strings.NewReader("a different immutable message")
	if _, err := store.CommitSource(ctx, first, inbox.Revision, different, int64(different.Len()), 0); !errors.Is(err, ErrLinuxMirrorSourceConflict) {
		t.Fatalf("existing source replacement: %v", err)
	}
	payload, err := store.RawSource(ctx, first)
	if err != nil || string(payload) != mirrorFixtureSource {
		t.Fatalf("original changed after a conflicting publication: %v", err)
	}
	path := filepath.Join(store.directory, "objects", first.AccountID, digest[:2], digest)
	tampered := []byte(mirrorFixtureSource)
	tampered[len(tampered)-5] ^= 1
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if raw, err := store.RawSource(ctx, first); raw != nil || !errors.Is(err, ErrLinuxMirrorSourceCorrupt) {
		t.Fatalf("altered bytes were returned: %v", err)
	}
	original.Reset(mirrorFixtureSource)
	if _, err := store.CommitSource(ctx, second, inbox.Revision, original, int64(original.Len()), 0); !errors.Is(err, privatefile.ErrBlobHash) {
		t.Fatalf("altered object was reused: %v", err)
	}
	member, err := store.Membership(ctx, second)
	if err != nil || member.RawState != LinuxMirrorRawDeferred {
		t.Fatalf("rejected collision changed prior coverage: %+v, %v", member, err)
	}
	if contents, err := os.ReadFile(path); err != nil || string(contents) != string(tampered) {
		t.Fatalf("collision rewrote the retained object: %v", err)
	}
}

// mirrorGeneratedSource yields its remaining count of octets generated on the
// fly, so a source above LinuxMirrorMaximumSource needs no stored fixture.
type mirrorGeneratedSource struct{ remaining int64 }

func (source *mirrorGeneratedSource) Read(buffer []byte) (int, error) {
	if source.remaining == 0 {
		return 0, io.EOF
	}
	count := int(min(int64(len(buffer)), source.remaining))
	for index := range buffer[:count] {
		buffer[index] = 'g'
	}
	source.remaining -= int64(count)
	return count, nil
}

// A streamed original is stored with the bytes it delivers whatever size was
// advertised; the delivered bytes alone are held to the size limit, the
// account's room and the free-space reserve.
func TestLinuxMirrorCommitsTheDeliveredSourceLength(t *testing.T) {
	ctx := t.Context()
	store, err := OpenLinuxMirror(ctx, statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	inbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	if err := store.CommitInventory(ctx, inbox, []LinuxMirrorHeader{{UID: 1}, {UID: 2}, {UID: 3}, {UID: 4}}, nil); err != nil {
		t.Fatal(err)
	}
	larger := mirrorFixtureSource + "a tail the server did not advertise\r\n"
	var stored int64
	for _, test := range []struct {
		name       string
		uid        uint32
		source     string
		advertised int64
	}{
		{"delivered smaller than advertised", 1, mirrorFixtureSource, int64(len(mirrorFixtureSource)) + 7},
		{"delivered larger than advertised", 2, larger, int64(len(mirrorFixtureSource))},
	} {
		key := mirrorFixtureKey(inbox, test.uid)
		digest, err := store.CommitSource(ctx, key, inbox.Revision, strings.NewReader(test.source), test.advertised, 0)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		stored += int64(len(test.source))
		wantDigest := sha256.Sum256([]byte(test.source))
		var length, accountBytes int64
		if err := store.database.QueryRowContext(ctx, `SELECT s.octet_length, a.source_bytes FROM mirror_sources s
JOIN mirror_accounts a ON a.id = s.account_id WHERE s.account_id = ? AND s.sha256 = ?`, key.AccountID, digest).Scan(&length, &accountBytes); err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		raw, err := store.RawSource(ctx, key)
		if err != nil || string(raw) != test.source || digest != hex.EncodeToString(wantDigest[:]) ||
			length != int64(len(test.source)) || accountBytes != stored {
			t.Fatalf("%s stored %d octets with digest %s and account bytes %d: %v", test.name, length, digest, accountBytes, err)
		}
	}
	unchanged := func(name string, uid uint32) {
		t.Helper()
		member, err := store.Membership(ctx, mirrorFixtureKey(inbox, uid))
		if err != nil || member.SourceHash != "" || member.RawState != LinuxMirrorRawMissing {
			t.Fatalf("%s changed coverage: %+v, %v", name, member, err)
		}
	}
	// Advertised inside the room, the generated source crosses it and is
	// hashed to its end without being written; beyond the size limit it ends
	// as too large.
	beyond := &mirrorGeneratedSource{remaining: LinuxMirrorMaximumSource + 1}
	if _, err := store.CommitSource(ctx, mirrorFixtureKey(inbox, 3), inbox.Revision, beyond, 1, stored+1); !errors.Is(err, ErrLinuxMirrorSourceLimit) {
		t.Fatalf("a delivered source beyond the size limit: %v", err)
	}
	if beyond.remaining != 0 {
		t.Fatalf("the size limit stopped %d octets early", beyond.remaining)
	}
	unchanged("a source beyond the size limit", 3)
	// The free-space reserve holds the delivered bytes of a streamed source.
	space := mirrorSpace{fs: unix.Statfs_t{Bsize: 1, Bavail: 64}}
	if _, err := store.CommitSource(ctx, mirrorFixtureKey(inbox, 4), inbox.Revision,
		&mirrorSpaceReader{source: strings.NewReader(larger), space: space}, 16, 0); !errors.Is(err, ErrLinuxMirrorSpace) {
		t.Fatalf("a delivered source beyond the free-space reserve: %v", err)
	}
	unchanged("a source beyond the free-space reserve", 4)
	entries, err := os.ReadDir(filepath.Join(store.directory, "objects", inbox.AccountID))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".incoming.") {
			t.Fatalf("a rejected source left the staged file %s", entry.Name())
		}
	}
}

func TestLinuxMirrorReusesVerifiedSourceAtAccountQuota(t *testing.T) {
	ctx := t.Context()
	store, err := OpenLinuxMirror(ctx, statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	inbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	archive := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "Archive", 51)
	other := mirrorFixtureMailbox(t, store, mirrorFixtureAccountB, "Archive", 61)
	for _, mailbox := range []LinuxMirrorMailbox{inbox, archive, other} {
		if err := store.CommitInventory(ctx, mailbox, []LinuxMirrorHeader{{UID: 1}, {UID: 2}, {UID: 3}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	length := int64(len(mirrorFixtureSource))
	digest, err := store.CommitSource(ctx, mirrorFixtureKey(inbox, 1), inbox.Revision, strings.NewReader(mirrorFixtureSource), length, length)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.directory, "objects", inbox.AccountID, digest[:2], digest)
	original, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, payload string
		mailbox       LinuxMirrorMailbox
		length, quota int64
		unread        bool
		want          error
	}{
		{"different length", mirrorFixtureSource + "x", archive, length + 1, length, true, ErrLinuxMirrorSourceQuota},
		{"different bytes", "x" + mirrorFixtureSource[1:], archive, length, length, false, ErrLinuxMirrorSourceQuota},
		{"short stream", mirrorFixtureSource[:length-1], archive, length, length, false, ErrLinuxMirrorSourceQuota},
		{"long stream", mirrorFixtureSource + "x", archive, length, length, false, ErrLinuxMirrorSourceQuota},
		// Advertised inside the room, delivered beyond it with other bytes.
		{"different bytes crossing the room", "x" + mirrorFixtureSource[1:], archive, 3, length + 5, false, ErrLinuxMirrorSourceQuota},
		{"different account", mirrorFixtureSource, other, length, length - 1, true, ErrLinuxMirrorSourceQuota},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := mirrorFixtureKey(test.mailbox, 1)
			source := strings.NewReader(test.payload)
			if _, err := store.CommitSource(t.Context(), key, test.mailbox.Revision, source, test.length, test.quota); !errors.Is(err, test.want) {
				t.Fatalf("source result: %v, want %v", err, test.want)
			}
			if test.unread && source.Len() != len(test.payload) {
				t.Fatal("an ineligible object caused a body read")
			}
			membership, err := store.Membership(t.Context(), key)
			if err != nil || membership.SourceHash != "" || membership.RawState != LinuxMirrorRawMissing {
				t.Fatalf("rejected reuse changed coverage: %+v, %v", membership, err)
			}
		})
	}
	key := mirrorFixtureKey(archive, 1)
	reused, err := store.CommitSource(ctx, key, archive.Revision, strings.NewReader(mirrorFixtureSource), length, length)
	if err != nil || reused != digest {
		t.Fatalf("same-account reuse: %q, %v", reused, err)
	}
	raw, err := store.RawSource(ctx, key)
	if err != nil || string(raw) != mirrorFixtureSource {
		t.Fatalf("offline raw source: %v", err)
	}
	// Advertised inside the room, the identical original crosses it while it
	// is written and is attached to the stored object.
	crossing := mirrorFixtureKey(archive, 3)
	if reused, err := store.CommitSource(ctx, crossing, archive.Revision, strings.NewReader(mirrorFixtureSource), 3, length+5); err != nil || reused != digest {
		t.Fatalf("reuse after crossing the room: %q, %v", reused, err)
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(original, current) {
		t.Fatalf("reuse replaced the original object: %v", err)
	}
	accountObjects, err := os.ReadDir(filepath.Dir(filepath.Dir(path)))
	if err != nil || len(accountObjects) != 1 || accountObjects[0].Name() != digest[:2] {
		t.Fatalf("quota attempts created unexpected staging or shard entries: %v, %v", accountObjects, err)
	}
	objects, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(objects) != 1 || objects[0].Name() != digest {
		t.Fatalf("quota attempts created an additional object: %v, %v", objects, err)
	}
	var used, count int64
	if err := store.database.QueryRowContext(ctx, `SELECT source_bytes, (SELECT count(*) FROM mirror_sources)
FROM mirror_accounts WHERE id = ?`, inbox.AccountID).Scan(&used, &count); err != nil || used != length || count != 1 {
		t.Fatalf("reuse charged bytes or added an object: %d bytes, %d sources, %v", used, count, err)
	}
	if err := os.WriteFile(path, []byte("x"+mirrorFixtureSource[1:]), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CommitSource(ctx, mirrorFixtureKey(archive, 2), archive.Revision, strings.NewReader(mirrorFixtureSource), length, length); !errors.Is(err, privatefile.ErrBlobHash) {
		t.Fatalf("corrupt source reuse: %v", err)
	}
}

func TestLinuxMirrorBusyWriterPreservesCheckpoint(t *testing.T) {
	ctx := t.Context()
	paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	first, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	second, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
	if err != nil {
		t.Fatal(errors.Join(err, first.Close()))
	}
	t.Cleanup(func() {
		if err := errors.Join(first.Close(), second.Close()); err != nil {
			t.Error(err)
		}
	})
	mailbox := mirrorFixtureMailbox(t, first, mirrorFixtureAccountA, "INBOX", 41)
	writer, err := first.database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := writer.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Error(err)
		}
	}()
	deadline, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	uid := uint32(1)
	progress := LinuxMirrorInventory{CheckpointUID: &uid, Complete: true}
	if err := second.CommitInventory(deadline, mailbox, []LinuxMirrorHeader{{UID: uid}}, &progress); !errors.Is(err, ErrLinuxMirrorBusy) {
		t.Fatalf("contended write: %v", err)
	}
	saved, err := second.Mailbox(ctx, mailbox.AccountID, mailbox.ServerName)
	if err != nil || saved.Inventory.Complete || saved.Inventory.CheckpointUID != nil {
		t.Fatalf("contended write advanced inventory: %+v, %v", saved, err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := second.CommitInventory(ctx, mailbox, []LinuxMirrorHeader{{UID: uid}}, &progress); err != nil {
		t.Fatal(err)
	}
	saved, err = first.Mailbox(ctx, mailbox.AccountID, mailbox.ServerName)
	if err != nil || !saved.Inventory.Complete || saved.Inventory.CheckpointUID == nil || *saved.Inventory.CheckpointUID != uid {
		t.Fatalf("retried write did not fully commit: %+v, %v", saved, err)
	}
}

func TestLinuxMirrorConcurrentProcessesDeduplicateDurableBytes(t *testing.T) {
	t.Run("rename", func(t *testing.T) {
		testConcurrentMirrorPublication(t, "")
	})
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") == "1" {
		tracer, err := exec.LookPath("strace")
		if err != nil {
			t.Fatal(err)
		}
		t.Run("unnamed inode", func(t *testing.T) {
			testConcurrentMirrorPublication(t, tracer)
		})
	}
}

func testConcurrentMirrorPublication(t *testing.T, tracer string) {
	t.Helper()
	paths := mirrorProcessFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type sourceWorker struct {
		command *exec.Cmd
		input   io.WriteCloser
		output  *bufio.Reader
		trace   string
		waited  bool
	}
	var workers []sourceWorker
	defer func() {
		cancel()
		for _, worker := range workers {
			if !worker.waited {
				if err := worker.command.Wait(); err != nil {
					t.Log(err)
				}
			}
		}
	}()
	for _, uid := range []string{"2", "3"} {
		var prefix []string
		var trace string
		if tracer != "" {
			trace = filepath.Join(t.TempDir(), "link.trace")
			prefix = []string{tracer, "-f", "-e", "trace=renameat2,linkat", "-e", "inject=renameat2:error=ENOSYS", "-o", trace, "--"}
		}
		command := mirrorChildCommand(t, ctx, paths, "race", uid, prefix)
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		workers = append(workers, sourceWorker{command: command, input: stdin, output: bufio.NewReader(stdout), trace: trace})
	}
	for _, worker := range workers {
		if line, err := worker.output.ReadString('\n'); err != nil || line != "source ready\n" {
			t.Fatalf("writer did not reach the publication barrier: %q, %v", line, err)
		}
	}
	for _, worker := range workers {
		_, err := io.WriteString(worker.input, mirrorFixtureSource)
		if err := errors.Join(err, worker.input.Close()); err != nil {
			t.Fatal(err)
		}
	}
	linked, reused := 0, 0
	for index := range workers {
		worker := &workers[index]
		output, err := io.ReadAll(worker.output)
		waitErr := worker.command.Wait()
		worker.waited = true
		if err := errors.Join(err, waitErr); err != nil || !strings.Contains(string(output), "MAILCLI_MIRROR_FINISHED race committed") {
			t.Fatalf("concurrent publication failed: %s, %v", output, err)
		}
		if worker.trace != "" {
			calls, err := os.ReadFile(worker.trace)
			if err != nil {
				t.Fatal(err)
			}
			for call := range strings.SplitSeq(string(calls), "\n") {
				if strings.Contains(call, "linkat(") && strings.HasSuffix(call, " = 0") {
					linked++
				}
				if strings.Contains(call, "linkat(") && strings.Contains(call, " EEXIST ") {
					reused++
				}
			}
		}
	}
	if tracer != "" && (linked != 1 || reused != 1) {
		t.Fatalf("concurrent fallback published %d times and reused %d times", linked, reused)
	}
	for _, uid := range []string{"2", "3"} {
		if output, err := mirrorChildCommand(t, ctx, paths, "inspect", uid, nil).CombinedOutput(); err != nil ||
			!strings.Contains(string(output), "raw complete") {
			t.Fatalf("fresh process could not verify source for UID %s: %s, %v", uid, output, err)
		}
	}
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorFixtureSource)))
	var references, bytes int64
	if err := store.database.QueryRowContext(ctx, `SELECT count(*) FROM mirror_memberships WHERE raw_state = 'complete'
AND account_id = ? AND source_hash = ?`, mirrorFixtureAccountA, digest).Scan(&references); err != nil || references != 2 {
		t.Fatalf("expected two memberships for the single object: %d, %v", references, err)
	}
	if err := store.database.QueryRowContext(ctx, "SELECT source_bytes FROM mirror_accounts WHERE id = ?",
		mirrorFixtureAccountA).Scan(&bytes); err != nil || bytes != int64(len(mirrorFixtureSource)+len(mirrorPreviousSource)) {
		t.Fatalf("unique source bytes = %d, %v", bytes, err)
	}
}

func TestLinuxMirrorIndexGenerationLeavesDurableStateIntact(t *testing.T) {
	ctx := t.Context()
	paths := mirrorProcessFixture(t)
	draftRoot := filepath.Join(paths.Data, "drafts")
	service := mail.NewServiceWithTransport(nil, draftRoot, mail.SendTransport{})
	draft, err := service.CreateDraft(ctx, mail.CreateDraftRequest{
		Kind: mail.DraftKindNew,
		Input: mail.DraftInput{To: []mail.Recipient{{Address: "recipient@example.invalid"}},
			Subject: "Locally retained", Body: "Unsent review draft"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const effect = "controlled effect with uncertain result"
	var key LinuxMirrorMessageKey
	create := func() {
		store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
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
		key = mirrorFixtureKey(mailbox, 1)
		if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `UPDATE mirror_memberships SET parse_state = 'complete', index_generation = 1
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?`, key.AccountID, key.MailboxID, key.UIDValidity, key.UID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO mirror_effects VALUES (?, 'local-fixture', 1, 'observing', 'unknown', ?)`,
				key.AccountID, []byte(effect))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if member, err := store.Membership(ctx, key); err != nil || member.IndexGeneration != 1 || member.ParseState != "complete" {
			t.Fatalf("setup failed to commit derived evidence: %+v, %v", member, err)
		}
		if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE mirror_identity SET index_generation = 2 WHERE singleton = 1")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	create()
	paths.Cache = filepath.Join(t.TempDir(), "absent-cache")
	store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	identity, err := store.Identity(ctx)
	if err != nil || identity.IndexGeneration != 2 {
		t.Fatalf("fresh process identity has the wrong index generation: %+v, %v", identity, err)
	}
	member, err := store.Membership(ctx, key)
	if err != nil || member.IndexGeneration != 0 || member.ParseState != "complete" || member.RawState != LinuxMirrorRawComplete {
		t.Fatalf("index generation hid more than stale index data: %+v, %v", member, err)
	}
	if contents, err := store.RawSource(ctx, key); err != nil || string(contents) != mirrorPreviousSource {
		t.Fatalf("original did not survive generation change and empty-cache restart: %v", err)
	}
	durableDraft, err := mail.NewServiceWithTransport(nil, draftRoot, mail.SendTransport{}).GetDraft(context.Background(), draft.Ref)
	if err != nil || durableDraft.Revision != draft.Revision || durableDraft.Body != draft.Body {
		t.Fatalf("unsent draft did not survive generation change and empty-cache restart: %v", err)
	}
	var evidence []byte
	var certainty string
	if err := store.database.QueryRowContext(ctx, `SELECT evidence, certainty FROM mirror_effects
WHERE account_id = ? AND operation_id = 'local-fixture'`, key.AccountID).Scan(&evidence, &certainty); err != nil ||
		string(evidence) != effect || certainty != "unknown" {
		t.Fatalf("effect evidence did not survive generation change and empty-cache restart: %v", err)
	}
}

const (
	mirrorPreviousSource    = "Subject: Previous\r\n\r\nprevious committed source\r\n"
	mirrorBatchSecondSource = "Subject: Batch\r\n\r\nsecond source of one batch\r\n"
)

func mirrorProcessFixture(t *testing.T) statepaths.Paths {
	t.Helper()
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
	mailbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	first := uint32(1)
	if err := store.CommitInventory(ctx, mailbox, []LinuxMirrorHeader{{UID: 1}, {UID: 2}, {UID: 3}},
		&LinuxMirrorInventory{CheckpointUID: &first}); err != nil {
		t.Fatal(err)
	}
	original := strings.NewReader(mirrorPreviousSource)
	if _, err := store.CommitSource(ctx, mirrorFixtureKey(mailbox, 1), mailbox.Revision, original, int64(original.Len()), 0); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorFixtureSource)))
	shard := filepath.Join(store.directory, "objects", mirrorFixtureAccountA, digest[:2])
	if err := os.Mkdir(shard, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	return paths
}

func mirrorChildCommand(t *testing.T, ctx context.Context, paths statepaths.Paths, action, uid string, prefix []string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := append(prefix, executable, "-test.run=^TestMirrorSQLiteChild$")
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Env = append(os.Environ(), "MAILCLI_TEST_MIRROR_DATA="+paths.Data,
		"MAILCLI_TEST_MIRROR_ACTION="+action, "MAILCLI_TEST_MIRROR_UID="+uid)
	return command
}

// The fixture is invoked in a fresh copy of the test binary with the private
// root and action provided by its parent. The parent asserts the result.
func TestMirrorSQLiteChild(t *testing.T) {
	data := os.Getenv("MAILCLI_TEST_MIRROR_DATA")
	if data == "" {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	uid, err := strconv.ParseUint(os.Getenv("MAILCLI_TEST_MIRROR_UID"), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	action := os.Getenv("MAILCLI_TEST_MIRROR_ACTION")
	mode := LinuxMirrorOpenExisting
	switch action {
	case "inspect":
		mode = LinuxMirrorReadOnly
	case "initialize":
		mode = LinuxMirrorCreate
		if _, err := fmt.Fprintln(os.Stderr, "MAILCLI_MIRROR_BEGIN"); err != nil {
			t.Fatal(err)
		}
	}
	store, err := OpenLinuxMirror(t.Context(), statepaths.Paths{Data: data}, mode)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	if action == "initialize" {
		identity, err := store.Identity(t.Context())
		if err != nil || !mailref.ValidUUID(identity.ReferenceEpoch) {
			t.Fatalf("initialize mirror identity: %+v, %v", identity, err)
		}
		if _, err := fmt.Fprintln(os.Stdout, "MAILCLI_MIRROR_FINISHED", action+" committed"); err != nil {
			t.Fatal(err)
		}
		return
	}
	mailbox, err := store.Mailbox(t.Context(), mirrorFixtureAccountA, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	key := mirrorFixtureKey(mailbox, uint32(uid))
	if _, err := fmt.Fprintln(os.Stderr, "MAILCLI_MIRROR_BEGIN"); err != nil {
		t.Fatal(err)
	}
	switch action {
	case "inspect":
		previous, err := store.RawSource(t.Context(), mirrorFixtureKey(mailbox, 1))
		if err != nil || string(previous) != mirrorPreviousSource {
			t.Fatalf("existing source failed verification: %v", err)
		}
		payload, err := store.RawSource(t.Context(), key)
		var status string
		switch {
		case err == nil && (string(payload) == mirrorFixtureSource || key.UID == 3 && string(payload) == mirrorBatchSecondSource):
			status = "raw complete"
		case errors.Is(err, ErrLinuxMirrorSourceMissing) && payload == nil:
			status = "raw pending"
		default:
			t.Fatalf("invalid fresh source result: %v", err)
		}
		if mailbox.Inventory.CheckpointUID == nil {
			t.Fatal("previous inventory checkpoint disappeared")
		}
		if _, err := fmt.Fprintf(os.Stdout, "%s\ncheckpoint %d complete %t\n",
			status, *mailbox.Inventory.CheckpointUID, mailbox.Inventory.Complete); err != nil {
			t.Fatal(err)
		}
		return
	case "collect":
		if deferred, err := store.collectAbsentMirrorSources(t.Context(), statepaths.Paths{Data: data}, mirrorFixtureAccountA, ""); err != nil || deferred != nil {
			t.Fatal(deferred, err)
		}
	case "inventory":
		progress := LinuxMirrorInventory{CheckpointUID: &key.UID, Complete: true}
		err = store.CommitInventory(t.Context(), mailbox, []LinuxMirrorHeader{{UID: key.UID, MessageID: "<observed@example.invalid>"}}, &progress)
	case "batch":
		result := store.commitSourceBatch(t.Context(), mailbox.Revision, []mirrorBatchSource{
			{key: mirrorFixtureKey(mailbox, 2), data: []byte(mirrorFixtureSource)},
			{key: mirrorFixtureKey(mailbox, 3), data: []byte(mirrorBatchSecondSource)},
		}, 0, mirrorSpace{fs: unix.Statfs_t{Bsize: 4096, Bavail: 1 << 30}})
		if err = result.err; err == nil && (result.handled != 2 || len(result.deferred) != 0) {
			t.Fatalf("source batch handled %d with deferrals %+v", result.handled, result.deferred)
		}
	case "race", "source":
		var source io.Reader = strings.NewReader(mirrorFixtureSource)
		if action == "race" {
			source = io.MultiReader(&mirrorReadyReader{}, os.Stdin)
		}
		_, err = store.CommitSource(t.Context(), key, mailbox.Revision, source, int64(len(mirrorFixtureSource)), 0)
	default:
		t.Fatalf("unexpected fixture action %q", action)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrLinuxMirrorSpace):
			t.Fatal("source disk full", err)
		case errors.Is(err, ErrLinuxMirrorPermission):
			t.Fatal("source permission denied", err)
		case errors.Is(err, ErrLinuxMirrorIO):
			t.Fatal("source I/O failure", err)
		default:
			t.Fatal(err)
		}
	}
	if _, err := fmt.Fprintln(os.Stdout, "MAILCLI_MIRROR_FINISHED", action+" committed"); err != nil {
		t.Fatal(err)
	}
}

type mirrorReadyReader struct{}

func (*mirrorReadyReader) Read([]byte) (int, error) {
	if _, err := fmt.Fprintln(os.Stdout, "source ready"); err != nil {
		return 0, err
	}
	return 0, io.EOF
}

func TestLinuxMirrorSurvivesSystemCallFailuresAndProcessLoss(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		t.Skip("requires the native syscall-tracing fixture")
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	fixtures := map[string][]mirrorTraceCall{}
	for _, action := range []string{"source", "inventory"} {
		paths := mirrorProcessFixture(t)
		trace, output, err := runMirrorTrace(t, ctx, tracer, paths, action, "")
		if err != nil || !strings.Contains(output, action+" committed") {
			t.Fatalf("could not trace successful %s: %s, %v", action, output, err)
		}
		fixtures[action] = mirrorTraceWorker(t, trace)
		operations := make(map[string]int)
		for _, call := range fixtures[action] {
			operations[call.operation]++
		}
		t.Logf("%s fixture operations openat=%d fsync=%d fdatasync=%d renameat2=%d linkat=%d",
			action, operations["openat"], operations["fsync"], operations["fdatasync"], operations["renameat2"], operations["linkat"])
	}
	t.Run("initial schema transaction", func(t *testing.T) {
		dryRun := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
		trace, output, err := runMirrorTrace(t, ctx, tracer, dryRun, "initialize", "")
		if err != nil || !strings.Contains(output, "initialize committed") {
			t.Fatalf("could not trace initial schema creation: %s, %v", output, err)
		}
		target := mirrorTraceTarget(t, mirrorTraceWorker(t, trace), "pwrite64", "/mail.sqlite3-journal>", false)
		paths := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
		injection := fmt.Sprintf("%s:error=EIO:signal=SIGKILL:when=%d", target.operation, target.occurrence)
		trace, output, err = runMirrorTrace(t, ctx, tracer, paths, "initialize", injection)
		if err == nil || !strings.Contains(trace, "killed by SIGKILL") || !strings.Contains(trace, "/mail.sqlite3-journal>") ||
			strings.Contains(output, "initialize committed") {
			t.Fatalf("initial schema publication was not interrupted: %s, %v\n%s", output, err, trace)
		}
		if reopened, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly); !errors.Is(err, ErrLinuxMirrorSchema) || reopened != nil {
			if reopened != nil {
				err = errors.Join(err, reopened.Close())
			}
			t.Fatalf("an interrupted schema should remain unusable to read-only opens: %v", err)
		}
		if output, err := mirrorChildCommand(t, ctx, paths, "initialize", "2", nil).CombinedOutput(); err != nil ||
			!strings.Contains(string(output), "initialize committed") {
			t.Fatalf("fresh process could not finish initial schema: %s, %v", output, err)
		}
	})
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorFixtureSource)))
	for _, test := range []struct {
		name       string
		action     string
		syscalls   string
		anchor     string
		last       bool
		fault      string
		wantOutput string
		raw        string
		checkpoint string
		orphan     bool
	}{
		{"before temporary write", "source", "write", "/.incoming.", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", false},
		{"after temporary write", "source", "fsync", "/.incoming.", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", false},
		{"after temporary sync", "source", "renameat2", "RENAME_NOREPLACE", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", false},
		{"after publication", "source", "fsync", "/" + digest[:2] + ">", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", true},
		{"after directory sync", "source", "pwrite64", "/mail.sqlite3-wal>", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", true},
		{"before SQL commit sync", "source", "fdatasync fsync", "/mail.sqlite3-wal>", true, "error=EIO:signal=SIGKILL", "", "", "1 complete false", true},
		{"after SQL commit", "source", "write", "MAILCLI_MIRROR_FINISHED", false, "error=EIO:signal=SIGKILL", "", "complete", "1 complete false", true},
		{"before checkpoint commit", "inventory", "pwrite64", "/mail.sqlite3-wal>", false, "error=EIO:signal=SIGKILL", "", "pending", "1 complete false", false},
		{"after checkpoint commit", "inventory", "write", "MAILCLI_MIRROR_FINISHED", false, "error=EIO:signal=SIGKILL", "", "pending", "2 complete true", false},
		{"disk fills mid-source", "source", "write", "/.incoming.", false, "error=ENOSPC", "source disk full", "pending", "1 complete false", false},
		{"permission lost before source", "source", "openat", ".incoming.", false, "error=EACCES", "source permission denied", "pending", "1 complete false", false},
		{"temporary file sync fails", "source", "fsync", "/.incoming.", false, "error=EIO", "source I/O failure", "pending", "1 complete false", false},
		{"directory sync fails", "source", "fsync", "/" + digest[:2] + ">", false, "error=EIO", "source I/O failure", "pending", "1 complete false", true},
		{"disk fills mid-WAL", "source", "pwrite64", "/mail.sqlite3-wal>", false, "error=ENOSPC", "source disk full", "pending", "1 complete false", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := mirrorTraceTarget(t, fixtures[test.action], test.syscalls, test.anchor, test.last)
			paths := mirrorProcessFixture(t)
			injection := fmt.Sprintf("%s:%s:when=%d", target.operation, test.fault, target.occurrence)
			trace, output, err := runMirrorTrace(t, ctx, tracer, paths, test.action, injection)
			if err == nil || (test.wantOutput != "" && !strings.Contains(output, test.wantOutput)) {
				t.Fatalf("fault %s did not produce the expected failure: %s, %v", injection, output, err)
			}
			interrupted := false
			for line := range strings.SplitSeq(trace, "\n") {
				interrupted = interrupted || strings.Contains(line, target.operation+"(") && strings.Contains(line, test.anchor) &&
					(strings.Contains(line, "INJECTED") || strings.Contains(line, "= ?") || strings.Contains(line, "<unfinished ...>"))
			}
			if !interrupted || (test.wantOutput == "" && !strings.Contains(trace, "killed by SIGKILL")) {
				t.Fatalf("trace did not confirm the intended fault %s at %q:\n%s", injection, test.anchor, trace)
			}
			fresh, err := mirrorChildCommand(t, ctx, paths, "inspect", "2", nil).CombinedOutput()
			if err != nil || (test.raw != "" && !strings.Contains(string(fresh), "raw "+test.raw)) ||
				!strings.Contains(string(fresh), "checkpoint "+test.checkpoint) {
				t.Fatalf("fresh process observed wrong source or checkpoint: %s, %v", fresh, err)
			}
			object := filepath.Join(paths.Data, "mirror", "objects", mirrorFixtureAccountA, digest[:2], digest)
			payload, err := os.ReadFile(object)
			if test.orphan {
				if err != nil || string(payload) != mirrorFixtureSource {
					t.Fatalf("published object was lost or incomplete: %v", err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("interrupted operation unexpectedly published an object: %v", err)
			}
			if test.name == "after publication" {
				if result, err := mirrorChildCommand(t, ctx, paths, "source", "2", nil).CombinedOutput(); err != nil {
					t.Fatalf("verified orphan was not reusable: %s, %v", result, err)
				}
				if result, err := mirrorChildCommand(t, ctx, paths, "inspect", "2", nil).CombinedOutput(); err != nil ||
					!strings.Contains(string(result), "raw complete") {
					t.Fatalf("fresh process could not verify reused bytes: %s, %v", result, err)
				}
			}
		})
	}
}

func TestLinuxMirrorCollectionResumesAfterUnlinkBeforeCommit(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		return
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	seed := func() (statepaths.Paths, string) {
		t.Helper()
		paths := mirrorProcessFixture(t)
		store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorOpenExisting)
		if err != nil {
			t.Fatal(err)
		}
		mailbox, err := store.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
		if err != nil {
			t.Fatal(errors.Join(err, store.Close()))
		}
		digest := seedMirrorCollectionSource(t, store, mailbox, false)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		return paths, digest
	}
	sample, digest := seed()
	trace, output, err := runMirrorTrace(t, ctx, tracer, sample, "collect")
	if err != nil || !strings.Contains(trace, "unlinkat(") || !strings.Contains(output, "collect committed") {
		t.Fatalf("could not trace successful collection: %s, %v\n%s", output, err, trace)
	}
	target := mirrorTraceTarget(t, mirrorTraceWorker(t, trace), "fsync", "/"+digest[:2]+">", false)
	paths, digest := seed()
	trace, output, err = runMirrorTrace(t, ctx, tracer, paths, "collect",
		fmt.Sprintf("fsync:error=EIO:signal=SIGKILL:when=%d", target.occurrence))
	if err == nil || !strings.Contains(trace, "killed by SIGKILL") || strings.Contains(output, "collect committed") {
		t.Fatalf("collector was not interrupted before its commit: %s, %v\n%s", output, err, trace)
	}
	objectPath := filepath.Join(paths.Data, "mirror", "objects", mirrorFixtureAccountA, digest[:2], digest)
	if _, err := os.Lstat(objectPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("collector was not interrupted after physical unlink: %v", err)
	}
	assertDurable := func(want int64) {
		t.Helper()
		store, err := OpenLinuxMirror(ctx, paths, LinuxMirrorReadOnly)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := store.Close(); err != nil {
				t.Error(err)
			}
		}()
		assertMirrorCollectionBytes(t, store, want)
		mailbox, err := store.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		body, err := store.RawSource(ctx, mirrorFixtureKey(mailbox, 1))
		if err != nil || string(body) != mirrorPreviousSource {
			t.Fatalf("collection lost the independently live source: %v", err)
		}
	}
	want := int64(len(mirrorPreviousSource))
	assertDurable(want + int64(len(mirrorFixtureSource)))
	for range 2 {
		result, err := mirrorChildCommand(t, ctx, paths, "collect", "2", nil).CombinedOutput()
		if err != nil || !strings.Contains(string(result), "collect committed") {
			t.Fatalf("collector did not resume: %s, %v", result, err)
		}
		assertDurable(want)
	}
}

func TestLinuxMirrorNoClobberFallbackAndFilesystemRefusal(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		return
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const noRename = "renameat2:error=ENOSYS"
	sample := mirrorProcessFixture(t)
	trace, output, err := runMirrorTrace(t, ctx, tracer, sample, "source", noRename)
	if err != nil || !strings.Contains(trace, "O_TMPFILE") || !strings.Contains(trace, "linkat(") ||
		!strings.Contains(trace, "ENOSYS") || !strings.Contains(output, "source committed") {
		t.Fatalf("the actual fallback failed: %s, %v\n%s", output, err, trace)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(mirrorFixtureSource)))
	checkRaw := func(paths statepaths.Paths, state string) {
		t.Helper()
		output, err := mirrorChildCommand(t, ctx, paths, "inspect", "2", nil).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "raw "+state) {
			t.Fatalf("fresh process found wrong coverage: %s, %v", output, err)
		}
	}
	checkRaw(sample, "complete")
	target := mirrorTraceTarget(t, mirrorTraceWorker(t, trace), "fsync", "/"+digest[:2]+">", false)
	paths := mirrorProcessFixture(t)
	trace, output, err = runMirrorTrace(t, ctx, tracer, paths, "source", noRename,
		fmt.Sprintf("fsync:error=EIO:signal=SIGKILL:when=%d", target.occurrence))
	if err == nil || !strings.Contains(trace, "linkat(") || !strings.Contains(trace, "killed by SIGKILL") ||
		strings.Contains(output, "source committed") {
		t.Fatalf("crash did not interrupt fallback publication: %s, %v\n%s", output, err, trace)
	}
	var stat unix.Stat_t
	blob := filepath.Join(paths.Data, "mirror", "objects", mirrorFixtureAccountA, digest[:2], digest)
	if err := unix.Stat(blob, &stat); err != nil || stat.Nlink != 1 {
		t.Fatalf("interrupted fallback left a blocked digest entry: links=%d, %v", stat.Nlink, err)
	}
	checkRaw(paths, "pending")
	trace, output, err = runMirrorTrace(t, ctx, tracer, paths, "source", noRename)
	if err != nil || !strings.Contains(trace, "EEXIST") || !strings.Contains(output, "source committed") {
		t.Fatalf("fresh fallback could not reuse the verified object: %s, %v\n%s", output, err, trace)
	}
	checkRaw(paths, "complete")

	network := statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}
	trace, output, err = runMirrorTrace(t, ctx, tracer, network, "initialize",
		"fstatfs:poke_exit=@arg2=6969000000000000:when=1")
	if err == nil || !strings.Contains(trace, "NFS_SUPER_MAGIC") || !strings.Contains(output, ErrLinuxMirrorFilesystem.Error()) {
		t.Fatalf("NFS report did not reach the actual filesystem refusal: %s, %v\n%s", output, err, trace)
	}
	if _, err := os.Lstat(filepath.Join(network.Data, "mirror", mirrorDatabaseName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("SQLite was created on the refused filesystem: %v", err)
	}
}

func runMirrorTrace(t *testing.T, ctx context.Context, tracer string, paths statepaths.Paths, action string, injections ...string) (string, string, error) {
	t.Helper()
	tracePath := filepath.Join(t.TempDir(), "mirror.trace")
	prefix := []string{tracer, "-f", "-yy", "-s", "300", "-e", "trace=openat,write,pwrite64,fsync,fdatasync,renameat2,linkat,unlinkat,fstatfs", "-o", tracePath}
	for _, injection := range injections {
		if injection != "" {
			prefix = append(prefix, "-e", "inject="+injection)
		}
	}
	output, err := mirrorChildCommand(t, ctx, paths, action, "2", append(prefix, "--")).CombinedOutput()
	trace, readErr := os.ReadFile(tracePath)
	if readErr != nil {
		t.Fatal(errors.Join(readErr, err))
	}
	return string(trace), string(output), err
}

type mirrorTraceCall struct {
	operation  string
	occurrence int
	line       string
}

func mirrorTraceWorker(t *testing.T, trace string) []mirrorTraceCall {
	t.Helper()
	var worker string
	for line := range strings.SplitSeq(trace, "\n") {
		if strings.Contains(line, "MAILCLI_MIRROR_BEGIN") {
			worker, _, _ = strings.Cut(line, " ")
			break
		}
	}
	if _, err := strconv.Atoi(worker); err != nil {
		t.Fatalf("could not identify the fixture's locked thread: %s", trace)
	}
	var parsed []mirrorTraceCall
	counts := make(map[string]int)
	active := false
	for line := range strings.SplitSeq(trace, "\n") {
		thread, call, _ := strings.Cut(line, " ")
		if thread != worker {
			continue
		}
		operation, _, ok := strings.Cut(strings.TrimSpace(call), "(")
		if !ok || strings.ContainsAny(operation, " <") {
			continue
		}
		counts[operation]++
		active = active || strings.Contains(line, "MAILCLI_MIRROR_BEGIN")
		if active {
			parsed = append(parsed, mirrorTraceCall{operation, counts[operation], line})
		}
		if strings.Contains(line, "MAILCLI_MIRROR_FINISHED") {
			break
		}
	}
	return parsed
}

func mirrorTraceTarget(t *testing.T, calls []mirrorTraceCall, syscalls, anchor string, last bool) mirrorTraceCall {
	t.Helper()
	var target mirrorTraceCall
	for _, call := range calls {
		if slices.Contains(strings.Fields(syscalls), call.operation) && strings.Contains(call.line, anchor) {
			target = call
			if !last {
				break
			}
		}
	}
	if target.operation == "" {
		t.Fatalf("trace did not reach %s at %q: %+v", syscalls, anchor, calls)
	}
	return target
}

func mirrorFixtureMailbox(t testing.TB, store *LinuxMirror, account, name string, validity uint32) LinuxMirrorMailbox {
	t.Helper()
	mailbox, err := store.ObserveMailbox(t.Context(), LinuxMirrorMailbox{
		AccountID: account, ServerName: name, Delimiter: "/", Roles: []string{"\\Archive", "\\All"},
		Selectable: true, UIDValidity: validity,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func mirrorFixtureKey(mailbox LinuxMirrorMailbox, uid uint32) LinuxMirrorMessageKey {
	return LinuxMirrorMessageKey{
		AccountID: mailbox.AccountID, MailboxID: mailbox.ID, UIDValidity: mailbox.UIDValidity, UID: uid,
	}
}
