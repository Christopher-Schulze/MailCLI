//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/mailstore"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

const mirrorFixturePassword = "isolated mailbox transport fixture"

func BenchmarkLinuxMirrorSync(b *testing.B) {
	for _, name := range []string{"first", "unchanged"} {
		b.Run(name, func(b *testing.B) {
			var totalCPU time.Duration
			var peakRSS int64
			var totalReads int
			for range b.N {
				b.StopTimer()
				root := b.TempDir()
				fixture, port, ca := newLinuxMirrorFixture(b, root, true)
				fixture.mu.Lock()
				box := fixture.boxes["INBOX"]
				box.messages = box.messages[:32]
				box.next = 33
				fixture.mu.Unlock()
				pub, priv, err := credentials.GenerateServiceKey()
				if err != nil {
					b.Fatal(err)
				}
				input, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "reader@example.invalid", IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}})
				if err != nil {
					b.Fatal(err)
				}
				setup := runLinuxFixtureProcess(b, "TestMirrorCLIProcess", root, ca, input, []string{mirrorFixturePassword, priv}, 0, time.Minute, nil, "accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", pub, "--credential-fd", "3", "--unlock-fd", "4", "--json")
				if setup.Data.AccountChange == nil || setup.Data.AccountChange.InitialSync != "previewed" {
					b.Fatal("missing initial header preview")
				}
				syncAccount := func() (envelope, *os.ProcessState) {
					report, _, state := measureLinuxFixtureProcess(b, "TestMirrorCLIProcess", root, ca, nil, []string{priv}, 0, time.Minute, nil, "sync", "--account", setup.Data.AccountChange.Ref, "--unlock-fd", "3", "--json")
					return report, state
				}
				if name == "unchanged" {
					report, _ := syncAccount()
					verifyLinuxFixtureSync(b, report, 34)
				}
				before := fixture.rawReadCount()
				b.StartTimer()
				result, state := syncAccount()
				b.StopTimer()
				totalCPU += state.UserTime() + state.SystemTime()
				usage := state.SysUsage().(*syscall.Rusage)
				peakRSS = max(peakRSS, usage.Maxrss)
				verifyLinuxFixtureSync(b, result, 34)
				reads := fixture.rawReadCount() - before
				if name == "unchanged" && reads != 0 || name == "first" && reads != 34 {
					b.Fatalf("unexpected original fetches: %d", reads)
				}
				totalReads += reads
			}
			b.ReportMetric(float64(totalReads)/float64(b.N), "original_fetches/op")
			b.ReportMetric(float64(totalCPU.Nanoseconds())/float64(b.N), "child_cpu_ns/op")
			b.ReportMetric(float64(peakRSS)*1024, "child_peak_B")
		})
	}
}

func TestLinuxMirrorIdleWithoutArmedCallback(t *testing.T) {
	root := t.TempDir()
	fixture, port, ca := newLinuxMirrorFixture(t, root, true)
	idle := &mirrorFixtureWatch{earlyIdle: "after continuation", idleReady: make(chan struct{}, 1)}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	roots := x509.NewCertPool()
	pem, err := os.ReadFile(ca)
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		t.Fatal("fixture certificate", err)
	}
	client := imapclient.New()
	client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	}()
	config := transport.ImapConfig{Host: "127.0.0.1", Port: port, Username: "reader", Password: mirrorFixturePassword, ProfileID: "fixture", ProfileRevision: 1}
	supported, changed, err := client.WaitForMirrorIdle(t.Context(), config, "INBOX", time.Second, nil)
	if !supported || changed || err != nil {
		t.Fatalf("IDLE: %v %v %v", supported, changed, err)
	}
}

func TestLinuxMirrorCLIResumesAndReconcilesStandaloneMail(t *testing.T) {
	manifest, outputs := fixtureOutputContracts(t)
	for _, extension := range []string{"baseline", "qresync"} {
		t.Run(extension, func(t *testing.T) {
			root := t.TempDir()
			fixture, port, ca := newLinuxMirrorFixture(t, root, extension == "qresync")
			public, private, err := credentials.GenerateServiceKey()
			if err != nil {
				t.Fatal(err)
			}
			document := linuxSetupDocument{
				SchemaVersion: 1, PrimarySender: "reader@example.invalid",
				IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit},
			}
			input, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, input, []string{mirrorFixturePassword, private}, 0, 60*time.Second, nil,
				"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", public,
				"--credential-fd", "3", "--unlock-fd", "4", "--json")
			if !setup.OK || setup.Data.AccountChange == nil || setup.Data.AccountChange.InitialSync != "previewed" {
				t.Fatalf("setup did not commit its header preview: %+v", setup.Data.AccountChange)
			}
			ref := setup.Data.AccountChange.Ref
			accountID, err := mailref.DecodeAccount(ref)
			if err != nil {
				t.Fatal(err)
			}
			paths := statepaths.Paths{
				Data: filepath.Join(root, "data", "mailcli"), Config: filepath.Join(root, "config", "mailcli"),
				State: filepath.Join(root, "state", "mailcli"), Cache: filepath.Join(root, "cache", "mailcli"),
			}
			readMirror := func(verify func(*mailstore.LinuxMirror)) {
				t.Helper()
				store, err := mailstore.OpenLinuxMirror(t.Context(), paths, mailstore.LinuxMirrorReadOnly)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := store.Close(); err != nil {
						t.Error(err)
					}
				}()
				verify(store)
			}
			invoke := func(exit int, args ...string) envelope {
				t.Helper()
				flags := append(slices.Clone(args), "--account", ref, "--unlock-fd", "3", "--json")
				result, payload := captureLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, []string{private}, exit, 90*time.Second, nil, flags...)
				validateCommandFixture(t, payload, manifest, outputs)
				return result
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil || inbox.Inventory.CheckpointUID == nil || *inbox.Inventory.CheckpointUID != 1003 || inbox.Inventory.Complete {
					t.Fatalf("initial header checkpoint is wrong: %+v, %v", inbox, err)
				}
				for uid := uint32(1003); uid <= 1022; uid++ {
					item, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, uid))
					if err != nil || item.RawState != mailstore.LinuxMirrorRawMissing || len(item.Header.Headers) == 0 {
						t.Fatalf("preview UID %d: %+v, %v", uid, item, err)
					}
				}
				if _, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 1002)); !errors.Is(err, mailstore.ErrLinuxMirrorNotFound) {
					t.Fatalf("preview exceeded 20 inbox headers: %v", err)
				}
			})
			if fixture.rawReadCount() != 0 {
				t.Fatal("setup fetched historical body bytes")
			}
			fixture.mu.Lock()
			fixture.truncateNext = true
			fixture.mu.Unlock()
			failed := invoke(1, "sync")
			if failed.OK || failed.Error == nil || failed.Data.SyncResult == nil {
				t.Fatal("interrupted literal lost the resumable sync evidence")
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil || !inbox.Inventory.Complete {
					t.Fatalf("the interrupted raw source affected committed header coverage: %+v, %v", inbox, err)
				}
				if _, err := store.RawSource(t.Context(), fixtureMirrorKey(inbox, 1022)); !errors.Is(err, mailstore.ErrLinuxMirrorSourceMissing) {
					t.Fatalf("incomplete literal was treated as a committed source: %v", err)
				}
			})
			// Three bodies answer empty as a literal, a quoted string and NIL
			// although they advertise bytes: the sync stores none of them and
			// sends no NOOP (the fixture rejects one), it records them as
			// unavailable, and they stay queued for the next sync.
			fixture.mu.Lock()
			fixture.emptyNext, fixture.emptied = []string{"{0}\r\n", `""`, "NIL"}, map[int]string{}
			fixture.mu.Unlock()
			emptied := invoke(0, "sync")
			fixture.mu.Lock()
			emptiedUIDs := slices.Sorted(maps.Keys(fixture.emptied))
			fixture.emptyNext, fixture.emptied = nil, nil
			fixture.mu.Unlock()
			if emptied.Data.SyncResult == nil || len(emptiedUIDs) != 3 {
				t.Fatalf("the sync with empty bodies of UIDs %v lost its evidence: %+v", emptiedUIDs, emptied.Error)
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil {
					t.Fatal(err)
				}
				for _, uid := range emptiedUIDs {
					item, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, uint32(uid)))
					if err != nil || item.RawState != mailstore.LinuxMirrorRawUnavailable {
						t.Fatalf("UID %d answered empty is %+v, %v, want unavailable", uid, item.RawState, err)
					}
					if _, err := store.RawSource(t.Context(), fixtureMirrorKey(inbox, uint32(uid))); !errors.Is(err, mailstore.ErrLinuxMirrorSourceMissing) {
						t.Fatalf("UID %d answered empty was stored: %v", uid, err)
					}
				}
			})
			// Two bodies far longer than advertised come first in a batch and
			// reach its cut: the same sync streams and stores both as
			// delivered, and it ends without an error and an empty queue.
			fixture.mu.Lock()
			fixture.growNext = 2
			fixture.mu.Unlock()
			verifyLinuxFixtureSync(t, invoke(0, "sync"), 1024)
			fixture.mu.Lock()
			grown := slices.Clone(fixture.grown)
			fixture.mu.Unlock()
			if len(grown) != 2 {
				t.Fatalf("the sync grew the bodies of UIDs %v, want two", grown)
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil {
					t.Fatal(err)
				}
				want := fixture.snapshot("INBOX").messages
				for _, uid := range grown {
					contents, err := store.RawSource(t.Context(), fixtureMirrorKey(inbox, uint32(uid)))
					index := slices.IndexFunc(want, func(item mirrorFixtureMessage) bool { return item.uid == uid })
					if err != nil || index < 0 || string(contents) != want[index].source || !strings.HasSuffix(string(contents), strings.Repeat("x", 8192)) {
						t.Fatalf("the UID %d grown beyond its advertised size was not stored as delivered: %v", uid, err)
					}
				}
			})
			before := fixture.rawReadCount()
			fixture.mu.Lock()
			headersBefore := fixture.headers
			selectionsBefore, probesBefore, flagsBefore := fixture.examines, fixture.uidProbes, fixture.flagWindows
			fixture.mu.Unlock()
			verifyLinuxFixtureSync(t, invoke(0, "sync"), 1024)
			if fixture.rawReadCount() != before {
				t.Fatal("repeat sync fetched an unchanged raw source")
			}
			fixture.mu.Lock()
			headersAfter := fixture.headers
			selections, probes, flags := fixture.examines-selectionsBefore, fixture.uidProbes-probesBefore, fixture.flagWindows-flagsBefore
			fixture.mu.Unlock()
			t.Logf("stable %s sync wire counts: EXAMINE=%d UID-probes=%d flag-windows=%d header-windows=%d raw-reads=%d",
				extension, selections, probes, flags, headersAfter-headersBefore, fixture.rawReadCount()-before)
			if extension == "baseline" && (selections != 5 || probes != 22 || flags != 5) {
				t.Fatal("stable baseline sync lost its bounded selection and sequence reuse")
			}
			if extension == "qresync" && (selections != 4 || probes != 0 || flags != 0) {
				t.Fatal("stable QRESYNC sync performed unnecessary inventory operations")
			}
			if headersAfter != headersBefore {
				t.Fatalf("repeat sync fetched %d historical header windows", headersAfter-headersBefore)
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				fixture.mu.Lock()
				defer fixture.mu.Unlock()
				for name, expected := range fixture.boxes {
					local, err := store.Mailbox(t.Context(), accountID.AccountID, name)
					if err != nil {
						t.Fatal(err)
					}
					for _, item := range expected.messages {
						contents, err := store.RawSource(t.Context(), fixtureMirrorKey(local, uint32(item.uid)))
						if err != nil || string(contents) != item.source {
							t.Fatalf("retained source differs for %s UID %d: %v", name, item.uid, err)
						}
					}
				}
			})
			if extension == "qresync" {
				testLinuxMirrorVerificationRestart(t, fixture, accountID.AccountID, invoke, readMirror)
			}
			var retiredBlob string
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil {
					t.Fatal(err)
				}
				first, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 1))
				if err != nil || len(first.SourceHash) != 64 {
					t.Fatalf("missing disposable fixture source: %v", err)
				}
				retiredBlob = filepath.Join(paths.Data, "mirror", "objects", accountID.AccountID, first.SourceHash[:2], first.SourceHash)
			})
			fixture.replaceAndFlag()
			checked := invoke(0, "sync", "--check", "--require-complete").Data.SyncCheck
			if checked == nil || !checked.Complete || !checked.CountsMatch || len(checked.Mailboxes) != 2 {
				t.Fatalf("same counts should be independently comparable: %+v", checked)
			}
			for _, row := range checked.Mailboxes {
				if row.IdentityMatches == nil || *row.IdentityMatches != (row.ServerName == "Sent") {
					t.Fatalf("count equality hid changed UIDs in %+v", row)
				}
			}
			recent := invoke(0, "messages", "new", "--require-complete", "--limit", "3").Data.NewMessages
			if recent == nil || !recent.Complete || recent.NewCount != 1 || len(recent.Mailboxes) != 1 || len(recent.Mailboxes[0].Messages) != 1 {
				t.Fatalf("recent server view did not isolate the new UID: %+v", recent)
			}
			server, err := mailref.DecodeServer(recent.Mailboxes[0].Messages[0].ServerRef)
			if err != nil || server.AccountID != accountID.AccountID || server.UIDValidity != 71 ||
				server.UID != 1023 || !slices.Equal(server.MailboxPath, []string{"INBOX"}) {
				t.Fatalf("recent server reference %+v, %v", server, err)
			}
			if fixture.rawReadCount() != before {
				t.Fatal("a read-only comparison opened a raw server body")
			}
			verifyLinuxFixtureSync(t, invoke(0, "sync"), 1024)
			if _, err := os.Lstat(retiredBlob); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the verified expunge did not release its unique fixture object: %v", err)
			}
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 1)); !errors.Is(err, mailstore.ErrLinuxMirrorNotFound) {
					t.Fatalf("expunged UID was still visible: %v", err)
				}
				updated, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 2))
				if err != nil || !slices.Contains(updated.Header.Flags, "\\Seen") {
					t.Fatalf("server-side flag did not reconcile: %v", err)
				}
			})
			fixture.rebuildInbox()
			incomplete := invoke(3, "sync", "--check", "--require-complete")
			if !incomplete.OK || incomplete.Data.SyncCheck == nil || incomplete.Data.SyncCheck.Complete {
				t.Fatal("changed UIDVALIDITY produced a false complete comparison")
			}
			verifyLinuxFixtureSync(t, invoke(0, "sync"), 3)
			readMirror(func(store *mailstore.LinuxMirror) {
				inbox, err := store.Mailbox(t.Context(), accountID.AccountID, "INBOX")
				if err != nil || inbox.UIDValidity != 72 {
					t.Fatalf("rebuilt mailbox was not rebound: %+v, %v", inbox, err)
				}
				got, err := store.RawSource(t.Context(), fixtureMirrorKey(inbox, 2))
				if err != nil || !strings.Contains(string(got), "rebuilt") {
					t.Fatalf("reused UID inherited the old original: %v", err)
				}
			})
			if extension == "baseline" {
				fixture.mu.Lock()
				fixture.partialList = true
				fixture.mu.Unlock()
				partial := invoke(3, "sync", "--check", "--require-complete").Data.SyncCheck
				if partial == nil || partial.Complete || len(partial.Mailboxes) != 1 ||
					len(partial.Failures) != 1 || partial.Failures[0].Code != "mailbox_catalog_incomplete" {
					t.Fatalf("partial LIST was reported as a complete inventory: %+v", partial)
				}
				fixture.mu.Lock()
				fixture.partialList = true
				fixture.mu.Unlock()
				failed := invoke(1, "sync")
				if failed.Data.SyncResult == nil || len(failed.Data.SyncResult.Linux) != 1 ||
					failed.Data.SyncResult.Linux[0].Gap != "catalog_incomplete" {
					t.Fatal("a failed LIST lost the incomplete catalog evidence")
				}
				readMirror(func(store *mailstore.LinuxMirror) {
					sent, err := store.Mailbox(t.Context(), accountID.AccountID, "Sent")
					if err != nil || !sent.Inventory.Complete {
						t.Fatalf("partial catalog retired a previously verified mailbox: %+v, %v", sent, err)
					}
				})
				testLinuxMirrorSourceLimitsAndHealth(t, fixture, paths, accountID.AccountID, invoke)
				testLinuxMirrorConcurrentObservation(t, fixture, paths, ca, accountID.AccountID, invoke)
				testLinuxMirrorDeferredDoesNotStarveSmaller(t, fixture, paths, accountID.AccountID, invoke, readMirror)
				testLinuxMirrorNewMessagesForeignIdentity(t, paths, accountID.AccountID, invoke, func(args ...string) envelope {
					t.Helper()
					flags := append(slices.Clone(args), "--unlock-fd", "3", "--json")
					result, payload := captureLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, []string{private}, 0, 90*time.Second, nil, flags...)
					validateCommandFixture(t, payload, manifest, outputs)
					return result
				})
			}
		})
	}
}

