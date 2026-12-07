//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func TestLinuxMirrorWatchOwnsAccountAndRecoversIdleHints(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1)}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	first := startLinuxFixtureWatch(t, root, account)
	awaitLinuxWatchFixture(t, first, first.stderr.live)
	awaitLinuxWatchFixture(t, first, idle.idleReady)
	second := startLinuxFixtureWatch(t, root, account)
	timer := time.NewTimer(2200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case err := <-second.done:
		t.Fatalf("waiting watcher exited before cancellation: %v", err)
	}
	refused := stopLinuxFixtureWatch(t, second)
	if refused.Data.SyncResult == nil || len(refused.Data.SyncResult.Watch) != 1 ||
		refused.Data.SyncResult.Watch[0].Code != "imap_account_busy" || refused.Data.SyncResult.Triggered {
		t.Fatalf("competing watcher acquired the held account: %+v", refused.Data.SyncResult)
	}
	fixture.mu.Lock()
	inbox := fixture.boxes["INBOX"]
	inbox.messages = append(inbox.messages, mirrorFixtureMail("INBOX", inbox.next, inbox.modseq+1))
	inbox.next++
	inbox.modseq++
	fixture.mu.Unlock()
	idle.idleChange <- struct{}{}
	awaitLinuxWatchFixture(t, first, idle.idleReady)
	pageData := run(0, nil, "messages", "list", "--offline", "--mailbox", "inbox").Data.Page
	var page mail.MessagePage
	if pageData == nil || json.Unmarshal(encodedPage(t, pageData), &page) != nil || len(page.Messages) != 9 {
		t.Fatal("IDLE hint did not cause the normal inventory to publish the new UID")
	}
	completed := stopLinuxFixtureWatch(t, first)
	if completed.Data.SyncResult == nil || len(completed.Data.SyncResult.Watch) != 1 ||
		completed.Data.SyncResult.Watch[0].WaitMode != "idle" || completed.Data.SyncResult.Watch[0].FallbackSeconds != 300 || completed.Data.SyncResult.Watch[0].CompletedPasses < 2 || completed.Data.SyncResult.Watch[0].State != "stopped" {
		t.Fatalf("foreground watch did not retain both observations after SIGTERM: %+v", completed.Data.SyncResult)
	}
	run(0, nil, "sync", "--account", account)
}

func TestLinuxMirrorWatchEarlyIdleCompletionAndFailedTeardown(t *testing.T) {
	for _, mode := range []string{"before continuation", "after continuation", "dropped DONE"} {
		t.Run(mode, func(t *testing.T) {
			root, fixture, run, refs, _ := linuxMutationFixture(t)
			idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1), earlyIdle: mode, dropDone: mode == "dropped DONE"}
			fixture.mu.Lock()
			fixture.watching = idle
			fixture.mu.Unlock()
			watch := startLinuxFixtureWatch(t, root, linuxFixtureAccountRef(t, refs[1]))
			if !idle.dropDone {
				awaitLinuxWatchFixture(t, watch, watch.stderr.poll)
				got := stopLinuxFixtureWatch(t, watch).Data.SyncResult
				if got == nil || len(got.Watch) != 1 || got.Watch[0].WaitMode != "poll" || got.Watch[0].WaitReason != "idle_ended" {
					t.Fatalf("early completion: %+v", got)
				}
				return
			}
			awaitLinuxWatchFixture(t, watch, idle.idleReady)
			fixture.mu.Lock()
			box := fixture.boxes["INBOX"]
			box.messages = append(box.messages, mirrorFixtureMail("INBOX", box.next, box.modseq+1))
			box.next++
			box.modseq++
			fixture.mu.Unlock()
			idle.idleChange <- struct{}{}
			awaitLinuxWatchFixture(t, watch, idle.idleReady)
			raw := run(0, nil, "messages", "list", "--offline", "--mailbox", "inbox").Data.Page
			var page mail.MessagePage
			if raw == nil || json.Unmarshal(encodedPage(t, raw), &page) != nil || len(page.Messages) != 9 {
				t.Fatal("teardown failure lost inventory hint")
			}
			got := stopLinuxFixtureWatch(t, watch).Data.SyncResult
			if got == nil || len(got.Watch) != 1 || got.Watch[0].CompletedPasses < 2 {
				t.Fatalf("missing second inventory: %+v", got)
			}
		})
	}
}

