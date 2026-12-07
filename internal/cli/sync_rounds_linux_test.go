//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

func syncRoundReport(gap string, headers int) mail.LinuxSyncAccountReport {
	return mail.LinuxSyncAccountReport{Mailboxes: []mail.LinuxSyncMailboxReport{{ServerName: "INBOX", HeaderCount: headers, Gap: gap}}}
}

// TestSyncLinuxProfileRounds drives the round loop with scripted rounds: a
// sufficient budget runs until the scope is complete, an exhausted budget
// stops after one round with a retry signal, and rounds stop when they make
// no progress, fail, or hit a gap that another round cannot advance.
func TestSyncLinuxProfileRounds(t *testing.T) {
	future, past := time.Now().Add(time.Minute), time.Now().Add(-time.Second)
	failure := errors.New("round failed")
	for _, test := range []struct {
		name         string
		deadline     time.Time
		rounds       []mail.LinuxSyncAccountReport
		errs         []error
		expiring     bool
		wantRounds   int
		wantComplete bool
		wantContinue bool
		wantErr      error
	}{
		{name: "budget completes", deadline: future, wantRounds: 3, wantComplete: true,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("inventory_pending", 1024), syncRoundReport("source_pending", 2048), syncRoundReport("", 2500)}},
		{name: "budget spent", deadline: past, wantRounds: 1, wantContinue: true,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("source_pending", 1024), syncRoundReport("", 2500)}},
		{name: "no progress", deadline: future, wantRounds: 2, wantContinue: true,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("source_pending", 1024), syncRoundReport("source_pending", 1024), syncRoundReport("", 2500)}},
		{name: "access token expiring", deadline: future, expiring: true, wantRounds: 1, wantContinue: true,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("source_pending", 1024), syncRoundReport("", 2500)}},
		{name: "gap needs disk space", deadline: future, wantRounds: 1,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("disk_space", 1024), syncRoundReport("", 2500)}},
		{name: "round fails", deadline: future, wantRounds: 2, wantErr: failure,
			rounds: []mail.LinuxSyncAccountReport{syncRoundReport("index_pending", 1024), syncRoundReport("index_pending", 1024)},
			errs:   []error{nil, failure}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			report, err := syncLinuxProfileRounds(test.deadline, func() bool { return !test.expiring }, func() (mail.LinuxSyncAccountReport, error) {
				calls++
				if calls > len(test.rounds) {
					t.Fatalf("round %d was not scripted", calls)
				}
				var roundErr error
				if calls <= len(test.errs) {
					roundErr = test.errs[calls-1]
				}
				return test.rounds[calls-1], roundErr
			})
			if calls != test.wantRounds || !errors.Is(err, test.wantErr) {
				t.Fatalf("ran %d rounds with %v, want %d rounds and %v", calls, err, test.wantRounds, test.wantErr)
			}
			if err != nil {
				report.FailureCode = "imap_unavailable"
			}
			complete, continuable := linuxSyncCompleteness([]mail.LinuxSyncAccountReport{report})
			if complete != test.wantComplete || continuable != test.wantContinue {
				t.Fatalf("completeness = %t, continuable = %t; want %t, %t", complete, continuable, test.wantComplete, test.wantContinue)
			}
		})
	}
}

func TestLinuxSyncConfigLastsARound(t *testing.T) {
	now := time.Now()
	for name, test := range map[string]struct {
		expiry time.Time
		want   bool
	}{
		"password":       {want: true},
		"fresh token":    {expiry: now.Add(time.Hour), want: true},
		"expiring token": {expiry: now.Add(linuxSyncRoundBound), want: false},
	} {
		if got := linuxSyncConfigLastsARound(transport.ImapConfig{OAuthExpiry: test.expiry}, now); got != test.want {
			t.Fatalf("%s: lasts a round = %t, want %t", name, got, test.want)
		}
	}
}

// An incomplete sync that another run advances asks for the same command
// again without a wait; a complete or stuck one keeps the coverage check.
func TestSyncNextActionRetriesContinuableSync(t *testing.T) {
	incomplete, complete := false, true
	next := pendingNextAction(responseData{SyncResult: &mail.SyncResult{AccountRef: "acct_fixture", Triggered: true,
		Complete: &incomplete, Continuable: true, MaxSeconds: 120}})
	want := []string{"--account", "acct_fixture", "--max-seconds", "120", "--json"}
	if next == nil || next.Do != "retry" || next.Command != "sync" || next.WaitSeconds != 0 || !slices.Equal(next.Args, want) {
		t.Fatalf("continuable sync next = %+v, want retry sync %v", next, want)
	}
	for name, result := range map[string]mail.SyncResult{
		"complete": {Triggered: true, Complete: &complete},
		"stuck":    {Triggered: true, Complete: &incomplete},
	} {
		if next := pendingNextAction(responseData{SyncResult: &result}); next == nil || next.Do != "check_state" {
			t.Fatalf("%s sync next = %+v, want the coverage check", name, next)
		}
	}
}