// testLinuxMirrorNewMessagesForeignIdentity binds the mirror catalog to
// another receiving identity: messages new must not compare against it, must
// report the scanned window as unresolved with account_binding_changed and
// must keep its server refs readable from the server alone.
func testLinuxMirrorNewMessagesForeignIdentity(t *testing.T, paths statepaths.Paths, account string,
	invoke func(int, ...string) envelope, read func(...string) envelope) {
	t.Helper()
	address := url.URL{Scheme: "file", Path: filepath.Join(paths.Data, "mirror", "mail.sqlite3")}
	database, err := sql.Open("sqlite3", address.String())
	if err != nil {
		t.Fatal(err)
	}
	var rows int64
	changed, err := database.ExecContext(t.Context(), "UPDATE mirror_sync_catalog SET endpoint_scope = ? WHERE account_id = ?",
		[]byte(strings.Repeat("x", 32)), account)
	if err == nil {
		rows, err = changed.RowsAffected()
	}
	if err = errors.Join(err, database.Close()); err != nil || rows != 1 {
		t.Fatalf("the mirror catalog was not bound to another identity: %d rows, %v", rows, err)
	}
	result := invoke(3, "messages", "new", "--require-complete", "--limit", "3")
	recent := result.Data.NewMessages
	if recent == nil || recent.Complete || len(recent.Mailboxes) != 1 || len(recent.Failures) != 1 || result.Next == nil || result.Next.Do != "ask_user" {
		t.Fatalf("a foreign mirror produced a complete comparison: %+v, next %+v", recent, result.Next)
	}
	row, failure := recent.Mailboxes[0], recent.Failures[0]
	if row.State != mail.NewMailboxStateUnresolved || !strings.Contains(row.Reason, "mirror's receiving identity") ||
		row.ScannedMessages == 0 || row.NewCount != row.ScannedMessages || len(row.Messages) == 0 {
		t.Fatalf("the scanned window lost its unresolved evidence: %+v", row)
	}
	if failure.Code != "account_binding_changed" || failure.Mailbox != row.MailboxRef || failure.Message != row.Reason {
		t.Fatalf("the unresolved mailbox carries the wrong failure: %+v", failure)
	}
	message := read("messages", "get", row.Messages[0].ServerRef, "--view", "full").Data.Message
	if message == nil || message.Summary.LocalRef != "" || !message.ContentComplete {
		t.Fatalf("a server ref from the unresolved window was not read from the server: %+v", message)
	}
}