func TestLinuxMirrorWatchDrainsIndexAndRespectsIdleSelection(t *testing.T) {
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")}
	profiles := accounts.NewStore(paths)
	catalog, err := profiles.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	identity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(identity.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	profile.MailboxPolicy.Exclude = []string{"INBOX"}
	if _, err := profiles.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1), idleBox: "Sent"}
	fixture.mu.Lock()
	fixture.watching = idle
	box := fixture.boxes["Sent"]
	for range 70 {
		box.modseq++
		box.messages = append(box.messages, mirrorFixtureMail("Sent", box.next, box.modseq))
		box.next++
	}
	fixture.mu.Unlock()
	watch := startLinuxFixtureWatch(t, root, account)
	awaitLinuxWatchFixture(t, watch, watch.stderr.live)
	awaitLinuxWatchFixture(t, watch, idle.idleReady)
	result := stopLinuxFixtureWatch(t, watch)
	if report := result.Data.SyncResult; report == nil || len(report.Watch) != 1 || report.Watch[0].CompletedPasses < 2 {
		t.Fatalf("watch went idle before completing the bounded index backlog: %+v", report)
	}
}

func TestLinuxMirrorWatchFallbackIntervalDefault(t *testing.T) {
	if linuxWatchInterval != 5*time.Minute {
		t.Fatalf("watch fallback interval = %v, want the documented five minutes", linuxWatchInterval)
	}
}

// The no-hint case runs the test-binary child with a shortened fallback
// interval; TestLinuxMirrorWatchFallbackIntervalDefault pins production.
func TestLinuxMirrorWatchReconcilesWithoutAnIdleHint(t *testing.T) {
	const interval = 3 * time.Second
	t.Setenv("MAILCLI_TEST_MIRROR_BINARY", "")
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1), timeout: time.Minute}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	binary, args, environment := linuxFixtureWatchInvocation(t, root, account)
	process := exec.CommandContext(ctx, binary, args...)
	process.Env = append(slices.DeleteFunc(os.Environ(), func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return key == "DISPLAY" || key == "WAYLAND_DISPLAY" || key == "DBUS_SESSION_BUS_ADDRESS"
	}), append(environment, "MAILCLI_TEST_WATCH_INTERVAL="+interval.String())...)
	watch := startLinuxFixtureWatchProcess(t, process, cancel, func() error { return process.Process.Signal(syscall.SIGTERM) })
	awaitLinuxWatchFixture(t, watch, idle.idleReady)
	started := time.Now()
	fixture.mu.Lock()
	box := fixture.boxes["INBOX"]
	box.modseq++
	box.messages = append(box.messages, mirrorFixtureMail("INBOX", box.next, box.modseq))
	box.next++
	fixture.mu.Unlock()
	deadline := time.NewTimer(interval + 20*time.Second)
	defer deadline.Stop()
	select {
	case <-idle.idleReady:
	case err := <-watch.done:
		t.Fatalf("watch exited before the fallback inventory: %v", err)
	case <-deadline.C:
		t.Fatal("watch omitted its normal no-hint inventory")
	}
	if elapsed := time.Since(started); elapsed < interval-time.Second {
		t.Fatalf("watch performed a retry before its fallback timer: %v", elapsed)
	}
	pageData := run(0, nil, "messages", "list", "--offline", "--mailbox", "inbox").Data.Page
	var page mail.MessagePage
	if pageData == nil || json.Unmarshal(encodedPage(t, pageData), &page) != nil || len(page.Messages) != 9 {
		t.Fatal("the fallback inventory did not publish new mail")
	}
	result := stopLinuxFixtureWatch(t, watch)
	if report := result.Data.SyncResult; report == nil || len(report.Watch) != 1 ||
		report.Watch[0].FallbackSeconds != int(interval/time.Second) {
		t.Fatalf("watch report does not carry the configured fallback interval: %+v", report)
	}
}

