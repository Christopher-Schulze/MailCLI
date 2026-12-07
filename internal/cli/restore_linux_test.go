//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func TestLinuxMirrorRestoreFencesHistoricalMutationAndKeepsOfflineMail(t *testing.T) {
	source, imap, run, refs, sent := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	secondIMAP, second := addLinuxFixtureWatchAccount(t, source, "other")
	run(0, nil, "sync", "--account", second)
	oldDraft := createLinuxReviewedFixtureDraft(t, run, mail.DraftInput{AccountRef: account, From: "reader@example.invalid",
		Subject: "Historical local draft", Body: "Retain this exact draft.", To: []mail.Recipient{{Address: "recipient@example.invalid"}}})
	ageLinuxRestoreFixtureDraft(t, source, oldDraft.Ref)
	original := run(0, nil, "messages", "raw", refs[3], "--offline").Data.RawSource
	if original == nil {
		t.Fatal("fixture does not have an original to recover")
	}
	imap.mu.Lock()
	imap.mutations.discardReply = true
	imap.mu.Unlock()
	lost := run(1, nil, "messages", "copy", refs[3], "--mailbox", sent)
	assertFixtureSendCode(t, lost, transport.CodeIMAPCopyOutcomeUnknown)
	if lost.Data.MessageState == nil || lost.Data.MessageState.ServerTruth == nil {
		t.Fatal("the uncertain copy did not retain an operation identity")
	}
	restored := coldRestoreLinuxFixture(t, source)
	ca := filepath.Join(source, "mirror-ca.pem")
	probe := func(exit int, args ...string) envelope {
		t.Helper()
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", restored, ca, nil, nil, exit, time.Minute, nil,
			append(slices.Clone(args), "--json")...)
	}
	connections := func(fixture *linuxMirrorFixture) int {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		return fixture.connections
	}
	before, secondBefore := connections(imap), connections(secondIMAP)
	operation := lost.Data.MessageState.ServerTruth.OperationID
	inspect := []string{"messages", "effect", "--account", account, "--operation-id", operation}
	historical := probe(0, inspect...).Data.MailboxEffect
	if historical == nil || !historical.Historical || historical.Certainty != mail.EffectUnknown ||
		historical.SourceRef != "" || historical.TargetRef != "" {
		t.Fatalf("historical effect was hidden or issued a fresh reference: %+v", historical)
	}
	assertFixtureSendCode(t, probe(1, append(slices.Clone(inspect), "--observe")...), "restore_quarantine")
	ref := restoreFixtureMessageRef(t, probe(0, "messages", "list", "--account", account, "--offline"), 3)
	if ref == refs[3] {
		t.Fatal("the restore did not issue a new reference epoch")
	}
	assertFixtureSendCode(t, probe(1, "messages", "raw", refs[3], "--offline"), "stale_reference")
	raw := probe(0, "messages", "raw", ref, "--offline").Data.RawSource
	if raw == nil || sha256.Sum256([]byte(*raw)) != sha256.Sum256([]byte(*original)) {
		t.Fatal("restored raw message bytes differ from the backup")
	}
	assertFixtureSendCode(t, probe(1, "sync", "--account", account), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "sync", "--watch", "--account", account), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "messages", "copy", ref, "--mailbox", sent), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "drafts", "discard", "--ref", oldDraft.Ref, "--confirm"), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "drafts", "edit", "--ref", oldDraft.Ref), "restore_quarantine")
	if got := probe(0, "drafts", "inspect", oldDraft.Ref, "--view", "full").Data.Draft; got == nil || got.Revision != oldDraft.Revision {
		t.Fatal("restore did not retain the existing unsent draft revision")
	}
	supervisor := os.Getenv("CREDENTIALS_DIRECTORY")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	assertFixtureSendCode(t, probe(1, "accounts", "setup", "--account", account, "--resume-restored", "--confirm"), "account_credential_unlock_required")
	if connections(imap) != before || connections(secondIMAP) != secondBefore {
		t.Fatal("quarantined activity or a missing key reached a mail provider")
	}
	t.Setenv("CREDENTIALS_DIRECTORY", supervisor)
	clearance := filepath.Join(restored, "data", "mailcli", "restore")
	if err := os.WriteFile(clearance, []byte("fixture unavailable clearance directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertFixtureSendCode(t, probe(1, "accounts", "setup", "--account", account, "--resume-restored", "--confirm"), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "sync", "--account", account), "restore_quarantine")
	if err := os.Remove(clearance); err != nil {
		t.Fatal(err)
	}
	resume := probe(0, "accounts", "setup", "--account", account, "--resume-restored", "--confirm")
	if change := resume.Data.AccountChange; change == nil || change.State != "restored_resumed" || change.Ref != account {
		t.Fatalf("resume failed to clear only the selected profile: %+v", change)
	}
	probe(0, "sync", "--account", account)
	assertFixtureSendCode(t, probe(1, "sync", "--account", second), "restore_quarantine")
	assertFixtureSendCode(t, probe(1, "messages", "copy", ref, "--mailbox", sent), "restore_quarantine")
	if current := restoreFixtureMessageRef(t, probe(0, "messages", "list", "--account", account, "--offline"), 3); current != ref {
		t.Fatal("resuming an account changed the restored epoch a second time")
	}
	if err := os.Mkdir(filepath.Join(restored, "supervisor"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", filepath.Join(restored, "supervisor"))
	newIMAP, newAccount := addLinuxFixtureWatchAccount(t, restored, "restore-fresh")
	newIMAP.mu.Lock()
	newIMAP.mutations = &mirrorFixtureMutations{}
	newIMAP.boxes["Trash"] = &mirrorFixtureBox{validity: 88, next: 1}
	newIMAP.mu.Unlock()
	probe(0, "sync", "--account", newAccount)
	newRef := restoreFixtureMessageRef(t, probe(0, "messages", "list", "--account", newAccount, "--offline"), 1)
	current := probe(0, "messages", "mark", newRef, "--read", "true").Data.MessageState
	newIMAP.mu.Lock()
	newStores := newIMAP.mutations.storeCount
	newIMAP.mu.Unlock()
	if current == nil || !current.Read || newStores != 1 {
		t.Fatalf("current-epoch profile did not apply exactly one flag change: state=%+v stores=%d", current, newStores)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", supervisor)
	fresh := probe(0, "drafts", "create", "--account", newAccount, "--from", "restore-fresh@example.invalid",
		"--to", "recipient@example.invalid", "--subject", "Current epoch", "--body", "Current epoch fixture").Data.Draft
	if fresh == nil {
		t.Fatal("current-epoch draft could not be created")
	}
	ageLinuxRestoreFixtureDraft(t, restored, fresh.Ref)
	oldPath := filepath.Join("data", "mailcli", "drafts", oldDraft.Ref+".json")
	previewPrune := probe(0, "drafts", "prune", "--older-than", "7").Data.PruneResult
	if previewPrune == nil || len(previewPrune.Candidates) != 1 || previewPrune.Candidates[0].Ref != fresh.Ref {
		t.Fatalf("prune preview did not distinguish current and historical epochs: %+v", previewPrune)
	}
	pruned := probe(0, "drafts", "prune", "--older-than", "7", "--confirm").Data.PruneResult
	if pruned == nil || !slices.Equal(pruned.Removed, []string{fresh.Ref}) ||
		restoreFixtureDigest(t, filepath.Join(restored, oldPath)) != restoreFixtureDigest(t, filepath.Join(source, oldPath)) {
		t.Fatalf("epoch-scoped pruning changed historical evidence: %+v", pruned)
	}
	assertFixtureSendCode(t, probe(1, "drafts", "send", fresh.Ref, "--expected-revision", fresh.Revision, "--confirm"), "not_found")
	assertFixtureSendCode(t, probe(1, "drafts", "reconcile", fresh.Ref), "not_found")
	assertFixtureSendCode(t, probe(1, "drafts", "discard", fresh.Ref, "--confirm"), "not_found")
	available := restoreFixtureMessageRef(t, probe(0, "messages", "list", "--account", account, "--offline"), 1)
	probe(0, "messages", "mark", available, "--read", "true")
	imap.mu.Lock()
	copies, stores := imap.mutations.copyCount, imap.mutations.storeCount
	imap.mu.Unlock()
	if copies != 1 || stores != 1 || connections(secondIMAP) != secondBefore {
		t.Fatalf("restart crossed the account or historical effect fence: copies=%d stores=%d", copies, stores)
	}
}

func TestLinuxMirrorRestoreNeverResubmitsHistoricalDrafts(t *testing.T) {
	source := t.TempDir()
	imap, imapPort, ca := newLinuxMirrorFixture(t, source, false)
	imap.mu.Lock()
	imap.sending = &mirrorFixtureSending{failAppend: true}
	imap.boxes["INBOX"].messages, imap.boxes["INBOX"].next = nil, 1
	imap.boxes["Sent"].messages, imap.boxes["Sent"].next = nil, 1
	imap.mu.Unlock()
	smtp, smtpPort := newLinuxSubmissionFixture(t, imap)
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "reader@example.invalid",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: imapPort, Username: "reader", TLSMode: accounts.TLSImplicit},
		SMTP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: smtpPort, Username: "send-fixture", TLSMode: accounts.TLSImplicit},
	})
	if err != nil {
		t.Fatal(err)
	}
	setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", source, ca, configuration, []string{mirrorFixturePassword, fixtureSubmissionPassword, private},
		0, time.Minute, nil, "accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service",
		"--vault-recipient", public, "--imap-credential-fd", "3", "--smtp-credential-fd", "4", "--unlock-fd", "5", "--json")
	if setup.Data.AccountChange == nil {
		t.Fatal("fixture profile is missing")
	}
	account := setup.Data.AccountChange.Ref
	run := func(root string) func(int, []byte, ...string) envelope {
		return func(exit int, input []byte, args ...string) envelope {
			t.Helper()
			var keys []string
			if slices.Contains(args, "--confirm") && (slices.Contains(args, "send") || slices.Contains(args, "--resume-restored")) || slices.Contains(args, "reconcile") {
				args = append(slices.Clone(args), "--unlock-fd", "3")
				keys = []string{private}
			}
			return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, input, keys, exit, time.Minute, nil,
				append(slices.Clone(args), "--json")...)
		}
	}
	input := mail.DraftInput{AccountRef: account, From: "reader@example.invalid", Subject: "Recovery checkpoint",
		To: []mail.Recipient{{Address: "recipient@example.invalid"}}, Body: "Independent observation of this exact MIME."}
	pending := createLinuxReviewedFixtureDraft(t, run(source), input)
	stale := createLinuxReviewedFixtureDraft(t, run(source), input)
	send := func(draft *mail.Draft) []string {
		return []string{"drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm"}
	}
	accepted := run(source)(1, nil, send(pending)...).Data.SendResult
	if accepted == nil || !accepted.SubmissionAccepted || accepted.SentCopyObserved {
		t.Fatalf("expected a known accepted SMTP delivery with pending Sent copy: %+v", accepted)
	}
	restored := coldRestoreLinuxFixture(t, source)
	postBackup := run(source)(0, nil, send(stale)...).Data.SendResult
	if postBackup == nil || !postBackup.SubmissionAccepted {
		t.Fatal("did not establish the SMTP acceptance after the cold backup")
	}
	start := run(restored)
	assertFixtureSendCode(t, start(1, nil, "drafts", "reconcile", pending.Ref, "--observe-only"), "restore_quarantine")
	start(0, nil, "accounts", "setup", "--account", account, "--resume-restored", "--confirm")
	assertFixtureSendCode(t, start(1, nil, send(stale)...), "restore_quarantine")
	assertFixtureSendCode(t, start(1, nil, "drafts", "reconcile", pending.Ref), "restore_quarantine")
	if result := start(0, nil, "drafts", "prune", "--older-than", "7", "--confirm").Data.PruneResult; result == nil || len(result.Removed) != 0 {
		t.Fatalf("prune removed historical send evidence: %+v", result)
	}
	missingEnvelope := start(1, nil, "drafts", "reconcile", pending.Ref, "--observe-only")
	missing := missingEnvelope.Data.SendResult
	if missing == nil || missing.SentCopyObserved || !missing.DraftRetained || missing.AttemptID != accepted.AttemptID {
		t.Fatalf("missing Sent evidence incorrectly settled a historical attempt: %+v", missing)
	}
	if next := missingEnvelope.Next; next == nil || next.Command == "drafts.reconcile" && !slices.Contains(next.Args, "--observe-only") {
		t.Fatalf("observe-only failure recommends a finalizing write: %+v", next)
	}
	_, delivered := smtp.snapshot()
	if len(delivered) != 2 {
		t.Fatal("restore replayed or lost a known recipient delivery")
	}
	if err := imap.fileSentMessage(delivered[0].rfc822, false); err != nil {
		t.Fatal(err)
	}
	observedEnvelope := start(0, nil, "drafts", "reconcile", pending.Ref, "--observe-only")
	observed := observedEnvelope.Data.SendResult
	if observed == nil || !observed.SentCopyObserved || !observed.DraftRetained || observed.AttemptID != accepted.AttemptID || observed.Reconciled {
		t.Fatalf("observation did not prove the exact Sent copy while retaining the claim: %+v", observed)
	}
	if next := observedEnvelope.Next; next == nil || next.Do != "ask_user" || next.Command != "drafts.reconcile" ||
		!slices.Equal(next.Args, []string{"--ref", pending.Ref, "--json"}) {
		t.Fatalf("confirmed observation must ask before finalizing: %+v", next)
	}
	for _, suffix := range []string{".json", ".send-spool", ".send-claim"} {
		path := filepath.Join("data", "mailcli", "drafts", pending.Ref+suffix)
		if restoreFixtureDigest(t, filepath.Join(source, path)) != restoreFixtureDigest(t, filepath.Join(restored, path)) {
			t.Fatalf("observation changed retained %s bytes", suffix)
		}
	}
	count, _ := smtp.snapshot()
	imap.mu.Lock()
	appends := imap.sending.appends
	imap.sending.failAppend = false
	imap.mu.Unlock()
	if count != 2 || appends != 1 {
		t.Fatalf("restored drafts dispatched effects: SMTP DATA=%d APPEND=%d", count, appends)
	}
	// The emitted next must be executable: with the exact Sent copy proven,
	// it retires the historical claim behind a current-epoch receipt.
	next := observedEnvelope.Next
	cliArgs := strings.Split(next.Command, ".")
	for _, arg := range next.Args {
		if arg != "--json" {
			cliArgs = append(cliArgs, arg)
		}
	}
	finalized := start(0, nil, cliArgs...).Data.SendResult
	if finalized == nil || !finalized.Reconciled || finalized.DraftRetained || finalized.Receipt == nil ||
		finalized.AttemptID != accepted.AttemptID {
		t.Fatalf("executing the emitted next did not finalize the proven historical claim: %+v", finalized)
	}
	for _, suffix := range []string{".json", ".send-spool", ".send-claim"} {
		if _, err := os.Lstat(filepath.Join(restored, "data", "mailcli", "drafts", pending.Ref+suffix)); !os.IsNotExist(err) {
			t.Fatalf("finalized historical claim kept %s: %v", suffix, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(restored, "data", "mailcli", "drafts", pending.Ref+".send-receipt")); err != nil {
		t.Fatalf("finalized historical claim has no receipt: %v", err)
	}
	count, _ = smtp.snapshot()
	imap.mu.Lock()
	appends = imap.sending.appends
	imap.mu.Unlock()
	if count != 2 || appends != 1 {
		t.Fatalf("finalizing a historical claim dispatched effects: SMTP DATA=%d APPEND=%d", count, appends)
	}
	if replay := start(0, nil, "drafts", "reconcile", pending.Ref).Data.SendResult; replay == nil || replay.Receipt == nil {
		t.Fatalf("the current-epoch receipt is not terminal evidence: %+v", replay)
	}
	fresh := createLinuxReviewedFixtureDraft(t, start, input)
	if result := start(0, nil, send(fresh)...).Data.SendResult; result == nil || !result.SubmissionAccepted || !result.SentCopyObserved {
		t.Fatal("a genuinely new reviewed draft could not send after resumed access")
	}
	deliveredNow, _ := smtp.snapshot()
	replayed := start(0, nil, send(fresh)...).Data.SendResult
	if replayed == nil || !replayed.Replayed || replayed.Receipt == nil {
		t.Fatalf("current-epoch terminal receipt did not replay without delivery: %+v", replayed)
	}
	historicalCopy := coldRestoreLinuxFixture(t, restored)
	historicalReceipt := run(historicalCopy)(0, nil, "drafts", "reconcile", fresh.Ref, "--observe-only").Data.SendResult
	receiptPath := filepath.Join("data", "mailcli", "drafts", fresh.Ref+".send-receipt")
	if historicalReceipt == nil || historicalReceipt.Receipt == nil || historicalReceipt.AttemptID != replayed.AttemptID ||
		restoreFixtureDigest(t, filepath.Join(restored, receiptPath)) != restoreFixtureDigest(t, filepath.Join(historicalCopy, receiptPath)) {
		t.Fatalf("historical receipt was not observable byte-for-byte: %+v", historicalReceipt)
	}
	assertFixtureSendCode(t, run(historicalCopy)(1, nil, send(fresh)...), "restore_quarantine")
	sentNow, _ := smtp.snapshot()
	if sentNow != deliveredNow {
		t.Fatal("terminal receipt inspection repeated a delivery")
	}
}

func TestLinuxMirrorRestoreMarkerPublicationSurvivesProcessLoss(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") != "1" {
		t.Skip("requires native syscall tracing")
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []struct {
		name      string
		injection string
		published bool
	}{
		{"before marker rename", "renameat:error=EIO:signal=SIGKILL:when=1", false},
		{"after marker rename", "fsync:error=EIO:signal=SIGKILL:when=1", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			paths := statepaths.Paths{Data: filepath.Join(root, "data", "mailcli")}
			id, err := paths.EnsureStoreID(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			before := restoreFixtureDigest(t, filepath.Join(paths.Data, "store-id"))
			tracePath := filepath.Join(root, "restore.trace")
			// Match the store directory descriptor. The temporary file sync
			// and directory sync may run on different Go threads.
			fault := []string{tracer, "-f", "-yy", "-s", "256", "-P", paths.Data, "-e", "trace=fsync,renameat", "-e", "inject=" + fixture.injection,
				"-o", tracePath, "--"}
			args := []string{"restore", "begin", "--data-root", paths.Data, "--expected-store-id", id, "--confirm", "--json"}
			runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, "", nil, nil, -1, time.Minute, fault, args...)
			trace, err := os.ReadFile(tracePath)
			if err != nil || !strings.Contains(string(trace), "killed by SIGKILL") ||
				strings.Contains(string(trace), `"restore.pending") = 0`) != fixture.published {
				t.Fatalf("restore interruption missed its marker boundary: %s, %v", trace, err)
			}
			epoch, err := paths.RestoreEpoch(t.Context())
			if err != nil || (epoch != "") != fixture.published {
				t.Fatalf("interrupted marker was partial or missing: %q, %v", epoch, err)
			}
			resumed := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, "", nil, nil, 0, time.Minute, nil, args...).Data.RestoreBegin
			if resumed == nil || (resumed.State == "already_begun") != fixture.published ||
				epoch != "" && resumed.ReferenceEpoch != epoch || restoreFixtureDigest(t, filepath.Join(paths.Data, "store-id")) != before {
				t.Fatalf("retry changed published epoch or store identity: %+v", resumed)
			}
		})
	}
}