func testLinuxMirrorDeferredDoesNotStarveSmaller(t *testing.T, fixture *linuxMirrorFixture, paths statepaths.Paths, account string,
	invoke func(int, ...string) envelope, readMirror func(func(*mailstore.LinuxMirror))) {
	t.Helper()
	var retained uint64
	objects := filepath.Join(paths.Data, "mirror", "objects", account)
	if err := filepath.WalkDir(objects, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || len(entry.Name()) != 64 {
			return err
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			retained += uint64(info.Size())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	box := fixture.boxes["Sent"]
	box.modseq++
	small, large := mirrorFixtureMail("Sent", box.next, box.modseq), mirrorFixtureMail("Sent", box.next+1, box.modseq)
	large.source += strings.Repeat("This newer message exceeds the remaining budget.\r\n", 80)
	box.messages = append(box.messages, small, large)
	box.next += 2
	fixture.mu.Unlock()

	catalog, err := accounts.NewStore(paths).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(account)
	if err != nil {
		t.Fatal(err)
	}
	profile.MailboxPolicy.MaximumStoredBytes = retained + uint64(len(small.source))
	profile, err = accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := fixture.rawReadCount()
	report := fixtureMailboxReport(t, invoke(0, "sync"), "Sent")
	if report.Gap != "account_source_budget" || report.RawDeferred != 1 || report.RawPending != 0 || fixture.rawReadCount() != before+1 {
		t.Fatalf("newer unaffordable mail blocked an older eligible source: %+v, raw reads=%d", report, fixture.rawReadCount()-before)
	}
	readMirror(func(store *mailstore.LinuxMirror) {
		sent, err := store.Mailbox(t.Context(), account, "Sent")
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.RawSource(t.Context(), fixtureMirrorKey(sent, uint32(small.uid)))
		if err != nil || string(got) != small.source {
			t.Fatalf("eligible source unavailable offline: %v", err)
		}
		largeMember, err := store.Membership(t.Context(), fixtureMirrorKey(sent, uint32(large.uid)))
		if err != nil || largeMember.RawState != mailstore.LinuxMirrorRawDeferred || largeMember.SourceHash != "" {
			t.Fatalf("budget-rejected source was attached: %+v, %v", largeMember, err)
		}
	})
	report = fixtureMailboxReport(t, invoke(0, "sync"), "Sent")
	if report.RawDeferred != 1 || fixture.rawReadCount() != before+1 {
		t.Fatalf("retry spent a raw read on an unaffordable source: %+v", report)
	}

	fixture.mu.Lock()
	inbox := fixture.boxes["INBOX"]
	inbox.modseq++
	unique := mirrorFixtureMail("INBOX", inbox.next, inbox.modseq)
	unique.header = "From: peer@example.invalid\r\nSubject: Other\r\n\r\n"
	unique.source = unique.header + "short\r\n"
	duplicate := small
	duplicate.uid, duplicate.modseq = inbox.next+1, inbox.modseq
	inbox.messages = append(inbox.messages, unique, duplicate)
	inbox.next += 2
	fixture.mu.Unlock()
	before = fixture.rawReadCount()
	largeReserve := uint64(1 << 50)
	profile.MailboxPolicy.FreeSpaceReserveBytes = &largeReserve
	profile, err = accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report := fixtureMailboxReport(t, invoke(0, "sync"), "INBOX"); report.RawDeferred != 2 || fixture.rawReadCount() != before {
		t.Fatalf("disk reserve did not defer both fixture memberships: %+v", report)
	}
	profile.MailboxPolicy.FreeSpaceReserveBytes = nil
	if _, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	if report := fixtureMailboxReport(t, invoke(0, "sync"), "INBOX"); report.Gap != "account_source_budget" || report.RawDeferred != 1 || fixture.rawReadCount() != before+1 {
		t.Fatalf("quota retry failed to reuse the duplicate with one read: %+v, reads=%d", report, fixture.rawReadCount()-before)
	}
	readMirror(func(store *mailstore.LinuxMirror) {
		mailbox, err := store.Mailbox(t.Context(), account, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		got, err := store.RawSource(t.Context(), fixtureMirrorKey(mailbox, uint32(duplicate.uid)))
		if err != nil || string(got) != small.source {
			t.Fatalf("quota-reused source unavailable offline: %v", err)
		}
	})
}

func testLinuxMirrorVerificationRestart(t *testing.T, fixture *linuxMirrorFixture, account string,
	invoke func(int, ...string) envelope, readMirror func(func(*mailstore.LinuxMirror))) {
	t.Helper()
	verification := &mirrorFixtureVerification{refuseDelta: true}
	fixture.mu.Lock()
	fixture.boxes["INBOX"].modseq = 51
	fixture.verification = verification
	headersBefore := fixture.headers
	fixture.mu.Unlock()

	failed := invoke(1, "sync")
	if failed.OK || failed.Data.SyncResult == nil || len(failed.Data.SyncResult.Linux) != 1 ||
		len(failed.Data.SyncResult.Linux[0].Mailboxes) != 2 || failed.Data.SyncResult.Linux[0].Mailboxes[0].Gap == "" {
		t.Fatalf("interrupted verification lost its synchronization evidence: %+v", failed.Data.SyncResult)
	}
	readMirror(func(store *mailstore.LinuxMirror) {
		inbox, err := store.Mailbox(t.Context(), account, "INBOX")
		if err != nil || inbox.Inventory.Complete || inbox.UIDValidity != 71 {
			t.Fatalf("an interrupted historical window claimed complete inventory: %+v, %v", inbox, err)
		}
	})
	verifyLinuxFixtureSync(t, invoke(0, "sync"), 1024)
	readMirror(func(store *mailstore.LinuxMirror) {
		inbox, err := store.Mailbox(t.Context(), account, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		newest, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 1022))
		if err != nil || slices.Contains(newest.Header.Flags, `\Seen`) {
			t.Fatalf("resume repeated the already committed verification window: %+v, %v", newest, err)
		}
	})
	verifyLinuxFixtureSync(t, invoke(0, "sync"), 1024)
	fixture.mu.Lock()
	requested := slices.Clone(verification.checkpoints)
	windows := slices.Clone(verification.windows)
	headersAfter := fixture.headers
	fixture.verification = nil
	fixture.mu.Unlock()
	if !slices.Equal(requested, []int{50, 51}) || !slices.Equal(windows, []int{1022, 766, 766, 510, 254}) || headersAfter != headersBefore {
		t.Fatalf("unexpected durable verification evidence: QRESYNC anchors %v, window ends %v, header requests %d", requested, windows, headersAfter-headersBefore)
	}
	readMirror(func(store *mailstore.LinuxMirror) {
		inbox, err := store.Mailbox(t.Context(), account, "INBOX")
		if err != nil || !inbox.Inventory.Complete || inbox.UIDValidity != 71 {
			t.Fatalf("restarted inventory did not complete: %+v, %v", inbox, err)
		}
		for _, expected := range fixture.snapshot("INBOX").messages {
			item, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, uint32(expected.uid)))
			if err != nil || !slices.Equal(item.Header.Flags, strings.Fields(fixtureMirrorFlags(expected))) {
				t.Fatalf("restarted inventory disagrees with the fixture at UID %d: %+v, %v", expected.uid, item, err)
			}
		}
	})
}

func TestLinuxMirrorReportsUnsafeConfigAncestor(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "mailcli-path-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	if err := os.Chmod(root, 0o750); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "config")
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(config, 0o775); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"accounts", "list", "--json"},
		{"messages", "list", "--offline", "--json"},
		{"doctor", "--json"},
	} {
		response := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, "", nil, nil, 1, 10*time.Second, nil, args...)
		if response.OK || response.Error == nil || response.Error.Code != linuxPrivatePathUnsafeCode {
			t.Fatalf("%v: expected a classified unsafe path, got %+v", args, response.Error)
		}
		detail := response.Error.Message
		if args[0] == "doctor" {
			index := slices.IndexFunc(response.Data.Checks, func(check mail.Check) bool { return check.Name == "paths" })
			if index < 0 || response.Data.Checks[index].Code != linuxPrivatePathUnsafeCode {
				t.Fatalf("doctor did not classify its path check: %+v", response.Data.Checks)
			}
			if !strings.Contains(response.Error.Message, "state directory is unsafe") || response.Next == nil ||
				response.Next.Do != "fix_input" || !strings.Contains(response.Next.Why, "private XDG directory") ||
				!strings.Contains(response.Next.Why, "directory permissions") {
				t.Fatalf("doctor did not summarize path repair: %+v, next=%+v", response.Error, response.Next)
			}
			detail = response.Data.Checks[index].Detail
		}
		for _, expected := range []string{config, "0775", "can write", "chmod g-w", "XDG_CONFIG_HOME", "outside this tree"} {
			if !strings.Contains(detail, expected) {
				t.Fatalf("%v: missing %q in %q", args, expected, detail)
			}
		}
	}
	if err := os.Chmod(config, 0o755); err != nil {
		t.Fatal(err)
	}
	response := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, "", nil, nil, 0, 10*time.Second, nil, "accounts", "list", "--json")
	if !response.OK {
		t.Fatalf("correcting the fixture directory did not restore account listing: %+v", response.Error)
	}
}

func TestMirrorCLIProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_ACCOUNT_CHILD") != "1" {
		return
	}
	delimiter := slices.Index(os.Args, "--")
	if delimiter < 0 {
		t.Fatal("fixture command delimiter missing")
	}
	if interval := os.Getenv("MAILCLI_TEST_WATCH_INTERVAL"); interval != "" {
		parsed, err := time.ParseDuration(interval)
		if err != nil || parsed <= 0 {
			t.Fatalf("invalid MAILCLI_TEST_WATCH_INTERVAL %q: %v", interval, err)
		}
		linuxWatchInterval = parsed
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, closeCredentials := WithLinuxCredentialScope(ctx)
	ctx = WithLinuxMirror(ctx, func(ctx context.Context, paths statepaths.Paths, write bool) (LinuxMirrorBackend, error) {
		return mailstore.OpenLinuxMirrorForCommand(ctx, paths, write)
	}, mailstore.LinuxMirrorErrorCode, mailstore.ProbeLinuxSQLite)
	gateway := mailstore.NewLinuxReadGateway(ConfigureLinuxReadTransport)
	send, closeSend := NewLinuxSendTransport()
	code := Run(ctx, mail.NewServiceWithReadTransport(gateway, send), os.Args[delimiter+1:], os.Stdout, os.Stderr)
	stop()
	if err := errors.Join(gateway.Close(), closeSend(), closeCredentials()); err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}