func TestLinuxMirrorWatchStopsAuthenticationAfterRejection(t *testing.T) {
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	fixture.mu.Lock()
	fixture.watching = &mirrorFixtureWatch{authReject: true}
	fixture.mu.Unlock()
	watch := startLinuxFixtureWatch(t, root, account)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		fixture.mu.Lock()
		logins := fixture.watching.logins
		fixture.mu.Unlock()
		if logins != 0 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("watch never reached authentication")
		case <-time.After(10 * time.Millisecond):
		}
	}
	// A temporary outage would already have retried under the one-second
	// backoff. A definitively rejected credential stays blocked.
	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
	case err := <-watch.done:
		t.Fatalf("blocked watch did not remain controllable: %v", err)
	}
	result := stopLinuxFixtureWatch(t, watch)
	fixture.mu.Lock()
	logins := fixture.watching.logins
	fixture.mu.Unlock()
	if logins != 1 || result.Data.SyncResult == nil || len(result.Data.SyncResult.Watch) != 1 ||
		result.Data.SyncResult.Watch[0].Code != "imap_auth_failed" || result.Data.SyncResult.Watch[0].State != "blocked" {
		t.Fatalf("revoked credential was replayed or misclassified: %d, %+v", logins, result.Data.SyncResult)
	}
}