// appendFixtureInbox adds count unseen messages to the fixture inbox.
func appendFixtureInbox(fixture *linuxMirrorFixture, count int) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	inbox := fixture.boxes["INBOX"]
	inbox.modseq++
	for range count {
		inbox.messages = append(inbox.messages, mirrorFixtureMail("INBOX", inbox.next, inbox.modseq))
		inbox.next++
	}
}

func fixtureSyncTotals(t *testing.T, response envelope) (headers, raw int) {
	t.Helper()
	if !response.OK || response.Data.SyncResult == nil || len(response.Data.SyncResult.Linux) != 1 || response.Data.SyncResult.Complete == nil {
		t.Fatalf("sync lost its coverage report: %+v %+v", response.Error, response.Data.SyncResult)
	}
	for _, mailbox := range response.Data.SyncResult.Linux[0].Mailboxes {
		headers += mailbox.HeaderCount
		raw += mailbox.RawComplete
	}
	return headers, raw
}

// TestLinuxSyncBudgetContinuesPastTheRawLimit runs the CLI against the IMAP
// fixture: a run without a budget stops at the 1,024-source bound with a
// retry signal, the retry completes, and a budgeted run fetches more than
// 1,024 new sources in one invocation and reports the scope complete.
func TestLinuxSyncBudgetContinuesPastTheRawLimit(t *testing.T) {
	manifest, outputs := fixtureOutputContracts(t)
	root := t.TempDir()
	fixture, port, ca := newLinuxMirrorFixture(t, root, true)
	appendFixtureInbox(fixture, 200)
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
	ref := setup.Data.AccountChange.Ref
	invoke := func(args ...string) envelope {
		t.Helper()
		flags := append(slices.Clone(args), "--account", ref, "--unlock-fd", "3", "--json")
		result, payload := captureLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, []string{private}, 0, 120*time.Second, nil, flags...)
		validateCommandFixture(t, payload, manifest, outputs)
		return result
	}

	bounded := invoke("sync")
	// The bound is 1,024 sources per mailbox: 1,024 of 1,222 inbox messages
	// plus both Sent messages.
	if _, raw := fixtureSyncTotals(t, bounded); *bounded.Data.SyncResult.Complete || raw != 1026 {
		t.Fatalf("unbudgeted run: complete=%t raw=%d, want incomplete at 1,026 sources", *bounded.Data.SyncResult.Complete, raw)
	}
	if next := bounded.Next; next == nil || next.Do != "retry" || next.Command != "sync" || next.WaitSeconds != 0 ||
		!slices.Equal(next.Args, []string{"--account", ref, "--json"}) {
		t.Fatalf("incomplete run next = %+v, want an immediate retry of the same command", next)
	}
	// Search indexing advances 64 documents per mailbox and round, so the
	// retry needs a budget to finish sources and index in one invocation.
	retried := invoke("sync", "--max-seconds", "90")
	if headers, raw := fixtureSyncTotals(t, retried); !*retried.Data.SyncResult.Complete || raw != 1224 || headers != 1224 {
		t.Fatalf("budgeted retry: complete=%t headers=%d raw=%d next=%+v, want complete 1224", *retried.Data.SyncResult.Complete, headers, raw, retried.Next)
	}
	for _, mailbox := range retried.Data.SyncResult.Linux[0].Mailboxes {
		if mailbox.Gap != "" {
			t.Fatalf("complete sync left mailbox work: %+v", mailbox)
		}
	}
	if retried.Next != nil && retried.Next.Do == "retry" {
		t.Fatalf("a complete sync asked for a retry: %+v", retried.Next)
	}

	appendFixtureInbox(fixture, 1100)
	before := fixture.rawReadCount()
	budgeted := invoke("sync", "--max-seconds", "90")
	if headers, raw := fixtureSyncTotals(t, budgeted); !*budgeted.Data.SyncResult.Complete || raw != 2324 || headers != 2324 {
		t.Fatalf("budgeted run: complete=%t headers=%d raw=%d, want complete 2324", *budgeted.Data.SyncResult.Complete, headers, raw)
	}
	if fetched := fixture.rawReadCount() - before; fetched <= 1024 {
		t.Fatalf("budgeted run fetched %d sources, want more than the 1,024 per-round bound", fetched)
	}
}

func TestSyncMaxSecondsRange(t *testing.T) {
	for name, args := range map[string][]string{
		"zero":            {"--max-seconds", "0", "--json"},
		"above maximum":   {"--max-seconds", "601", "--json"},
		"negative":        {"--max-seconds", "-5", "--json"},
		"with check":      {"--max-seconds", "30", "--check", "--json"},
		"with index-only": {"--max-seconds", "30", "--index-only", "--json"},
		"with watch":      {"--max-seconds", "30", "--watch", "--json"},
	} {
		var stdout, stderr bytes.Buffer
		code := runSync(t.Context(), nil, args, &stdout, &stderr)
		var response envelope
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatalf("%s: %v %s", name, err, stderr.String())
		}
		if code == 0 || response.Error == nil || response.Error.Code != "invalid_argument" {
			t.Fatalf("%s: exit %d, error %+v; want invalid_argument", name, code, response.Error)
		}
	}
}