func testLinuxMirrorSourceLimitsAndHealth(t *testing.T, fixture *linuxMirrorFixture, paths statepaths.Paths,
	account string, invoke func(int, ...string) envelope) {
	t.Helper()
	catalog, err := accounts.NewStore(paths).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(account)
	if err != nil {
		t.Fatal(err)
	}
	setPolicy := func(bytes uint64, reserve *uint64) {
		t.Helper()
		profile.MailboxPolicy.MaximumStoredBytes, profile.MailboxPolicy.FreeSpaceReserveBytes = bytes, reserve
		saved, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
		if err != nil {
			t.Fatal(err)
		}
		profile = saved
	}
	fixture.mu.Lock()
	box := fixture.boxes["Sent"]
	box.modseq++
	unmatched := mirrorFixtureMail("Sent", box.next, box.modseq)
	unmatched.source += strings.Repeat("This source has no local object of the same size.\r\n", 16)
	box.messages = append(box.messages, unmatched)
	box.next++
	fixture.mu.Unlock()
	before := fixture.rawReadCount()
	largeReserve := uint64(1 << 50)
	setPolicy(0, &largeReserve)
	disk := fixtureMailboxReport(t, invoke(0, "sync"), "Sent")
	if disk.Gap != "disk_space" || disk.RawDeferred != 1 || fixture.rawReadCount() != before {
		t.Fatalf("disk reserve did not defer an unread source: %+v", disk)
	}
	setPolicy(1, nil)
	quota := fixtureMailboxReport(t, invoke(0, "sync"), "Sent")
	if quota.Gap != "account_source_budget" || quota.RawDeferred != 1 || fixture.rawReadCount() != before {
		t.Fatalf("account quota did not defer an unread source: %+v", quota)
	}
	setPolicy(0, nil)
	verifyLinuxFixtureSync(t, invoke(0, "sync"), 4)
	store, err := mailstore.OpenLinuxMirror(t.Context(), paths, mailstore.LinuxMirrorReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	inbox, err := store.Mailbox(t.Context(), account, "INBOX")
	if err != nil {
		t.Fatal(errors.Join(err, store.Close()))
	}
	item, err := store.Membership(t.Context(), fixtureMirrorKey(inbox, 2))
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatal(err)
	}
	digest := item.SourceHash
	path := filepath.Join(paths.Data, "mirror", "objects", account, digest[:2], digest)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := slices.Clone(original)
	tampered[len(tampered)-4] ^= 1
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	before = fixture.rawReadCount()
	corrupt := fixtureMailboxReport(t, invoke(0, "sync"), "INBOX")
	if corrupt.Gap != "source_corrupt" || corrupt.RawCorrupt != 1 || corrupt.RawComplete != 0 || fixture.rawReadCount() != before {
		t.Fatalf("same-length damage was hidden or silently downloaded: %+v", corrupt)
	}
	retained := path + ".fixture-retained"
	if err := os.Rename(path, retained); err != nil {
		t.Fatal(err)
	}
	missing := fixtureMailboxReport(t, invoke(0, "sync"), "INBOX")
	if missing.Gap != "source_missing" || missing.RawMissing != 1 || missing.RawComplete != 0 {
		t.Fatalf("missing source coverage was inconsistent: %+v", missing)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	inaccessible := fixtureMailboxReport(t, invoke(0, "sync"), "INBOX")
	if inaccessible.Gap != "source_inaccessible" || inaccessible.RawInaccessible != 1 || inaccessible.RawComplete != 0 {
		t.Fatalf("unsafe permissions were not diagnosed: %+v", inaccessible)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	verifyLinuxFixtureSync(t, invoke(0, "sync"), 4)
	if fixture.rawReadCount() != before {
		t.Fatal("local source diagnosis performed remote body reads")
	}
}

func testLinuxMirrorConcurrentObservation(t *testing.T, fixture *linuxMirrorFixture, paths statepaths.Paths, ca, account string,
	invoke func(int, ...string) envelope) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(account)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := profile.IMAP
	config := transport.ImapConfig{
		Host: endpoint.Host, Port: endpoint.Port, Username: endpoint.Username, Password: mirrorFixturePassword,
		ProfileID: profile.ID, ProfileRevision: profile.Revision,
	}
	pemBytes, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemBytes) {
		t.Fatal("fixture CA is unreadable")
	}
	client, err := newLinuxMirrorClient(paths)
	if err != nil {
		t.Fatal(err)
	}
	independent := imapclient.New()
	client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	independent.TLSConfig = client.TLSConfig.Clone()
	store, err := mailstore.OpenLinuxMirror(ctx, paths, mailstore.LinuxMirrorOpenExisting)
	if err != nil {
		t.Fatal(errors.Join(err, client.Close(), independent.Close()))
	}
	defer func() {
		if err := errors.Join(store.Close(), client.Close(), independent.Close()); err != nil {
			t.Error(err)
		}
	}()
	pause := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
	fixture.mu.Lock()
	fixture.pause = pause
	fixture.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(pause.release) }) }
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := store.SyncAccount(ctx, paths, client, profile, config, mail.LinuxSyncRefresh)
		done <- err
	}()
	defer func() {
		release()
		cancel()
		if err := <-done; err != nil {
			t.Logf("concurrent sync ended during cleanup: %v", err)
		}
	}()
	select {
	case <-pause.ready:
	case <-ctx.Done():
		t.Fatal("refresh never reached the real IMAP publication barrier")
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, 40*time.Millisecond)
	_, waitErr := store.SyncAccount(waitCtx, paths, independent, profile, config, mail.LinuxSyncRefresh)
	cancelWait()
	var wait *statepaths.AccountOwnerWaitError
	if !errors.As(waitErr, &wait) || wait.ErrorCode() != "operation_timeout" || !errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("caller deadline did not stop the waiting account operation: %v", waitErr)
	}
	competing := invoke(1, "sync")
	if competing.OK || competing.Error == nil || competing.Error.Code != "imap_account_busy" {
		t.Fatalf("second process bypassed the held account synchronization owner: %+v", competing.Error)
	}
	fixture.mu.Lock()
	box := fixture.boxes["INBOX"]
	box.messages[0].seen = true
	box.modseq++
	fixture.mu.Unlock()
	err = independent.WithMirrorMailbox(ctx, config, "INBOX", imapclient.MirrorObserveOnly, imapclient.MirrorCheckpoint{},
		func(remote *imapclient.MirrorMailbox) error {
			batch, err := remote.Inventory(ctx, 0, 0, 1, imapclient.MirrorHeaders)
			if err != nil {
				return err
			}
			if len(batch.Entries) != 1 || !slices.Contains(batch.Entries[0].Flags, "\\Seen") {
				return errors.New("newer real IMAP observation lacks the changed flag")
			}
			current, err := store.Mailbox(ctx, profile.ID, "INBOX")
			if err != nil {
				return err
			}
			fresh, err := store.ObserveMailbox(ctx, current)
			if err != nil {
				return err
			}
			item := batch.Entries[0]
			return store.CommitInventory(ctx, fresh, []mailstore.LinuxMirrorHeader{
				{UID: item.UID, Flags: item.Flags, Headers: item.Header, DeclaredOctets: &item.Size, InternalDate: &item.InternalDate,
					MessageID: mail.NewMessageFromHeader("", item.Header, false).MessageID},
			}, nil)
		})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; !errors.Is(err, mailstore.ErrLinuxMirrorStale) {
		t.Fatalf("old in-flight headers overwrote a newer revision: %v", err)
	}
	mailbox, err := store.Mailbox(ctx, profile.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.Membership(ctx, fixtureMirrorKey(mailbox, 2))
	if err != nil || !slices.Contains(item.Header.Flags, "\\Seen") {
		t.Fatalf("newer committed flags were not retained: %+v, %v", item, err)
	}
	t.Run("check releases the WAL snapshot before remote UID reads", func(t *testing.T) {
		comparison, stop := context.WithTimeout(t.Context(), 20*time.Second)
		defer stop()
		block := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
		fixture.mu.Lock()
		fixture.uidPause = block
		fixture.mu.Unlock()
		var once sync.Once
		release := func() { once.Do(func() { close(block.release) }) }
		type observation struct {
			result mail.SyncCheckResult
			err    error
		}
		done := make(chan observation, 1)
		go func() {
			result, err := store.CheckAccount(comparison, independent, profile, config, mail.SyncCheckRequest{})
			done <- observation{result: result, err: err}
		}()
		defer release()
		select {
		case <-block.ready:
		case <-comparison.Done():
			t.Fatal("the comparison never reached the remote UID read")
		}
		if _, err := store.ObserveMailbox(comparison, mailbox); err != nil {
			t.Fatal(err)
		}
		address := url.URL{Scheme: "file", Path: filepath.Join(paths.Data, "mirror", "mail.sqlite3"), RawQuery: "_busy_timeout=0"}
		database, err := sql.Open("sqlite3", address.String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := database.Close(); err != nil {
				t.Error(err)
			}
		}()
		var busy, logFrames, checkedFrames int
		if err := database.QueryRowContext(comparison, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkedFrames); err != nil ||
			busy != 0 || logFrames != 0 || checkedFrames != 0 {
			t.Fatalf("blocked IMAP comparison pinned the WAL: %d/%d/%d, %v", busy, logFrames, checkedFrames, err)
		}
		release()
		select {
		case outcome := <-done:
			if outcome.err != nil || outcome.result.Complete || !slices.ContainsFunc(outcome.result.Failures, func(failure mail.SyncCheckFailure) bool {
				return failure.Mailbox == "INBOX" && failure.Code == mailstore.CodeLinuxMirrorChanged
			}) {
				t.Fatalf("a changed local snapshot was accepted: %+v, %v", outcome.result, outcome.err)
			}
		case <-comparison.Done():
			t.Fatal("the remote comparison did not finish after release")
		}
	})
	for _, test := range []struct {
		name     string
		deadline bool
		want     string
	}{
		{name: "caller cancellation", want: "operation_canceled"},
		{name: "elapsed deadline", deadline: true, want: "operation_timeout"},
	} {
		t.Run("sync "+test.name+" after the account lock", func(t *testing.T) {
			operation, stop := context.WithCancel(ctx)
			if test.deadline {
				operation, stop = context.WithTimeout(ctx, 2*time.Second)
			}
			defer stop()
			block := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
			fixture.mu.Lock()
			fixture.pause = block
			fixture.mu.Unlock()
			var once sync.Once
			release := func() { once.Do(func() { close(block.release) }) }
			defer release()
			done := make(chan error, 1)
			go func() {
				_, err := store.SyncAccount(operation, paths, client, profile, config, mail.LinuxSyncRefresh)
				done <- err
			}()
			select {
			case <-block.ready:
			case err := <-done:
				t.Fatalf("refresh ended before the IMAP inventory inside the account lock: %v", err)
			case <-ctx.Done():
				t.Fatal("refresh never reached the IMAP inventory inside the account lock")
			}
			if !test.deadline {
				stop()
			}
			<-operation.Done()
			release()
			var syncErr error
			select {
			case syncErr = <-done:
			case <-ctx.Done():
				t.Fatal("the interrupted refresh did not return")
			}
			failure := linuxSyncCommandError(syncErr, mailstore.LinuxMirrorErrorCode)
			if code := errorCode(failure); code != test.want || !strings.Contains(failure.Error(), "committed progress is retained") {
				t.Fatalf("interrupted sync = %q (%v) from %v, want %s", code, failure, syncErr, test.want)
			}
		})
	}
}

func fixtureMailboxReport(t *testing.T, response envelope, name string) mail.LinuxSyncMailboxReport {
	t.Helper()
	if !response.OK || response.Data.SyncResult == nil || len(response.Data.SyncResult.Linux) != 1 {
		t.Fatalf("expected Linux mailbox evidence for %s: %+v", name, response.Error)
	}
	for _, row := range response.Data.SyncResult.Linux[0].Mailboxes {
		if row.ServerName == name {
			return row
		}
	}
	t.Fatalf("no Linux mailbox evidence for %s", name)
	return mail.LinuxSyncMailboxReport{}
}

func fixtureMirrorKey(mailbox mailstore.LinuxMirrorMailbox, uid uint32) mailstore.LinuxMirrorMessageKey {
	return mailstore.LinuxMirrorMessageKey{AccountID: mailbox.AccountID, MailboxID: mailbox.ID, UIDValidity: mailbox.UIDValidity, UID: uid}
}

func verifyLinuxFixtureSync(t testing.TB, response envelope, want int) {
	t.Helper()
	if !response.OK || response.Data.SyncResult == nil || len(response.Data.SyncResult.Linux) != 1 {
		t.Fatalf("expected standalone sync coverage: %+v", response.Error)
	}
	coverage := response.Data.SyncResult.Linux[0]
	headers, raw := 0, 0
	if !coverage.CatalogKnown || coverage.SelectedMailboxes != 2 || coverage.ObservedMailboxes != 2 {
		t.Fatalf("catalog or selectable scope incomplete: %+v", coverage)
	}
	for _, mailbox := range coverage.Mailboxes {
		if !mailbox.InventoryComplete || mailbox.ServerMessages == nil || mailbox.HeaderCount != int(*mailbox.ServerMessages) {
			t.Fatalf("incomplete mailbox: %+v", mailbox)
		}
		headers += mailbox.HeaderCount
		raw += mailbox.RawComplete
	}
	if headers != want || raw != want {
		t.Fatalf("synced %d headers and %d sources, want %d each", headers, raw, want)
	}
}

type mirrorFixtureMessage struct {
	uid    int
	modseq int
	seen   bool
	flags  []string
	header string
	source string
}

type mirrorFixtureBox struct {
	validity int
	next     int
	modseq   int
	messages []mirrorFixtureMessage
	vanished []mirrorFixtureMessage
}

type linuxMirrorFixture struct {
	mu           sync.Mutex
	boxes        map[string]*mirrorFixtureBox
	qresync      bool
	bodies       int
	headers      int
	excerptReads int
	examines     int
	uidProbes    int
	flagWindows  int
	connections  int
	active       int
	truncateNext bool
	// growNext grows the source of that many next INBOX bodies it writes far
	// beyond their advertised size; grown records their UIDs.
	growNext int
	grown    []int
	// emptyNext answers the next INBOX bodies at offset zero with these empty
	// values although they advertise bytes; emptied keeps the value of each
	// such UID for every later request until it is cleared.
	emptyNext    []string
	emptied      map[int]string
	partialList  bool
	pause        *mirrorFixturePause
	uidPause     *mirrorFixturePause
	verification *mirrorFixtureVerification
	mutations    *mirrorFixtureMutations
	sending      *mirrorFixtureSending
	watching     *mirrorFixtureWatch
	// examineHook runs with the running EXAMINE count before the selection
	// is written; it may change the fixture under its own lock.
	examineHook func(examines int)
}