func TestLinuxMirrorRestoreDiagnosesDamagedLocalData(t *testing.T) {
	source, _, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	identity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(source, "mirror-ca.pem")
	for _, fault := range []string{"missing and corrupt objects", "corrupt database", "future database schema", "invalid restore marker"} {
		t.Run(fault, func(t *testing.T) {
			restored := coldRestoreLinuxFixture(t, source)
			mirror := filepath.Join(restored, "data", "mailcli", "mirror")
			databasePath := filepath.Join(mirror, "mail.sqlite3")
			switch fault {
			case "missing and corrupt objects":
				for uid := uint32(1); uid <= 2; uid++ {
					raw := run(0, nil, "messages", "raw", refs[uid], "--offline").Data.RawSource
					if raw == nil {
						t.Fatal("missing baseline source")
					}
					hash := sha256.Sum256([]byte(*raw))
					digest := hex.EncodeToString(hash[:])
					object := filepath.Join(mirror, "objects", identity.AccountID, digest[:2], digest)
					if uid == 1 {
						if err := os.Rename(object, object+".fixture-hold"); err != nil {
							t.Fatal(err)
						}
					} else {
						wrong := []byte(*raw)
						wrong[len(wrong)-1] ^= 1
						if err := os.WriteFile(object, wrong, 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
				offlineLinuxJSON(t, restored, ca, 0, false, "sync", "--index-only", "--rebuild-index")
				diagnosis := offlineLinuxJSON(t, restored, ca, 0, true, "doctor", "--account", account)
				if !slices.ContainsFunc(diagnosis.Data.Checks, func(c mail.Check) bool {
					return c.Name == "account/"+account+"/sources" && c.Status == "warn" &&
						strings.Contains(c.Detail, "1 missing, 1 corrupt")
				}) {
					t.Fatalf("local diagnostics did not report the corrupted and missing coverage: %+v", diagnosis.Data.Checks)
				}
				ref := restoreFixtureMessageRef(t, offlineLinuxJSON(t, restored, ca, 0, true, "messages", "list", "--account", account), 3)
				if raw := offlineLinuxJSON(t, restored, ca, 0, false, "messages", "raw", ref).Data.RawSource; raw == nil {
					t.Fatal("damaged inputs hid surviving local-only mail")
				}
				return
			case "corrupt database":
				if err := os.WriteFile(databasePath, []byte("fixture invalid database"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "future database schema":
				db, err := sql.Open("sqlite3", databasePath)
				if err != nil {
					t.Fatal(err)
				}
				_, setErr := db.ExecContext(t.Context(), "PRAGMA user_version = 100")
				if err := db.Close(); err != nil || setErr != nil {
					t.Fatalf("set future schema: %v / %v", setErr, err)
				}
			case "invalid restore marker":
				marker := filepath.Join(restored, "data", "mailcli", "restore.pending")
				if err := os.WriteFile(marker, []byte("invalid fixture marker\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				diagnosis := offlineLinuxJSON(t, restored, ca, 1, false, "doctor", "--live", "--account", account)
				if diagnosis.Error == nil || diagnosis.Error.Code != "restore_quarantine" ||
					!hasLinuxDoctorCheck(diagnosis, "restore", "fail") || slices.ContainsFunc(diagnosis.Data.Checks, func(c mail.Check) bool {
					return c.Name == "mirror" || strings.HasPrefix(c.Name, "account/")
				}) {
					t.Fatalf("invalid restore marker did not stop the live probe at the typed diagnosis: %+v", diagnosis)
				}
				if diagnosis.Next == nil || diagnosis.Next.Do != "check_state" || diagnosis.Next.Command != "doctor" ||
					!slices.Equal(diagnosis.Next.Args, []string{"--json"}) || diagnosis.Error.Guidance == nil || diagnosis.Error.Guidance.ReplayAllowed {
					t.Fatalf("unsafe restore recovery advice: %+v", diagnosis.Next)
				}
				return
			}
			before := restoreFixtureDigest(t, databasePath)
			diagnosis := offlineLinuxJSON(t, restored, ca, 1, true, "doctor", "--account", account)
			if !hasLinuxDoctorCheck(diagnosis, "mirror", "fail") || restoreFixtureDigest(t, databasePath) != before {
				t.Fatal("doctor accepted or modified an unusable restored database")
			}
		})
	}
}

func coldRestoreLinuxFixture(t *testing.T, source string) string {
	t.Helper()
	destination := t.TempDir()
	for _, name := range []string{"config", "data", "state"} {
		root := filepath.Join(source, name)
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, readErr error) error {
			if readErr != nil {
				return readErr
			}
			relative, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			target := filepath.Join(destination, relative)
			if entry.IsDir() {
				return os.Mkdir(target, 0o700)
			}
			if !entry.Type().IsRegular() || strings.HasSuffix(entry.Name(), ".lock") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := os.WriteFile(target, data, 0o600); err != nil {
				return err
			}
			if restoreFixtureDigest(t, target) != sha256.Sum256(data) {
				t.Fatalf("copied recovery bytes differ for %s", relative)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(destination, "data", "mailcli")
	storeID, err := os.ReadFile(filepath.Join(root, "store-id"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "restore.pending")
	if _, err := os.Lstat(marker); err == nil {
		fingerprint := restoreFixtureDigest(t, marker)
		previous := marker + ".previous"
		if _, err := os.Lstat(previous); !os.IsNotExist(err) {
			t.Fatalf("fixture prior marker destination already exists: %v", err)
		}
		if err := os.Rename(marker, previous); err != nil || restoreFixtureDigest(t, previous) != fingerprint {
			t.Fatalf("preserve the previous restore marker: %v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	begin := func(exit int, dataRoot, identity string) envelope {
		t.Helper()
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", destination, filepath.Join(source, "mirror-ca.pem"), nil, nil,
			exit, time.Minute, nil, "restore", "begin", "--data-root", dataRoot, "--expected-store-id", identity, "--confirm", "--json")
	}
	expected := strings.TrimSpace(string(storeID))
	assertFixtureSendCode(t, begin(2, filepath.Join(destination, "wrong-root"), expected), "invalid_argument")
	wrongStore, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	assertFixtureSendCode(t, begin(1, root, wrongStore), "restore_quarantine")
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("a bad restore request published a marker: %v", err)
	}
	first := begin(0, root, expected).Data.RestoreBegin
	second := begin(0, root, expected).Data.RestoreBegin
	if first == nil || second == nil || first.State != "begun" || second.State != "already_begun" ||
		first.ReferenceEpoch != second.ReferenceEpoch || first.StoreID != expected || first.DataRoot != root {
		t.Fatalf("restore begin did not publish one stable scoped epoch: %+v, %+v", first, second)
	}
	return destination
}

func ageLinuxRestoreFixtureDraft(t *testing.T, root, ref string) {
	t.Helper()
	path := filepath.Join(root, "data", "mailcli", "drafts", ref+".json")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(payload, &document); err != nil {
		t.Fatal(err)
	}
	document["updated_at"], err = json.Marshal(time.Now().UTC().Add(-8 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	payload, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
}

func restoreFixtureDigest(t *testing.T, path string) [32]byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(data)
}

func restoreFixtureMessageRef(t *testing.T, response envelope, uid uint32) string {
	t.Helper()
	var page mail.MessagePage
	if response.Data.Page == nil || json.Unmarshal(encodedPage(t, response.Data.Page), &page) != nil {
		t.Fatal("missing offline restored messages")
	}
	for _, entry := range page.Messages {
		value, err := mailref.DecodeMessage(entry.Ref)
		if err == nil && value.ExpectedIMAPUID == uid {
			return entry.Ref
		}
	}
	t.Fatalf("missing restored UID %d", uid)
	return ""
}