func TestLinuxMirrorWatchBacksOffAfterTemporaryAuthenticationUnavailability(t *testing.T) {
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	fixture.mu.Lock()
	fixture.watching = &mirrorFixtureWatch{authUnavailable: 1}
	fixture.mu.Unlock()
	watch := startLinuxFixtureWatch(t, root, account)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		fixture.mu.Lock()
		logins := fixture.watching.logins
		fixture.mu.Unlock()
		if logins >= 2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("watch blocked after a temporary authentication failure (%d logins)", logins)
		case err := <-watch.done:
			t.Fatalf("watch exited after a temporary authentication failure: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	result := stopLinuxFixtureWatch(t, watch)
	if result.Data.SyncResult == nil || len(result.Data.SyncResult.Watch) != 1 || result.Data.SyncResult.Watch[0].State == "blocked" {
		t.Fatalf("temporary authentication failure was reported as blocking: %+v", result.Data.SyncResult)
	}
}

func TestLinuxMirrorWatchRetiresRotatedProfiles(t *testing.T) {
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	identity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	profiles := accounts.NewStore(statepaths.Paths{
		Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"),
	})
	catalog, err := profiles.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(identity.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1)}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	watch := startLinuxFixtureWatch(t, root, account)
	awaitLinuxWatchFixture(t, watch, idle.idleReady)
	for revision := range 3 {
		profile.DisplayName = fmt.Sprintf("live profile %d", revision)
		profile, err = profiles.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
		if err != nil {
			t.Fatal(err)
		}
		idle.idleChange <- struct{}{}
		awaitLinuxWatchFixture(t, watch, idle.idleReady)
		deadline := time.Now().Add(time.Second)
		for {
			fixture.mu.Lock()
			logins, active := idle.logins, fixture.active
			fixture.mu.Unlock()
			if logins == revision+2 && active == 1 {
				break
			}
			if logins > revision+2 || time.Now().After(deadline) {
				t.Fatalf("rotation %d retained obsolete sessions: %d authentications, %d active sockets", revision, logins, active)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	stopLinuxFixtureWatch(t, watch)
}

func TestLinuxMirrorWatchReportsUnusableStoreOnStartup(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	database := filepath.Join(root, "data", "mailcli", "mirror", "mail.sqlite3")
	if err := os.Chmod(database, 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.mu.Lock()
	before := fixture.connections
	fixture.mu.Unlock()
	value := run(1, nil, "sync", "--watch", "--account", account)
	fixture.mu.Lock()
	after := fixture.connections
	fixture.mu.Unlock()
	if value.Error == nil || value.Error.Code != "linux_mail_store_unavailable" || before != after {
		t.Fatalf("fatal startup did not report the store before authentication: %+v, connections %d -> %d", value.Error, before, after)
	}
}

func TestLinuxAccountFailuresRetainPublicReferences(t *testing.T) {
	root, first, run, refs, _ := linuxMutationFixture(t)
	firstRef := linuxFixtureAccountRef(t, refs[1])
	second, secondRef := addLinuxFixtureWatchAccount(t, root, "second")
	for _, test := range []struct {
		name   string
		failed int
		scoped bool
	}{{"all healthy", 0, false}, {"mixed", 1, false}, {"both failed", 2, false}, {"selected failure", 2, true}} {
		t.Run(test.name, func(t *testing.T) {
			for i, fixture := range []*linuxMirrorFixture{second, first} {
				fixture.mu.Lock()
				fixture.watching = &mirrorFixtureWatch{authReject: i < test.failed}
				fixture.mu.Unlock()
			}
			for _, args := range [][]string{{"sync"}, {"sync", "--check"}, {"messages", "new"}} {
				refresh := len(args) == 1
				exit := 0
				if test.failed == 2 || refresh && test.failed == 1 {
					exit = 1
				}
				if test.scoped {
					args = append(args, "--account", secondRef)
				}
				out := run(exit, nil, args...)
				seen := map[string]bool{}
				failed := map[string]int{}
				switch {
				case out.Data.SyncResult != nil:
					for _, a := range out.Data.SyncResult.Linux {
						seen[a.AccountRef] = true
						if a.FailureCode != "" {
							if a.FailureCode != "imap_auth_failed" {
								t.Fatal(a.FailureCode)
							}
							failed[a.AccountRef]++
						}
					}
				case out.Data.SyncCheck != nil:
					for _, a := range out.Data.SyncCheck.Mailboxes {
						seen[a.AccountRef] = true
					}
					for _, a := range out.Data.SyncCheck.Failures {
						seen[a.Account] = true
						if a.Code == "imap_auth_failed" {
							failed[a.Account]++
						}
					}
				case out.Data.NewMessages != nil:
					for _, a := range out.Data.NewMessages.Mailboxes {
						seen[a.AccountRef] = true
					}
					for _, a := range out.Data.NewMessages.Failures {
						seen[a.Account] = true
						if a.Code == "imap_auth_failed" {
							failed[a.Account]++
						}
					}
				default:
					t.Fatalf("%v omitted account evidence: %+v", args, out.Error)
				}
				if seen[firstRef] == test.scoped || !seen[secondRef] || failed[secondRef] > 1 || failed[firstRef] > 1 || (failed[secondRef] == 1) != (test.failed > 0) || (failed[firstRef] == 1) != (test.failed == 2 && !test.scoped) {
					t.Fatalf("%v refs=%v failures=%v", args, seen, failed)
				}
			}
		})
	}
}

func TestLinuxMirrorWatchKeepsHealthyAccountsMovingThroughFailures(t *testing.T) {
	root, healthy, _, refs, _ := linuxMutationFixture(t)
	primary := linuxFixtureAccountRef(t, refs[1])
	limited, limitedAccount := addLinuxFixtureWatchAccount(t, root, "limited")
	revoked, revokedAccount := addLinuxFixtureWatchAccount(t, root, "revoked")
	healthy.mu.Lock()
	healthy.watching = &mirrorFixtureWatch{}
	healthy.mu.Unlock()
	limited.mu.Lock()
	limited.watching = &mirrorFixtureWatch{listFails: 1}
	limited.mu.Unlock()
	revoked.mu.Lock()
	revoked.watching = &mirrorFixtureWatch{authReject: true}
	revoked.mu.Unlock()
	watch := startLinuxFixtureWatch(t, root, "")
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var intervals []time.Time
	for len(intervals) < 2 {
		limited.mu.Lock()
		intervals = slices.Clone(limited.watching.lists)
		limited.mu.Unlock()
		if len(intervals) < 2 {
			select {
			case <-ctx.Done():
				t.Fatal("transiently limited account never retried")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if intervals[1].Sub(intervals[0]) < time.Second {
		t.Fatal("the worker retried before the minimum backoff")
	}
	healthy.mu.Lock()
	healthyObserved := len(healthy.watching.lists) != 0 && healthy.watching.lists[0].Before(intervals[1])
	healthy.mu.Unlock()
	revoked.mu.Lock()
	rejectedLogins := revoked.watching.logins
	revoked.mu.Unlock()
	result := stopLinuxFixtureWatch(t, watch)
	if !healthyObserved || rejectedLogins != 1 || result.Data.SyncResult == nil || len(result.Data.SyncResult.Watch) != 3 {
		t.Fatalf("failed accounts interfered with healthy progress: healthy=%t, rejected logins=%d, report=%+v", healthyObserved, rejectedLogins, result.Data.SyncResult)
	}
	want := map[string]string{primary: "stopped", limitedAccount: "stopped", revokedAccount: "blocked"}
	for _, entry := range result.Data.SyncResult.Watch {
		ref, err := mailref.EncodeAccount(entry.AccountID)
		if err != nil || want[ref] == "" ||
			(ref == primary && (entry.State != "stopped" || entry.CompletedPasses == 0 || entry.WaitMode != "poll" || entry.WaitReason != "idle_account_limit")) ||
			(ref == revokedAccount && (entry.State != "blocked" || entry.Code != "imap_auth_failed")) {
			t.Fatalf("unexpected state for independent watch account: %+v (%v)", entry, err)
		}
		delete(want, ref)
	}
}

func addLinuxFixtureWatchAccount(t *testing.T, root, name string) (*linuxMirrorFixture, string) {
	t.Helper()
	fixture, port, ca := newLinuxMirrorFixture(t, t.TempDir(), false)
	fixture.mu.Lock()
	inbox := fixture.boxes["INBOX"]
	inbox.messages, inbox.next = inbox.messages[:1], 2
	fixture.mu.Unlock()
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	credential := "fixture-vault-" + name
	if err := os.WriteFile(filepath.Join(root, "supervisor", credential), []byte(private+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	account := setupLinuxMutationAccount(t, root, ca, port, public, private, credential, name+"@example.invalid")
	return fixture, account
}

func TestLinuxMirrorWatchCancelsStalledInventoryAndRestarts(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	pause := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
	fixture.mu.Lock()
	fixture.pause = pause
	fixture.mu.Unlock()
	released := false
	defer func() {
		if !released {
			close(pause.release)
		}
	}()
	watch := startLinuxFixtureWatch(t, root, account)
	awaitLinuxWatchFixture(t, watch, pause.ready)
	stopLinuxFixtureWatch(t, watch)
	close(pause.release)
	released = true
	if !run(0, nil, "sync", "--account", account).OK {
		t.Fatal("watch cancellation left an account lock or a broken checkpoint")
	}
}

func TestLinuxMirrorWatchCancelsRawTransferAndKeepsCheckpoint(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	pause := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
	fixture.mu.Lock()
	fixture.watching = &mirrorFixtureWatch{rawPause: pause}
	inbox := fixture.boxes["INBOX"]
	message := mirrorFixtureMail("INBOX", inbox.next, inbox.modseq+1)
	inbox.messages = append(inbox.messages, message)
	inbox.next++
	inbox.modseq++
	fixture.mu.Unlock()
	released := false
	defer func() {
		if !released {
			close(pause.release)
		}
	}()
	watch := startLinuxFixtureWatch(t, root, account)
	awaitLinuxWatchFixture(t, watch, pause.ready)
	stopLinuxFixtureWatch(t, watch)
	close(pause.release)
	released = true
	if !run(0, nil, "sync", "--account", account).OK {
		t.Fatal("raw transfer cancellation left a broken checkpoint")
	}
	pageData := run(0, nil, "messages", "list", "--offline", "--mailbox", "inbox").Data.Page
	var page mail.MessagePage
	if pageData == nil || json.Unmarshal(encodedPage(t, pageData), &page) != nil || len(page.Messages) != 9 {
		t.Fatal("restarted sync did not recover the pending message")
	}
	for _, row := range page.Messages {
		ref, err := mailref.DecodeMessage(row.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if ref.ExpectedIMAPUID == uint32(message.uid) {
			raw := run(0, nil, "messages", "raw", row.Ref, "--offline").Data.RawSource
			if raw == nil || *raw != message.source {
				t.Fatal("canceling the raw transfer published partial bytes")
			}
			return
		}
	}
	t.Fatal("the restarted snapshot lost the interrupted UID")
}

func TestLinuxMirrorWatchRepeatedProcessOwnership(t *testing.T) {
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1)}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	cycles := 4
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") == "1" {
		cycles = 100
	}
	for range cycles {
		watch := startLinuxFixtureWatch(t, root, account)
		awaitLinuxWatchFixture(t, watch, idle.idleReady)
		pid := watch.process.Process.Pid
		children, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
		if err != nil || len(bytes.TrimSpace(children)) != 0 {
			t.Fatalf("foreground watcher launched a resident child: %q, %v", children, err)
		}
		result := stopLinuxFixtureWatch(t, watch)
		if result.Data.SyncResult == nil || len(result.Data.SyncResult.Watch) != 1 ||
			result.Data.SyncResult.Watch[0].CompletedPasses != 1 {
			t.Fatalf("an earlier watch retained ownership after teardown: %+v", result.Data.SyncResult)
		}
	}
	fixture.mu.Lock()
	logins := fixture.watching.logins
	fixture.mu.Unlock()
	if logins < cycles || logins > cycles*2 {
		t.Fatalf("%d watch cycles initiated %d authenticated sessions", cycles, logins)
	}
}

func TestLinuxMirrorWatchUsesSystemdSupervisorCredentials(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_SYSTEMD_WATCH") != "1" {
		t.Skip("a native systemd user-manager fixture was not requested")
	}
	root, fixture, _, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	idle := &mirrorFixtureWatch{idleReady: make(chan struct{}, 1), idleChange: make(chan struct{}, 1)}
	fixture.mu.Lock()
	fixture.watching = idle
	fixture.mu.Unlock()
	binary, args, environment := linuxFixtureWatchInvocation(t, root, account)
	unit := "mailcli-watch-fixture-" + filepath.Base(root)
	key := filepath.Join(root, "supervisor", "fixture-vault-identity")
	hostRuntime := os.Getenv(hostRuntimeDirectoryVariable)
	if hostRuntime == "" {
		t.Fatal("the systemd fixture was requested, but the host has no XDG_RUNTIME_DIR for its user manager")
	}
	// systemctl and systemd-run reach the user manager through its runtime
	// directory; TestMain replaced XDG_RUNTIME_DIR with a private one.
	manager := append(slices.DeleteFunc(os.Environ(), func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return key == "XDG_RUNTIME_DIR" || key == "DBUS_SESSION_BUS_ADDRESS"
	}), "XDG_RUNTIME_DIR="+hostRuntime)
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		parameters := []string{"--user", "--wait", "--pipe", "--collect", "--quiet", "--unit=" + unit,
			"--property=LoadCredential=fixture-vault-identity:" + key,
			"--property=TimeoutStopSec=5s",
			"--property=UnsetEnvironment=DISPLAY WAYLAND_DISPLAY DBUS_SESSION_BUS_ADDRESS"}
		for _, value := range environment {
			parameters = append(parameters, "--setenv="+value)
		}
		parameters = append(append(parameters, "--", binary), args...)
		process := exec.CommandContext(ctx, "systemd-run", parameters...)
		process.Env = manager
		stop := func() error {
			stopContext, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			command := exec.CommandContext(stopContext, "systemctl", "--user", "stop", unit+".service")
			command.Env = manager
			return command.Run()
		}
		watch := startLinuxFixtureWatchProcess(t, process, cancel, stop)
		t.Cleanup(func() {
			// A failed assertion must release only this transient fixture.
			_ = stop()
		})
		awaitLinuxWatchFixture(t, watch, idle.idleReady)
		started := time.Now()
		if result := stopLinuxFixtureWatch(t, watch); result.Data.SyncResult == nil || !result.Data.SyncResult.Triggered {
			t.Fatal("supervised watch could not unlock and synchronize after service restart")
		}
		if elapsed := time.Since(started); elapsed >= 5*time.Second {
			t.Fatalf("supervised watcher exceeded its documented stop budget: %v", elapsed)
		}
	}
}

func TestLinuxMirrorDoctorIsLocalUntilLiveProbe(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	fixture.mu.Lock()
	before := fixture.connections
	fixture.mu.Unlock()
	local := offlineLinuxJSON(t, root, filepath.Join(root, "mirror-ca.pem"), 0, true, "doctor", "--account", account, "--diagnostics")
	fixture.mu.Lock()
	afterLocal := fixture.connections
	fixture.mu.Unlock()
	if before != afterLocal || !local.OK || len(local.Data.Timings) != 1 ||
		!hasLinuxDoctorCheck(local, "mirror", "pass") || !hasLinuxDoctorCheck(local, "tls_trust", "pass") {
		t.Fatalf("local diagnostics were incomplete or used the provider: %d -> %d, %+v", before, afterLocal, local.Data.Checks)
	}
	live := run(0, nil, "doctor", "--account", account, "--live", "--diagnostics")
	fixture.mu.Lock()
	afterLive := fixture.connections
	fixture.mu.Unlock()
	id, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	if afterLive == afterLocal || !hasLinuxDoctorCheck(live, "account/"+account+"/imap", "pass") ||
		len(live.Data.Timings) != 2 {
		t.Fatalf("live readiness did not distinguish the receiving leg: %+v", live.Data.Checks)
	}
	empty := t.TempDir()
	unconfigured := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", empty, filepath.Join(root, "mirror-ca.pem"), nil, nil, 1, time.Minute, nil,
		"doctor", "--json")
	if !hasLinuxDoctorCheck(unconfigured, "accounts", "fail") || !hasLinuxDoctorCheck(unconfigured, "mirror", "skip") {
		t.Fatalf("unconfigured local profile diagnostics did not explain the missing setup: %+v", unconfigured.Data.Checks)
	}
	noRoots := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, filepath.Join(root, "missing-ca.pem"), nil, nil, 1, time.Minute, nil,
		"doctor", "--account", account, "--json")
	if !hasLinuxDoctorCheck(noRoots, "tls_trust", "fail") {
		t.Fatal("the local diagnostic did not report the missing CA bundle")
	}
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"),
		State: filepath.Join(root, "state", "mailcli"), Cache: filepath.Join(root, "cache", "mailcli")}
	profiles := accounts.NewStore(paths)
	catalog, err := profiles.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(id.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	reserve := uint64(1 << 50)
	profile.MailboxPolicy.FreeSpaceReserveBytes = &reserve
	profile.MailboxPolicy.MaximumStoredBytes = 1
	profile, err = profiles.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	limited := run(1, nil, "doctor", "--account", account)
	prefix := "account/" + account + "/"
	if !hasLinuxDoctorCheck(limited, prefix+"disk", "fail") || !hasLinuxDoctorCheck(limited, prefix+"source_budget", "warn") {
		t.Fatalf("doctor missed the exhausted local storage budget: %+v", limited.Data.Checks)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	missing := run(1, nil, "doctor", "--account", account, "--live")
	if !slices.ContainsFunc(missing.Data.Checks, func(check mail.Check) bool {
		return check.Name == prefix+"imap" && check.Status == "fail" && check.Code == "account_credential_unlock_required"
	}) {
		t.Fatalf("live doctor did not identify the unavailable key: %+v", missing.Data.Checks)
	}
	profile.Vault, profile.CredentialBackend = nil, accounts.CredentialSecretService
	if _, err := profiles.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	fallback := run(1, nil, "doctor", "--account", account)
	socket, err := os.Stat(fmt.Sprintf("/run/user/%d/bus", os.Geteuid()))
	wantStatus := "warn"
	if err == nil && socket.Mode()&os.ModeSocket != 0 {
		metadata, ok := socket.Sys().(*syscall.Stat_t)
		if ok && metadata.Uid == uint32(os.Geteuid()) {
			wantStatus = "skip"
		}
	}
	if !hasLinuxDoctorCheck(fallback, prefix+"imap_credential", wantStatus) {
		t.Fatalf("local doctor misreported the fallback session bus: %+v", fallback.Data.Checks)
	}
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.connections != afterLive {
		t.Fatalf("a local doctor or missing unlock key reached the configured provider: %d -> %d connections", afterLive, fixture.connections)
	}
}

func hasLinuxDoctorCheck(value envelope, name, status string) bool {
	return slices.ContainsFunc(value.Data.Checks, func(check mail.Check) bool {
		return check.Name == name && check.Status == status
	})
}

func linuxFixtureAccountRef(t *testing.T, reference string) string {
	t.Helper()
	message, err := mailref.DecodeMessage(reference)
	if err != nil {
		t.Fatal(err)
	}
	account, err := mailref.EncodeAccount(message.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

type linuxFixtureWatchProcess struct {
	process *exec.Cmd
	output  bytes.Buffer
	stderr  linuxFixtureWatchDiagnostics
	done    chan error
	stop    func() error
}

type linuxFixtureWatchDiagnostics struct {
	buffer   bytes.Buffer
	live     chan struct{}
	once     sync.Once
	poll     chan struct{}
	pollOnce sync.Once
}

func (diagnostics *linuxFixtureWatchDiagnostics) String() string {
	return diagnostics.buffer.String()
}

func (diagnostics *linuxFixtureWatchDiagnostics) Write(payload []byte) (int, error) {
	count, err := diagnostics.buffer.Write(payload)
	if bytes.Contains(diagnostics.buffer.Bytes(), []byte("state=watching")) {
		diagnostics.once.Do(func() { close(diagnostics.live) })
	}
	if bytes.Contains(diagnostics.buffer.Bytes(), []byte("reason=idle_ended")) {
		diagnostics.pollOnce.Do(func() { close(diagnostics.poll) })
	}
	return count, err
}

func startLinuxFixtureWatch(t *testing.T, root, account string) *linuxFixtureWatchProcess {
	t.Helper()
	return startLinuxFixtureWatchWithLimit(t, root, account, 45*time.Second)
}

func startLinuxFixtureWatchWithLimit(t *testing.T, root, account string, limit time.Duration) *linuxFixtureWatchProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	binary, args, environment := linuxFixtureWatchInvocation(t, root, account)
	process := exec.CommandContext(ctx, binary, args...)
	process.Env = append(slices.DeleteFunc(os.Environ(), func(value string) bool {
		key, _, _ := strings.Cut(value, "=")
		return key == "DISPLAY" || key == "WAYLAND_DISPLAY" || key == "DBUS_SESSION_BUS_ADDRESS"
	}), environment...)
	return startLinuxFixtureWatchProcess(t, process, cancel, func() error { return process.Process.Signal(syscall.SIGTERM) })
}

func linuxFixtureWatchInvocation(t *testing.T, root, account string) (string, []string, []string) {
	t.Helper()
	binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY")
	args := []string{"sync", "--watch", "--account", account, "--json"}
	if binary == "" {
		var err error
		binary, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		args = append([]string{"-test.run=^TestMirrorCLIProcess$", "--"}, args...)
	}
	// The isolation marker keeps a child's TestMain from replacing these
	// overrides when the child does not inherit the parent environment.
	return binary, args, []string{"MAILCLI_TEST_ACCOUNT_CHILD=1", "MAILCLI_TEST_CLI_HOME_ISOLATED=1",
		"SSL_CERT_FILE=" + filepath.Join(root, "mirror-ca.pem"), "SSL_CERT_DIR=" + filepath.Join(root, "no-host-certs"),
		"XDG_CONFIG_HOME=" + filepath.Join(root, "config"), "XDG_DATA_HOME=" + filepath.Join(root, "data"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CACHE_HOME=" + filepath.Join(root, "cache")}
}

func startLinuxFixtureWatchProcess(t *testing.T, process *exec.Cmd, cancel context.CancelFunc, stop func() error) *linuxFixtureWatchProcess {
	t.Helper()
	watch := &linuxFixtureWatchProcess{process: process, done: make(chan error, 1), stop: stop,
		stderr: linuxFixtureWatchDiagnostics{live: make(chan struct{}), poll: make(chan struct{})}}
	process.Stdout, process.Stderr = &watch.output, &watch.stderr
	if err := process.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() {
		watch.done <- process.Wait()
		close(watch.done)
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-watch.done; err != nil {
			t.Logf("watch fixture ended during cleanup: %v", err)
		}
	})
	return watch
}

func awaitLinuxWatchFixture(t *testing.T, watch *linuxFixtureWatchProcess, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case err := <-watch.done:
		t.Fatalf("watch exited before the fixture event: %v (%s %s)", err, &watch.output, &watch.stderr)
	case <-time.After(7 * time.Second):
		t.Fatal("watch did not reach the expected protocol boundary")
	}
}

func stopLinuxFixtureWatch(t *testing.T, watch *linuxFixtureWatchProcess) envelope {
	t.Helper()
	if err := watch.stop(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	select {
	case err := <-watch.done:
		if err != nil {
			t.Fatalf("watch did not stop cleanly: %v (%s %s)", err, &watch.output, &watch.stderr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch exceeded the five-second shutdown target")
	}
	var result envelope
	if err := json.Unmarshal(watch.output.Bytes(), &result); err != nil || !result.OK {
		t.Fatalf("watch output after shutdown was not one success envelope: %v (%s)", err, &watch.output)
	}
	if strings.Contains(watch.output.String(), mirrorFixturePassword) || strings.Contains(watch.stderr.String(), mirrorFixturePassword) {
		t.Fatal("watch exposed a credential value")
	}
	return result
}