type mirrorFixtureSending struct {
	appends         int
	searches        int
	appendUID       string
	failAppend      bool
	loseAppend      bool
	beforeAppendAck func() error
}

type mirrorFixtureWatch struct {
	earlyIdle  string
	dropDone   bool
	idleReady  chan struct{}
	idleChange chan struct{}
	idleBox    string
	timeout    time.Duration
	logins     int
	authReject bool
	// authUnavailable answers that many LOGINs with NO [UNAVAILABLE].
	authUnavailable int
	listFails       int
	lists           []time.Time
	rawPause        *mirrorFixturePause
}

type mirrorFixtureMutations struct {
	copyCount    int
	storeCount   int
	expungeCount int
	nativeMove   bool
	uidExpunge   bool
	discardReply bool
	noCopyUID    bool
	restrict     bool
	duplicate    bool
	condstore    bool
	conflict     bool
	sentName     string
	pause        *mirrorFixturePause
}

type mirrorFixturePause struct {
	ready   chan struct{}
	release chan struct{}
}

type mirrorFixtureVerification struct {
	refuseDelta bool
	checkpoints []int
	windows     []int
}

func newLinuxMirrorFixture(t testing.TB, root string, qresync bool) (*linuxMirrorFixture, int, string) {
	t.Helper()
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certificate.Close)
	caFile := filepath.Join(root, "mirror-ca.pem")
	cert := certificate.TLS.Certificates[0]
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &linuxMirrorFixture{qresync: qresync, boxes: map[string]*mirrorFixtureBox{
		"INBOX": {validity: 71, next: 1023, modseq: 50}, "Sent": {validity: 26, next: 3, modseq: 50},
	}}
	for name, box := range fixture.boxes {
		for uid := 1; uid < box.next; uid++ {
			box.messages = append(box.messages, mirrorFixtureMail(name, uid, 50))
		}
	}
	var sessions sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			connection, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			// A previous subprocess can leave a LOGOUT command in flight.
			fixture.mu.Lock()
			fixture.connections++
			fixture.active++
			fixture.mu.Unlock()
			sessions.Go(func() {
				defer func() {
					fixture.mu.Lock()
					fixture.active--
					fixture.mu.Unlock()
				}()
				if err := fixture.serve(connection); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EPIPE) &&
					!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, errFixtureInterruptedRaw) {
					t.Error(err)
				}
			})
		}
	}()
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
		<-done
		sessions.Wait()
	})
	return fixture, listener.Addr().(*net.TCPAddr).Port, caFile
}

func mirrorFixtureMail(name string, uid, modseq int) mirrorFixtureMessage {
	header := fmt.Sprintf("From: sender@example.invalid\r\nSubject: %s %d\r\nMessage-ID: <%s-%d@example.invalid>\r\n\r\n", name, uid, name, uid)
	return mirrorFixtureMessage{uid: uid, modseq: modseq, header: header, source: header + "original fixture\r\n", seen: uid%5 == 0}
}

func (fixture *linuxMirrorFixture) rawReadCount() int {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return fixture.bodies
}

func (fixture *linuxMirrorFixture) replaceAndFlag() {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	inbox := fixture.boxes["INBOX"]
	inbox.modseq++
	gone := inbox.messages[0]
	gone.modseq = inbox.modseq
	inbox.vanished = append(inbox.vanished, gone)
	inbox.messages = inbox.messages[1:]
	inbox.messages[0].seen, inbox.messages[0].modseq = true, inbox.modseq
	inbox.messages = append(inbox.messages, mirrorFixtureMail("INBOX", inbox.next, inbox.modseq))
	inbox.next++
}

func (fixture *linuxMirrorFixture) rebuildInbox() {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.boxes["INBOX"] = &mirrorFixtureBox{validity: 72, next: 3, modseq: 4,
		messages: []mirrorFixtureMessage{mirrorFixtureMail("rebuilt", 2, 4)}}
}

var errFixtureInterruptedRaw = errors.New("controlled interruption during raw literal")

func (fixture *linuxMirrorFixture) serve(connection net.Conn) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, connection.Close()) }()
	timeout := 2 * time.Minute
	fixture.mu.Lock()
	if fixture.watching != nil && fixture.watching.timeout != 0 {
		timeout = fixture.watching.timeout
	}
	fixture.mu.Unlock()
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	reader, writer := bufio.NewReader(connection), bufio.NewWriter(connection)
	capabilities := "IMAP4rev1"
	if fixture.qresync {
		capabilities += " QRESYNC"
	}
	fixture.mu.Lock()
	if fixture.mutations != nil && fixture.mutations.nativeMove {
		capabilities += " MOVE"
	}
	if fixture.mutations != nil && fixture.mutations.condstore {
		capabilities += " CONDSTORE"
	}
	if fixture.watching != nil && fixture.watching.idleReady != nil {
		capabilities += " IDLE"
	}
	fixture.mu.Unlock()
	if _, err := fmt.Fprintf(writer, "* OK [CAPABILITY %s] fixture\r\n", capabilities); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	selected := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		tag, command, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			return errors.New("fixture received an untagged command")
		}
		verb, args, _ := strings.Cut(command, " ")
		switch verb {
		case "CAPABILITY":
			_, err = fmt.Fprintf(writer, "* CAPABILITY %s\r\n", capabilities)
		case "LOGIN":
			if args != fmt.Sprintf("%q %q", "reader", mirrorFixturePassword) {
				return errors.New("fixture received the wrong credentials")
			}
			fixture.mu.Lock()
			reject, unavailable := false, false
			if fixture.watching != nil {
				fixture.watching.logins++
				reject = fixture.watching.authReject
				if fixture.watching.authUnavailable > 0 {
					fixture.watching.authUnavailable--
					unavailable = true
				}
			}
			fixture.mu.Unlock()
			if unavailable {
				if _, err := fmt.Fprintf(writer, "%s NO [UNAVAILABLE] fixture authentication backend is down\r\n", tag); err != nil {
					return err
				}
				if err := writer.Flush(); err != nil {
					return err
				}
				continue
			}
			if reject {
				if _, err := fmt.Fprintf(writer, "%s NO [AUTHENTICATIONFAILED] fixture revoked the login\r\n", tag); err != nil {
					return err
				}
				if err := writer.Flush(); err != nil {
					return err
				}
				continue
			}
		case "LIST":
			fixture.mu.Lock()
			partial := fixture.partialList
			fixture.partialList = false
			throttled := false
			if watch := fixture.watching; watch != nil {
				watch.lists = append(watch.lists, time.Now())
				if watch.listFails > 0 {
					watch.listFails--
					throttled = true
				}
			}
			trash := fixture.mutations != nil
			duplicateTrash := trash && fixture.mutations.duplicate
			drafts := fixture.boxes["Drafts"] != nil
			alternateDrafts := fixture.boxes["AlternateDrafts"] != nil
			sent := "Sent"
			if trash && fixture.mutations.sentName != "" {
				sent = fixture.mutations.sentName
			}
			fixture.mu.Unlock()
			if throttled {
				if _, err := fmt.Fprintf(writer, "%s NO [UNAVAILABLE] fixture deferred the catalog\r\n", tag); err != nil {
					return err
				}
				if err := writer.Flush(); err != nil {
					return err
				}
				continue
			}
			if partial {
				if _, err := fmt.Fprintf(writer, "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n%s NO partial catalog\r\n", tag); err != nil {
					return err
				}
				if err := writer.Flush(); err != nil {
					return err
				}
				continue
			}
			_, err = fmt.Fprintf(writer, "* LIST (\\HasNoChildren) \"/\" \"INBOX\"\r\n"+
				"* LIST (\\Sent) \"/\" %q\r\n* LIST (\\Noselect) \"/\" \"Parent\"\r\n", sent)
			if err == nil && trash {
				_, err = fmt.Fprint(writer, "* LIST (\\Trash) \"/\" \"Trash\"\r\n")
			}
			if err == nil && duplicateTrash {
				_, err = fmt.Fprint(writer, "* LIST (\\Trash) \"/\" \"DuplicateTrash\"\r\n")
			}
			if err == nil && drafts {
				_, err = fmt.Fprint(writer, "* LIST (\\Drafts) \"/\" \"Drafts\"\r\n")
			}
			if err == nil && alternateDrafts {
				_, err = fmt.Fprint(writer, "* LIST (\\Drafts) \"/\" \"AlternateDrafts\"\r\n")
			}
		case "ENABLE":
			if args != "QRESYNC" || !fixture.qresync {
				return errors.New("unexpected fixture ENABLE")
			}
			_, err = fmt.Fprint(writer, "* ENABLED QRESYNC\r\n")
		case "STATUS":
			name, _, _ := strings.Cut(args, " ")
			box := fixture.snapshot(strings.Trim(name, "\""))
			unseen := 0
			for _, entry := range box.messages {
				if !entry.seen {
					unseen++
				}
			}
			_, err = fmt.Fprintf(writer, "* STATUS %s (MESSAGES %d UNSEEN %d UIDNEXT %d UIDVALIDITY %d)\r\n",
				name, len(box.messages), unseen, box.next, box.validity)
		case "EXAMINE", "SELECT":
			name, modifier, _ := strings.Cut(args, " ")
			if verb == "EXAMINE" {
				fixture.mu.Lock()
				fixture.examines++
				examines, hook := fixture.examines, fixture.examineHook
				fixture.mu.Unlock()
				if hook != nil {
					hook(examines)
				}
			}
			next := strings.Trim(name, "\"")
			if selected != "" && selected != next && (strings.Contains(capabilities, " QRESYNC") || strings.Contains(capabilities, " CONDSTORE")) {
				if _, err := fmt.Fprint(writer, "* OK [CLOSED] previous mailbox closed\r\n"); err != nil {
					return err
				}
			}
			selected = next
			err = fixture.writeSelection(writer, selected, modifier)
		case "FETCH":
			err = fixture.writeInventory(writer, selected, args)
		case "IDLE":
			err = fixture.serveMirrorIdle(reader, writer, selected)
		case "SEARCH":
			err = fixture.writeSentSearch(writer, selected, args, false)
		case "APPEND":
			if err := fixture.acceptSentAppend(reader, writer, tag, args); err != nil {
				return err
			}
			continue
		case "UID":
			if query, found := strings.CutPrefix(args, "SEARCH HEADER "); found {
				err = fixture.writeSentSearch(writer, selected, "HEADER "+query, true)
			} else if !strings.HasPrefix(args, "FETCH ") {
				if err := fixture.writeMutation(writer, tag, selected, args); err != nil {
					return err
				}
				if err := writer.Flush(); err != nil {
					return err
				}
				continue
			} else if strings.Contains(args, "BODY.PEEK[]<") {
				err = fixture.writeSource(writer, selected, args)
			} else {
				err = fixture.writeSingleRead(writer, selected, args)
			}
		case "LOGOUT":
			_, err = fmt.Fprintf(writer, "* BYE closed\r\n%s OK logout\r\n", tag)
			return errors.Join(err, writer.Flush())
		default:
			return fmt.Errorf("Linux synchronization sent unexpected IMAP operation %s", verb)
		}
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(writer, "%s OK done\r\n", tag); err != nil {
			return err
		}
		if err := writer.Flush(); err != nil {
			return err
		}
	}
}

func (fixture *linuxMirrorFixture) serveMirrorIdle(reader *bufio.Reader, writer *bufio.Writer, selected string) error {
	fixture.mu.Lock()
	watch := fixture.watching
	fixture.mu.Unlock()
	if watch == nil || watch.idleReady == nil {
		return errors.New("unexpected fixture IMAP IDLE")
	}
	box := watch.idleBox
	if box == "" {
		box = "INBOX"
	}
	if selected != box {
		return fmt.Errorf("fixture selected %q for IDLE instead of %q", selected, box)
	}
	if watch.earlyIdle == "before continuation" {
		return nil
	}
	if _, err := fmt.Fprint(writer, "+ fixture idle\r\n"); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	if watch.earlyIdle == "after continuation" {
		return nil
	}
	results := make(chan error, 1)
	go func() {
		line, err := reader.ReadString('\n')
		if err == nil && line != "DONE\r\n" {
			err = errors.New("fixture IDLE continuation was not terminated with DONE")
		}
		results <- err
	}()
	select {
	case watch.idleReady <- struct{}{}:
	default:
	}
	select {
	case err := <-results:
		return err
	case <-watch.idleChange:
		count := len(fixture.snapshot(box).messages)
		if _, err := fmt.Fprintf(writer, "* %d EXISTS\r\n", count); err != nil {
			return err
		}
		if err := writer.Flush(); err != nil {
			return err
		}
		err := <-results
		if err == nil && watch.dropDone {
			return io.EOF
		}
		return err
	}
}

func (fixture *linuxMirrorFixture) snapshot(name string) mirrorFixtureBox {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	box := fixture.boxes[name]
	if box == nil {
		return mirrorFixtureBox{}
	}
	return mirrorFixtureBox{validity: box.validity, next: box.next, modseq: box.modseq,
		messages: slices.Clone(box.messages), vanished: slices.Clone(box.vanished)}
}

func (fixture *linuxMirrorFixture) writeSelection(writer *bufio.Writer, name, modifier string) error {
	box := fixture.snapshot(name)
	if box.validity == 0 {
		return fmt.Errorf("fixture does not have a selectable mailbox %q", name)
	}
	if _, err := fmt.Fprintf(writer, "* %d EXISTS\r\n* OK [UIDVALIDITY %d]\r\n* OK [UIDNEXT %d]\r\n", len(box.messages), box.validity, box.next); err != nil {
		return err
	}
	fixture.mu.Lock()
	restrict := fixture.mutations != nil && fixture.mutations.restrict
	condstore := fixture.mutations != nil && fixture.mutations.condstore
	fixture.mu.Unlock()
	if restrict {
		if _, err := fmt.Fprint(writer, "* OK [PERMANENTFLAGS (\\Seen)] fixture restricted flags\r\n"); err != nil {
			return err
		}
	}
	if modifier == "" {
		return nil
	}
	if !fixture.qresync && !condstore {
		return errors.New("client used unavailable extensions")
	}
	if _, err := fmt.Fprintf(writer, "* OK [HIGHESTMODSEQ %d]\r\n", box.modseq); err != nil {
		return err
	}
	if modifier == "(CONDSTORE)" {
		return nil
	}
	var validity, modulus int
	if _, err := fmt.Sscanf(modifier, "(QRESYNC (%d %d))", &validity, &modulus); err != nil {
		return err
	}
	fixture.mu.Lock()
	refuseDelta := false
	if verification := fixture.verification; verification != nil && name == "INBOX" {
		verification.checkpoints = append(verification.checkpoints, modulus)
		refuseDelta, verification.refuseDelta = verification.refuseDelta, false
	}
	fixture.mu.Unlock()
	if refuseDelta {
		_, err := fmt.Fprint(writer, "* 1 FETCH (UID 1 FLAGS (\\Seen))\r\n")
		return err
	}
	if validity == box.validity {
		for _, entry := range box.vanished {
			if entry.modseq > modulus {
				if _, err := fmt.Fprintf(writer, "* VANISHED (EARLIER) %d\r\n", entry.uid); err != nil {
					return err
				}
			}
		}
		for index, entry := range box.messages {
			if entry.modseq > modulus {
				if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s) MODSEQ (%d))\r\n", index+1, entry.uid, fixtureMirrorFlags(entry), entry.modseq); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (fixture *linuxMirrorFixture) writeInventory(writer *bufio.Writer, name, args string) error {
	box := fixture.snapshot(name)
	rangeText, attributes, _ := strings.Cut(args, " ")
	fixture.mu.Lock()
	switch attributes {
	case "(UID)":
		fixture.uidProbes++
		if pause := fixture.uidPause; pause != nil {
			fixture.uidPause = nil
			fixture.mu.Unlock()
			close(pause.ready)
			<-pause.release
			fixture.mu.Lock()
		}
	case "(UID FLAGS)":
		fixture.flagWindows++
	}
	fixture.mu.Unlock()
	if attributes == "(UID FLAGS)" || strings.Contains(attributes, "BODY.PEEK") {
		fixture.mu.Lock()
		pause := fixture.pause
		fixture.pause = nil
		if strings.Contains(attributes, "BODY.PEEK") {
			fixture.headers++
		}
		fixture.mu.Unlock()
		if pause != nil {
			close(pause.ready)
			<-pause.release
		}
	}
	var first, last int
	if _, err := fmt.Sscanf(rangeText, "%d:%d", &first, &last); err != nil || first < 1 || last < first ||
		last > len(box.messages) || last-first+1 > mailstore.LinuxMirrorInventoryBatch {
		return fmt.Errorf("fixture received invalid inventory range %q", rangeText)
	}
	if attributes == "(UID FLAGS)" && name == "INBOX" {
		fixture.mu.Lock()
		var interrupted bool
		if verification := fixture.verification; verification != nil {
			verification.windows = append(verification.windows, last)
			if len(verification.windows) == 1 {
				live := fixture.boxes[name]
				newest := &live.messages[len(live.messages)-1]
				live.modseq++
				newest.seen, newest.modseq = true, live.modseq
			}
			interrupted = len(verification.windows) == 2
		}
		fixture.mu.Unlock()
		if interrupted {
			return io.EOF
		}
	}
	for sequence := first; sequence <= last; sequence++ {
		item := box.messages[sequence-1]
		if attributes == "(UID)" {
			if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d)\r\n", sequence, item.uid); err != nil {
				return err
			}
			continue
		}
		if attributes == "(UID FLAGS)" {
			if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s))\r\n", sequence, item.uid, fixtureMirrorFlags(item)); err != nil {
				return err
			}
			continue
		}
		if attributes != "(UID FLAGS RFC822.SIZE INTERNALDATE BODY.PEEK[HEADER]<0.65536>)" {
			return fmt.Errorf("fixture received an unexpected inventory request %q", attributes)
		}
		if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s) INTERNALDATE \"01-Nov-2026 12:00:00 +0000\" RFC822.SIZE %d BODY[HEADER]<0> {%d}\r\n%s)\r\n",
			sequence, item.uid, fixtureMirrorFlags(item), len(item.source), len(item.header), item.header); err != nil {
			return err
		}
	}
	return nil
}

// writeSource answers a source chunk of one UID or a source batch of a UID
// set; a truncation or pause applies to the next body it writes.
func (fixture *linuxMirrorFixture) writeSource(writer *bufio.Writer, name, args string) error {
	var offset, count int
	uidSet, section, _ := strings.Cut(strings.TrimPrefix(args, "FETCH "), " ")
	if _, err := fmt.Sscanf(section, "(BODY.PEEK[]<%d.%d>)", &offset, &count); err != nil ||
		offset < 0 || count < 1 || count > 8<<20+1 {
		return fmt.Errorf("fixture received an invalid source request %q", args)
	}
	box := fixture.snapshot(name)
	for value := range strings.SplitSeq(uidSet, ",") {
		uid, err := strconv.Atoi(value)
		if err != nil || uid < 1 {
			return fmt.Errorf("fixture received an invalid source UID %q", value)
		}
		if err := fixture.writeSourceBody(writer, name, box, uid, offset, count); err != nil {
			return err
		}
	}
	return nil
}

func (fixture *linuxMirrorFixture) writeSourceBody(writer *bufio.Writer, name string, box mirrorFixtureBox, uid, offset, count int) error {
	for index, item := range box.messages {
		if uid != item.uid {
			continue
		}
		if offset > len(item.source) {
			return errors.New("fixture received a source request beyond its size")
		}
		fixture.mu.Lock()
		fixture.bodies++
		cut := fixture.truncateNext
		fixture.truncateNext = false
		if fixture.growNext > 0 && offset == 0 && name == "INBOX" {
			// The message delivers far more than it advertised, now and on
			// every later fetch, so a batch cuts it at the requested count.
			fixture.growNext--
			fixture.grown = append(fixture.grown, uid)
			item.source += strings.Repeat("x", 8192)
			fixture.boxes[name].messages[index].source = item.source
		}
		empty := fixture.emptied[uid]
		if empty == "" && len(fixture.emptyNext) > 0 && offset == 0 && name == "INBOX" {
			empty, fixture.emptyNext = fixture.emptyNext[0], fixture.emptyNext[1:]
			fixture.emptied[uid] = empty
		}
		var pause *mirrorFixturePause
		if fixture.watching != nil && empty == "" {
			pause, fixture.watching.rawPause = fixture.watching.rawPause, nil
		}
		fixture.mu.Unlock()
		if empty != "" {
			_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d BODY[]<0> %s)\r\n", index+1, uid, empty)
			return err
		}
		literal := item.source[offset : offset+min(count, len(item.source)-offset)]
		if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d BODY[]<%d> {%s}\r\n", index+1, uid, offset, strconv.Itoa(len(literal))); err != nil {
			return err
		}
		if cut || pause != nil {
			_, err := writer.WriteString(literal[:1])
			flushErr := writer.Flush()
			if pause != nil {
				close(pause.ready)
				<-pause.release
			}
			return errors.Join(errFixtureInterruptedRaw, err, flushErr)
		}
		_, err := fmt.Fprintf(writer, "%s)\r\n", literal)
		return err
	}
	return nil
}

func (fixture *linuxMirrorFixture) writeSingleRead(writer *bufio.Writer, name, args string) error {
	command, attributes, _ := strings.Cut(args, " (")
	uidSet, found := strings.CutPrefix(command, "FETCH ")
	if !found {
		return fmt.Errorf("fixture received an invalid read %q", args)
	}
	uids := make([]int, 0, strings.Count(uidSet, ",")+1)
	for value := range strings.SplitSeq(uidSet, ",") {
		uid, err := strconv.Atoi(value)
		if err != nil || uid < 1 {
			return fmt.Errorf("fixture received an invalid UID %q", value)
		}
		uids = append(uids, uid)
	}
	const excerptFields = "HEADER.FIELDS (MESSAGE-ID MIME-VERSION CONTENT-TYPE CONTENT-TRANSFER-ENCODING)"
	var excerptLimit int
	if prefix := "UID BODY.PEEK[" + excerptFields + "] BODY.PEEK[TEXT]<0."; strings.HasPrefix(attributes, prefix) {
		if _, err := fmt.Sscanf(strings.TrimPrefix(attributes, prefix), "%d>)", &excerptLimit); err != nil || excerptLimit < 1 {
			return fmt.Errorf("fixture received an invalid excerpt bound: %s", attributes)
		}
	}
	const messageIDValues = "BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)])"
	if attributes != "UID FLAGS)" && attributes != "UID FLAGS MODSEQ)" && attributes != messageIDValues &&
		attributes != "BODY.PEEK[])" && attributes != "BODY.PEEK[HEADER])" && excerptLimit == 0 {
		return fmt.Errorf("fixture received an unexpected single read %q", args)
	}
	if excerptLimit > 0 {
		fixture.mu.Lock()
		fixture.excerptReads++
		fixture.mu.Unlock()
	} else if len(uids) != 1 {
		return fmt.Errorf("fixture expected one UID for %q", attributes)
	}
	for index, item := range fixture.snapshot(name).messages {
		uid := item.uid
		if !slices.Contains(uids, uid) {
			continue
		}
		if attributes == "UID FLAGS)" {
			_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s))\r\n", index+1, uid, fixtureMirrorFlags(item))
			return err
		}
		if attributes == "UID FLAGS MODSEQ)" {
			_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s) MODSEQ (%d))\r\n", index+1, uid, fixtureMirrorFlags(item), item.modseq)
			return err
		}
		if attributes == messageIDValues {
			headers, _ := mail.ParseHeaderFields(item.header)
			var id string
			for _, value := range headers {
				if strings.EqualFold(value.Name, "Message-ID") {
					id = value.Value
				}
			}
			literal := "Message-ID: " + id + "\r\n\r\n"
			_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d BODY[HEADER.FIELDS (MESSAGE-ID)] {%d}\r\n%s)\r\n", index+1, uid, len(literal), literal)
			return err
		}
		if excerptLimit > 0 {
			fields, _ := mail.ParseHeaderFields(item.header)
			var headers strings.Builder
			for _, field := range fields {
				if slices.Contains([]string{"message-id", "mime-version", "content-type", "content-transfer-encoding"}, strings.ToLower(field.Name)) {
					fmt.Fprintf(&headers, "%s: %s\r\n", field.Name, field.Value)
				}
			}
			headers.WriteString("\r\n")
			_, body, _ := strings.Cut(item.source, "\r\n\r\n")
			body = body[:min(len(body), excerptLimit)]
			_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d BODY[%s] {%d}\r\n%s BODY[TEXT]<0> {%d}\r\n%s)\r\n",
				index+1, uid, excerptFields, headers.Len(), headers.String(), len(body), body)
			if err != nil {
				return err
			}
			continue
		}
		section, literal := "BODY[HEADER]", item.header
		if attributes == "BODY.PEEK[])" {
			section, literal = "BODY[]", item.source
			fixture.mu.Lock()
			fixture.bodies++
			fixture.mu.Unlock()
		}
		_, err := fmt.Fprintf(writer, "* %d FETCH (UID %d %s {%d}\r\n%s)\r\n", index+1, uid, section, len(literal), literal)
		return err
	}
	return nil
}

func fixtureMirrorFlags(item mirrorFixtureMessage) string {
	flags := slices.Clone(item.flags)
	if item.seen {
		flags = append(flags, "\\Seen")
	}
	return strings.Join(flags, " ")
}

func (fixture *linuxMirrorFixture) writeSentSearch(writer *bufio.Writer, mailbox, query string, uidMode bool) error {
	fixture.mu.Lock()
	supportsSending := fixture.sending != nil
	if supportsSending {
		fixture.sending.searches++
	}
	fixture.mu.Unlock()
	argument, ok := strings.CutPrefix(query, "HEADER Message-ID ")
	id, err := strconv.Unquote(argument)
	if !supportsSending || !ok || err != nil {
		return errors.New("unexpected Sent Message-ID search")
	}
	results := make([]string, 0)
	for index, message := range fixture.snapshot(mailbox).messages {
		headers, complete := mail.ParseHeaderFields(message.header)
		if !complete {
			return errors.New("Sent search fixture encountered malformed headers")
		}
		for _, field := range headers {
			if strings.EqualFold(field.Name, "Message-ID") && strings.Trim(field.Value, "<>") == strings.Trim(id, "<>") {
				number := index + 1
				if uidMode {
					number = message.uid
				}
				results = append(results, strconv.Itoa(number))
				break
			}
		}
	}
	_, err = fmt.Fprintf(writer, "* SEARCH %s\r\n", strings.Join(results, " "))
	return err
}

func (fixture *linuxMirrorFixture) acceptSentAppend(reader *bufio.Reader, writer *bufio.Writer, tag, args string) error {
	fixture.mu.Lock()
	sending := fixture.sending
	var refuse, lose bool
	var appendUID string
	var afterAppend func() error
	if sending != nil {
		refuse, lose = sending.failAppend, sending.loseAppend
		appendUID = sending.appendUID
		sending.failAppend, sending.loseAppend = false, false
		afterAppend, sending.beforeAppendAck = sending.beforeAppendAck, nil
	}
	fixture.mu.Unlock()
	name, literal, found := strings.Cut(args, " (\\Seen) {")
	mailbox, nameErr := strconv.Unquote(name)
	size, sizeErr := strconv.Atoi(strings.TrimSuffix(literal, "}"))
	if sending == nil || !found || mailbox != "Sent" || nameErr != nil || sizeErr != nil || size < 1 || size > 4<<20 {
		return errors.New("unexpected Sent APPEND arguments")
	}
	if refuse {
		if _, err := fmt.Fprintf(writer, "%s NO [TRYCREATE] fixture refused before the literal\r\n", tag); err != nil {
			return err
		}
		return writer.Flush()
	}
	if _, err := fmt.Fprint(writer, "+ send literal\r\n"); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	raw := make([]byte, size+2)
	if _, err := io.ReadFull(reader, raw); err != nil {
		return err
	}
	if string(raw[size:]) != "\r\n" {
		return errors.New("APPEND omitted its terminating CRLF")
	}
	if err := fixture.fileSentMessage(string(raw[:size]), true); err != nil {
		return err
	}
	if afterAppend != nil {
		if err := afterAppend(); err != nil {
			return err
		}
	}
	if lose {
		return io.EOF
	}
	code := ""
	if appendUID != "" {
		code = "[APPENDUID " + appendUID + "] "
	}
	if _, err := fmt.Fprintf(writer, "%s OK %sdone\r\n", tag, code); err != nil {
		return err
	}
	return writer.Flush()
}

func (fixture *linuxMirrorFixture) fileSentMessage(raw string, appended bool) error {
	header, _, found := strings.Cut(raw, "\r\n\r\n")
	if !found {
		return errors.New("sent fixture MIME lacks a complete header block")
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	box := fixture.boxes["Sent"]
	box.messages = append(box.messages, mirrorFixtureMessage{uid: box.next, modseq: box.modseq + 1, seen: true,
		header: header + "\r\n\r\n", source: raw})
	box.modseq++
	box.next++
	if appended {
		fixture.sending.appends++
	}
	return nil
}

func (fixture *linuxMirrorFixture) writeMutation(writer *bufio.Writer, tag, source, args string) error {
	operation, rest, _ := strings.Cut(args, " ")
	first, tail, _ := strings.Cut(rest, " ")
	fixture.mu.Lock()
	mutation := fixture.mutations
	var pause *mirrorFixturePause
	if mutation != nil && (operation == "COPY" || operation == "MOVE" || operation == "STORE") {
		pause, mutation.pause = mutation.pause, nil
	}
	fixture.mu.Unlock()
	if pause != nil {
		close(pause.ready)
		select {
		case <-pause.release:
		case <-time.After(12 * time.Second):
			return errors.New("mailbox mutation fixture barrier timed out")
		}
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	box := fixture.boxes[source]
	if mutation == nil || box == nil {
		return fmt.Errorf("unexpected UID operation %q with no mutation fixture", operation)
	}
	uid, _ := strconv.Atoi(first)
	index := slices.IndexFunc(box.messages, func(message mirrorFixtureMessage) bool { return message.uid == uid })
	var response string
	switch operation {
	case "COPY", "MOVE":
		mutation.copyCount++
		destination := fixture.boxes[strings.Trim(tail, "\"")]
		if index < 0 || destination == nil || destination == box {
			_, err := fmt.Fprintf(writer, "%s NO transfer refused\r\n", tag)
			return err
		}
		item := box.messages[index]
		item.uid = destination.next
		destination.messages = append(destination.messages, item)
		destination.next++
		if operation == "MOVE" {
			box.messages = slices.Delete(box.messages, index, index+1)
		}
		if mutation.discardReply {
			mutation.discardReply = false
			return io.EOF
		}
		if !mutation.noCopyUID {
			response = fmt.Sprintf("[COPYUID %d %d %d] ", destination.validity, uid, item.uid)
		}
	case "STORE":
		mutation.storeCount++
		var conditional int
		if modifier, remaining, found := strings.Cut(tail, ") "); found && strings.HasPrefix(modifier, "(UNCHANGEDSINCE ") {
			var err error
			conditional, err = strconv.Atoi(strings.TrimPrefix(modifier, "(UNCHANGEDSINCE "))
			if err != nil || conditional < 1 || !mutation.condstore {
				return errors.New("unexpected or malformed UNCHANGEDSINCE modifier")
			}
			tail = remaining
		}
		if mutation.condstore && conditional == 0 {
			return errors.New("the mutation omitted the negotiated conditional modifier")
		}
		change, flagList, _ := strings.Cut(tail, " (")
		if index >= 0 {
			item := &box.messages[index]
			if mutation.conflict {
				box.modseq++
				item.modseq = box.modseq
				item.flags = append(slices.Clone(item.flags), "$External")
				mutation.conflict = false
			}
			if conditional != 0 && conditional < item.modseq {
				_, err := fmt.Fprintf(writer, "%s OK [MODIFIED %d] concurrent flag change\r\n", tag, uid)
				return err
			}
			for flag := range strings.FieldsSeq(strings.TrimSuffix(flagList, ")")) {
				if flag == "\\Seen" {
					item.seen = strings.HasPrefix(change, "+")
				} else if strings.HasPrefix(change, "+") && !slices.Contains(item.flags, flag) {
					item.flags = append(slices.Clone(item.flags), flag)
				} else if strings.HasPrefix(change, "-") {
					item.flags = slices.DeleteFunc(slices.Clone(item.flags), func(current string) bool { return flag == current })
				}
			}
			box.modseq++
			item.modseq = box.modseq
			modSeq := ""
			if conditional != 0 {
				modSeq = fmt.Sprintf(" MODSEQ (%d)", item.modseq)
			}
			if _, err := fmt.Fprintf(writer, "* %d FETCH (UID %d FLAGS (%s)%s)\r\n", index+1, uid, fixtureMirrorFlags(*item), modSeq); err != nil {
				return err
			}
		}
	case "EXPUNGE":
		mutation.expungeCount++
		if !mutation.uidExpunge {
			_, err := fmt.Fprintf(writer, "%s BAD UID EXPUNGE unsupported\r\n", tag)
			return err
		}
		if index >= 0 && slices.Contains(box.messages[index].flags, "\\Deleted") {
			box.messages = slices.Delete(box.messages, index, index+1)
		}
	case "SEARCH":
		if first != "DELETED" {
			return errors.New("a bound transfer attempted Message-ID-based proof")
		}
		var deleted []string
		for _, message := range box.messages {
			if slices.Contains(message.flags, "\\Deleted") {
				deleted = append(deleted, strconv.Itoa(message.uid))
			}
		}
		if _, err := fmt.Fprintf(writer, "* SEARCH %s\r\n", strings.Join(deleted, " ")); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unexpected UID mutation fixture operation %q", operation)
	}
	_, err := fmt.Fprintf(writer, "%s OK %sdone\r\n", tag, response)
	return err
}

// A mailbox deeper than one invocation's UID comparison bound is compared
// completely by cursor continuations; every continuation is bound to the
// account, mailbox, UIDVALIDITY and check revision of the first call.
func TestLinuxMirrorCheckResumesDeepHistory(t *testing.T) {
	root := t.TempDir()
	fixture, port, ca := newLinuxMirrorFixture(t, root, false)
	const deepest = 17000
	inbox := &mirrorFixtureBox{validity: 71, next: deepest + 1, modseq: 50}
	for uid := 1; uid <= deepest; uid++ {
		if uid != 3 {
			inbox.messages = append(inbox.messages, mirrorFixtureMail("INBOX", uid, 50))
		}
	}
	fixture.mu.Lock()
	fixture.boxes["INBOX"] = inbox
	fixture.mu.Unlock()
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(linuxSetupDocument{
		SchemaVersion: 1, PrimarySender: "reader@example.invalid",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit},
	})
	if err != nil {
		t.Fatal(err)
	}
	setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, input, []string{mirrorFixturePassword, private}, 0, 60*time.Second, nil,
		"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", public,
		"--credential-fd", "3", "--unlock-fd", "4", "--json")
	if !setup.OK || setup.Data.AccountChange == nil {
		t.Fatalf("setup failed: %+v", setup.Error)
	}
	account, err := mailref.DecodeAccount(setup.Data.AccountChange.Ref)
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{
		Data: filepath.Join(root, "data", "mailcli"), Config: filepath.Join(root, "config", "mailcli"),
		State: filepath.Join(root, "state", "mailcli"), Cache: filepath.Join(root, "cache", "mailcli"),
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(account.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	config := transport.ImapConfig{
		Host: profile.IMAP.Host, Port: profile.IMAP.Port, Username: profile.IMAP.Username, Password: mirrorFixturePassword,
		ProfileID: profile.ID, ProfileRevision: profile.Revision,
	}
	pemBytes, err := os.ReadFile(ca)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemBytes) {
		t.Fatal("fixture CA is unreadable")
	}
	client, err := newLinuxMirrorClient(paths)
	if err != nil {
		t.Fatal(err)
	}
	client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	store, err := mailstore.OpenLinuxMirror(ctx, paths, mailstore.LinuxMirrorOpenExisting)
	if err != nil {
		t.Fatal(errors.Join(err, client.Close()))
	}
	defer func() {
		if err := errors.Join(store.Close(), client.Close()); err != nil {
			t.Error(err)
		}
	}()
	for start := 0; start < len(inbox.messages); start += mailstore.LinuxMirrorInventoryBatch {
		mailbox, err := store.Mailbox(ctx, profile.ID, "INBOX")
		if err != nil {
			t.Fatal(err)
		}
		headers := make([]mailstore.LinuxMirrorHeader, 0, mailstore.LinuxMirrorInventoryBatch)
		for _, item := range inbox.messages[start:min(start+mailstore.LinuxMirrorInventoryBatch, len(inbox.messages))] {
			size, date := int64(len(item.source)), int64(1793534400)
			headers = append(headers, mailstore.LinuxMirrorHeader{UID: uint32(item.uid), Headers: []byte(item.header),
				DeclaredOctets: &size, InternalDate: &date, MessageID: mail.NewMessageFromHeader("", []byte(item.header), false).MessageID})
		}
		if err := store.CommitInventory(ctx, mailbox, headers, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(selected accounts.Account, request mail.SyncCheckRequest) (mail.SyncCheckResult, error) {
		t.Helper()
		return store.CheckAccount(ctx, client, selected, config, request)
	}
	inboxRow := func(result mail.SyncCheckResult) mail.MailboxDelta {
		t.Helper()
		for _, row := range result.Mailboxes {
			if row.ServerName == "INBOX" && row.Linux != nil && row.Linux.ComparedThroughUID != nil && row.Linux.ComparedUpperUID != nil {
				return row
			}
		}
		t.Fatalf("no INBOX row with comparison bounds: %+v", result.Mailboxes)
		return mail.MailboxDelta{}
	}
	bounded := func() mail.MailboxDelta {
		t.Helper()
		result, err := check(profile, mail.SyncCheckRequest{MailboxRef: "inbox"})
		if err != nil || result.Complete || len(result.Failures) != 1 || result.Failures[0].Code != "uid_comparison_incomplete" {
			t.Fatalf("bounded first check = %+v, %v", result, err)
		}
		row := inboxRow(result)
		if *row.Linux.ComparedUpperUID != deepest || *row.Linux.ComparedThroughUID != deepest+1-64*mailstore.LinuxMirrorInventoryBatch ||
			row.Linux.ResumeCursor == "" || row.IdentityMatches != nil {
			t.Fatalf("bounded row = %+v identity %v", *row.Linux, row.IdentityMatches)
		}
		return row
	}
	rejected := func(name string, selected accounts.Account, request mail.SyncCheckRequest) {
		t.Helper()
		_, err := check(selected, request)
		var operation *mail.OperationError
		if !errors.As(err, &operation) || operation.Code != "invalid_argument" {
			t.Fatalf("%s cursor = %v; want invalid_argument", name, err)
		}
	}

	first := bounded()
	all, err := check(profile, mail.SyncCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if row := inboxRow(all); row.Linux.ResumeCursor == "" {
		t.Fatalf("the multi-mailbox check did not offer a resume cursor: %+v", *row.Linux)
	}
	for _, row := range all.Mailboxes {
		if row.ServerName == "Sent" && (row.Linux == nil || row.Linux.ComparedThroughUID == nil || row.Linux.ComparedUpperUID == nil || row.Linux.ResumeCursor != "") {
			t.Fatalf("Sent row must carry bounds and no cursor: %+v", row.Linux)
		}
	}
	cursor := first.Linux.ResumeCursor
	rejected("other mailbox", profile, mail.SyncCheckRequest{MailboxRef: "sent", Cursor: cursor})
	other := profile
	other.ID = "99999999-9999-4999-8999-999999999999"
	rejected("other account", other, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})
	rejected("foreign version", profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: "B" + cursor[1:]})

	resumed, err := check(profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})
	row := inboxRow(resumed)
	if err != nil || !resumed.Complete || len(resumed.Failures) != 0 || row.IdentityMatches == nil || !*row.IdentityMatches ||
		*row.Linux.ComparedThroughUID != 1 || *row.Linux.ComparedUpperUID != deepest || row.Linux.ResumeCursor != "" {
		t.Fatalf("continuation did not complete the comparison: %+v %+v, %v", resumed, *row.Linux, err)
	}

	// A mailbox that changes before the base comparison is confirmed claims
	// no compared range.
	cursor = bounded().Linux.ResumeCursor
	fixture.mu.Lock()
	verifying := fixture.examines + 2
	fixture.examineHook = func(examines int) {
		if examines == verifying {
			fixture.mu.Lock()
			inbox.next++
			fixture.mu.Unlock()
		}
	}
	fixture.mu.Unlock()
	unconfirmed, err := check(profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})
	fixture.mu.Lock()
	fixture.examineHook = nil
	inbox.next--
	fixture.mu.Unlock()
	row = inboxRow(unconfirmed)
	if err != nil || unconfirmed.Complete || row.IdentityMatches != nil || *row.Linux.ComparedThroughUID != 0 {
		t.Fatalf("an unconfirmed base comparison claimed a range: %+v %+v, %v", unconfirmed, *row.Linux, err)
	}

	// A partial IMAP catalog offers no continuation in either check form.
	for _, request := range []mail.SyncCheckRequest{{MailboxRef: "inbox"}, {}} {
		fixture.mu.Lock()
		fixture.partialList = true
		fixture.mu.Unlock()
		partial, err := check(profile, request)
		incomplete := slices.ContainsFunc(partial.Failures, func(failure mail.SyncCheckFailure) bool { return failure.Code == "mailbox_catalog_incomplete" })
		if row := inboxRow(partial); err != nil || !incomplete || row.Linux.ResumeCursor != "" {
			t.Fatalf("partial catalog check %+v offered a continuation: %+v, %v", request, *row.Linux, err)
		}
	}

	// An unusable cursor is a plain invalid_argument before any IMAP command.
	fixture.mu.Lock()
	connections := fixture.connections
	fixture.mu.Unlock()
	invalid := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, []string{private}, 2, 60*time.Second, nil,
		"sync", "--check", "--account", setup.Data.AccountChange.Ref, "--mailbox", "inbox", "--cursor", "AAAA", "--unlock-fd", "3", "--json")
	fixture.mu.Lock()
	opened := fixture.connections - connections
	fixture.mu.Unlock()
	if invalid.Error == nil || invalid.Error.Code != "invalid_argument" || invalid.Data.SyncCheck != nil || opened != 0 {
		t.Fatalf("invalid cursor: error %+v, sync_check %+v, %d IMAP connections", invalid.Error, invalid.Data.SyncCheck, opened)
	}

	// A difference below the first call's window is found by the continuation.
	cursor = bounded().Linux.ResumeCursor
	fixture.mu.Lock()
	for index := range inbox.messages {
		if inbox.messages[index].uid == 5 {
			inbox.messages[index].uid = 3
		}
	}
	slices.SortFunc(inbox.messages, func(left, right mirrorFixtureMessage) int { return left.uid - right.uid })
	fixture.mu.Unlock()
	differing, err := check(profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})
	row = inboxRow(differing)
	if err != nil || row.IdentityMatches == nil || *row.IdentityMatches || row.Linux.ResumeCursor != "" {
		t.Fatalf("continuation missed an old-range difference: %+v, %v", row, err)
	}

	cursor = bounded().Linux.ResumeCursor
	mailbox, err := store.Mailbox(ctx, profile.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ObserveMailbox(ctx, mailbox); err != nil {
		t.Fatal(err)
	}
	rejected("changed revision", profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})

	cursor = bounded().Linux.ResumeCursor
	fixture.mu.Lock()
	inbox.validity = 72
	fixture.mu.Unlock()
	rejected("changed UIDVALIDITY", profile, mail.SyncCheckRequest{MailboxRef: "inbox", Cursor: cursor})
}
