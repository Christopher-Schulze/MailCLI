//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

func TestLinuxMirrorMailboxEffectsSurviveProcessAndProjectionFailure(t *testing.T) {
	root, fixture, invoke, refs, sent := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	uid := func(name string, uid int) mirrorFixtureMessage {
		t.Helper()
		for _, entry := range fixture.snapshot(name).messages {
			if entry.uid == uid {
				return entry
			}
		}
		return mirrorFixtureMessage{}
	}
	set := func(edit func(*mirrorFixtureMutations)) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		edit(fixture.mutations)
	}
	counts := func() (int, int, int) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		state := fixture.mutations
		return state.copyCount, state.storeCount, state.expungeCount
	}
	checkError := func(response envelope, code string) {
		t.Helper()
		if response.OK || response.Error == nil || response.Error.Code != code {
			t.Fatalf("wanted %s, got %+v", code, response.Error)
		}
	}

	mark := []string{"messages", "mark", refs[1], "--read", "true"}
	first := invoke(0, nil, mark...).Data.MessageState
	repeated := invoke(0, nil, mark...).Data.MessageState
	if first == nil || repeated == nil || first.ServerTruth == nil || repeated.ServerTruth == nil ||
		!first.Read || !repeated.Read || first.ServerTruth.OperationID != repeated.ServerTruth.OperationID ||
		repeated.ServerTruth.Outcome != mail.ServerMutationOutcomeObserved || !uid("INBOX", 1).seen {
		t.Fatalf("mark did not observe and reuse the existing flag: %+v / %+v", first, repeated)
	}
	if _, stores, _ := counts(); stores != 1 {
		t.Fatalf("mark repeated STORE %d times", stores)
	}
	set(func(state *mirrorFixtureMutations) { state.restrict = true })
	checkError(invoke(1, nil, "messages", "mark", refs[2], "--flagged", "true"), "imap_flags_unsupported")
	set(func(state *mirrorFixtureMutations) { state.restrict = false })
	fixture.mu.Lock()
	fixture.boxes["INBOX"].validity++
	fixture.mu.Unlock()
	checkError(invoke(1, nil, "messages", "mark", refs[2], "--flagged", "true"), "mailbox_uidvalidity_changed")
	fixture.mu.Lock()
	fixture.boxes["INBOX"].validity--
	fixture.mu.Unlock()
	if _, stores, _ := counts(); stores != 1 {
		t.Fatalf("permission or generation failure dispatched STORE: %d", stores)
	}

	copyArgs := []string{"messages", "copy", refs[2], "--mailbox", sent}
	copyProof := invoke(0, nil, copyArgs...).Data.MessageState
	if copyProof == nil || copyProof.ServerTruth == nil || copyProof.ServerTruth.DestinationUID != 3 ||
		copyProof.ServerTruth.DestinationUIDValidity != 26 || uid("Sent", 3).source != uid("INBOX", 2).source {
		t.Fatalf("copy did not retain its verified destination UID: %+v", copyProof)
	}
	copiedEnvelope, effectOutput := captureLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, filepath.Join(root, "mirror-ca.pem"),
		nil, nil, 0, time.Minute, nil, "messages", "effect", "--account", account, "--operation-id", copyProof.ServerTruth.OperationID, "--json")
	manifest, outputs := fixtureOutputContracts(t)
	validateCommandFixture(t, effectOutput, manifest, outputs)
	copied := copiedEnvelope.Data.MailboxEffect
	if copied == nil || copied.Phase != "settled" || copied.Certainty != mail.EffectComplete || copied.SourceRef != refs[2] {
		t.Fatalf("completed copy lost its independently bound source or journal evidence: %+v", copied)
	}
	destinationRef, err := mailref.DecodeMessage(copied.TargetRef)
	if err != nil || destinationRef.ExpectedIMAPUID != 3 || destinationRef.ExpectedIMAPUIDValidity != 26 ||
		!slices.Equal(destinationRef.MailboxPath, []string{"Sent"}) {
		t.Fatalf("COPYUID did not resolve the exact destination reference: %+v, %v", destinationRef, err)
	}
	invoke(0, nil, copyArgs...)
	set(func(state *mirrorFixtureMutations) { state.discardReply = true })
	lostArgs := []string{"messages", "copy", refs[3], "--mailbox", sent}
	lost := invoke(1, nil, lostArgs...)
	checkError(lost, "imap_copy_outcome_unknown")
	restarted := invoke(1, nil, lostArgs...)
	checkError(restarted, "imap_copy_outcome_unknown")
	if lost.Data.MessageState == nil || restarted.Data.MessageState == nil ||
		lost.Data.MessageState.ServerTruth == nil || restarted.Data.MessageState.ServerTruth == nil ||
		lost.Data.MessageState.ServerTruth.OperationID != restarted.Data.MessageState.ServerTruth.OperationID {
		t.Fatal("the restarted process lost the pending COPY identity")
	}
	if copies, _, _ := counts(); copies != 2 || uid("Sent", 4).source != uid("INBOX", 3).source {
		t.Fatalf("COPY response loss replayed the command or lost the fixture copy: %d", copies)
	}
	lostOperation := lost.Data.MessageState.ServerTruth.OperationID
	if lost.Error.Guidance == nil || lost.Error.Guidance.ReplayAllowed ||
		lost.Error.Guidance.Recovery.Command != "messages.effect" ||
		!slices.Equal(lost.Error.Guidance.Recovery.Args, []string{"--account", account, "--operation-id", lostOperation, "--json"}) {
		t.Fatalf("uncertain copy did not route to its exact inspect action: %+v", lost.Error.Guidance)
	}
	fixture.mu.Lock()
	beforeInspection := fixture.connections
	fixture.mu.Unlock()
	lostInspect := []string{"messages", "effect", "--account", account, "--operation-id", lostOperation}
	inspected := invoke(0, nil, lostInspect...).Data.MailboxEffect
	observed := invoke(0, nil, append(slices.Clone(lostInspect), "--observe")...).Data.MailboxEffect
	fixture.mu.Lock()
	afterInspection := fixture.connections
	fixture.mu.Unlock()
	if inspected == nil || observed == nil || inspected.Certainty != mail.EffectUnknown || observed.Certainty != mail.EffectUnknown ||
		inspected.TargetRef != "" || observed.TargetRef != "" || observed.Observation != "unresolved" || beforeInspection != afterInspection {
		t.Fatalf("missing COPYUID produced a fabricated reference or opened a provider connection: %+v / %+v", inspected, observed)
	}

	fixture.mu.Lock()
	fixture.boxes["SentArchive"] = fixture.boxes["Sent"]
	delete(fixture.boxes, "Sent")
	fixture.mutations.sentName = "SentArchive"
	fixture.mu.Unlock()
	checkError(invoke(1, nil, "messages", "move", refs[4], "--mailbox", sent), "mailbox_catalog_incomplete")
	if copies, _, _ := counts(); copies != 2 || uid("INBOX", 4).uid == 0 {
		t.Fatal("a renamed destination received a mutation through its previous reference")
	}
	fixture.mu.Lock()
	fixture.boxes["Sent"] = fixture.boxes["SentArchive"]
	delete(fixture.boxes, "SentArchive")
	fixture.mutations.sentName = ""
	fixture.mu.Unlock()
	set(func(state *mirrorFixtureMutations) { state.nativeMove = true })
	moved := invoke(0, nil, "messages", "move", refs[4], "--mailbox", sent).Data.MessageState
	if moved == nil || moved.ServerTruth == nil || moved.ServerTruth.DestinationUID != 5 ||
		uid("INBOX", 4).uid != 0 || uid("Sent", 5).uid != 5 {
		t.Fatalf("native MOVE did not prove both memberships: %+v", moved)
	}
	movedRef, err := mailref.DecodeMessage(moved.Ref)
	if err != nil || movedRef.ExpectedIMAPUID != 5 || movedRef.ExpectedIMAPUIDValidity != 26 ||
		!slices.Equal(movedRef.MailboxPath, []string{"Sent"}) {
		t.Fatalf("successful MOVE returned its retired source ref: %+v, %v", movedRef, err)
	}
	set(func(state *mirrorFixtureMutations) {
		state.nativeMove = false
		state.duplicate = true
	})
	deleteArgs := []string{"messages", "delete", refs[5]}
	checkError(invoke(1, nil, deleteArgs...), "confirmation_required")
	deleteArgs = append(deleteArgs, "--confirm")
	checkError(invoke(1, nil, deleteArgs...), "mailbox_catalog_incomplete")
	set(func(state *mirrorFixtureMutations) { state.duplicate = false })
	partial := invoke(1, nil, deleteArgs...)
	checkError(partial, "imap_move_outcome_unknown")
	if partial.Data.DeleteResult == nil || partial.Data.DeleteResult.Deleted || partial.Data.DeleteResult.ServerTruth == nil ||
		partial.Data.DeleteResult.ServerTruth.ExpungeBranch != "deferred" ||
		partial.Data.DeleteResult.ServerTruth.ForeignDeletedCount != 1 ||
		!slices.Contains(uid("INBOX", 5).flags, `\Deleted`) || !slices.Contains(uid("INBOX", 6).flags, `\Deleted`) ||
		uid("Trash", 1).source != uid("INBOX", 5).source {
		t.Fatalf("unspecific expunge or missing deferred proof: %+v", partial.Data.DeleteResult)
	}
	checkError(invoke(1, nil, deleteArgs...), "imap_move_outcome_unknown")
	if copies, stores, expunges := counts(); copies != 4 || stores != 2 || expunges != 1 {
		t.Fatalf("restarted Trash replayed a phase: copies %d, stores %d, expunges %d", copies, stores, expunges)
	}

	set(func(state *mirrorFixtureMutations) { state.noCopyUID = true })
	noMapping := invoke(1, nil, "messages", "move", refs[7], "--mailbox", sent)
	checkError(noMapping, "imap_move_outcome_unknown")
	if noMapping.Data.MessageState == nil || noMapping.Data.MessageState.ServerTruth == nil ||
		!slices.Contains(noMapping.Data.MessageState.ServerTruth.CompletedEffects, "copy") ||
		uid("INBOX", 7).uid == 0 || slices.Contains(uid("INBOX", 7).flags, `\Deleted`) {
		t.Fatalf("unmapped COPY fell through to a destructive phase: %+v", noMapping.Data.MessageState)
	}

	local, err := sql.Open("sqlite3", filepath.Join(root, "data", "mailcli", "mirror", "mail.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := local.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := local.ExecContext(t.Context(), `CREATE TRIGGER fixture_reject_flag_projection BEFORE UPDATE ON mirror_memberships
WHEN OLD.uid = 8 BEGIN SELECT RAISE(ABORT, 'fixture rejects local projection'); END`); err != nil {
		t.Fatal(err)
	}
	pending := []string{"messages", "mark", refs[8], "--read", "true"}
	failedProjection := invoke(1, nil, pending...)
	checkError(failedProjection, "imap_flags_outcome_unknown")
	if failedProjection.Data.MessageState == nil || failedProjection.Data.MessageState.ServerTruth == nil {
		t.Fatal("failed projection omitted the independent server effect evidence")
	}
	if !uid("INBOX", 8).seen {
		t.Fatal("controlled DB failure happened before the verified server effect")
	}
	var storedPhase, storedCertainty string
	if err := local.QueryRowContext(t.Context(), `SELECT phase, certainty FROM mirror_effects
WHERE json_extract(CAST(evidence AS TEXT), '$.Intent.Source.UID') = 8`).Scan(&storedPhase, &storedCertainty); err != nil ||
		storedPhase != "observed" || storedCertainty != "complete" {
		t.Fatalf("server result did not survive the rejected projection: %s/%s, %v", storedPhase, storedCertainty, err)
	}
	if _, err := local.ExecContext(t.Context(), "DROP TRIGGER fixture_reject_flag_projection"); err != nil {
		t.Fatal(err)
	}
	credentialDirectory := os.Getenv("CREDENTIALS_DIRECTORY")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	effect := failedProjection.Data.MessageState.ServerTruth.OperationID
	recovered := invoke(0, nil, "messages", "effect", "--account", account, "--operation-id", effect, "--observe").Data.MailboxEffect
	offline := invoke(0, nil, "messages", "state", refs[8], "--offline").Data.State
	t.Setenv("CREDENTIALS_DIRECTORY", credentialDirectory)
	if recovered == nil || recovered.Certainty != mail.EffectComplete || recovered.Phase != "settled" || recovered.Observation != "projected" ||
		offline == nil || !offline.LocalIndexFlags.Read || recovered.ServerTruth == nil || recovered.ServerTruth.Outcome != mail.ServerMutationOutcomeCompleted {
		t.Fatalf("restart did not recover locally with credentials unavailable: %+v", recovered)
	}
	if copies, stores, expunges := counts(); copies != 5 || stores != 3 || expunges != 1 {
		t.Fatalf("local reconciliation repeated an IMAP effect: %d/%d/%d", copies, stores, expunges)
	}

	set(func(state *mirrorFixtureMutations) {
		state.condstore = true
		state.conflict = true
	})
	conditional := []string{"messages", "mark", refs[7], "--flagged", "true"}
	rejected := invoke(1, nil, conditional...)
	checkError(rejected, "imap_mutation_failed")
	if rejected.Data.MessageState == nil || rejected.Data.MessageState.ServerTruth == nil ||
		rejected.Data.MessageState.ServerTruth.Outcome != mail.ServerMutationOutcomeRejected ||
		!slices.Contains(uid("INBOX", 7).flags, "$External") || slices.Contains(uid("INBOX", 7).flags, `\Flagged`) {
		t.Fatalf("conditional rejection failed to preserve the competing flag: %+v", rejected.Data.MessageState)
	}
	conflict := invoke(0, nil, "messages", "effect", "--account", account, "--operation-id", rejected.Data.MessageState.ServerTruth.OperationID).Data.MailboxEffect
	if conflict == nil || conflict.Certainty != mail.EffectNone || conflict.CauseCode != "imap_mutation_failed" ||
		conflict.ServerTruth == nil || conflict.ServerTruth.Outcome != mail.ServerMutationOutcomeRejected {
		t.Fatalf("conditional conflict lost its typed journal outcome: %+v", conflict)
	}
	invoke(0, nil, conditional...)
	if !slices.Contains(uid("INBOX", 7).flags, "$External") || !slices.Contains(uid("INBOX", 7).flags, `\Flagged`) {
		t.Fatal("conditional re-observation did not preserve unrelated flags")
	}
}

func TestLinuxMirrorEffectObservationPreservesNewerConflictingFlags(t *testing.T) {
	root, fixture, run, refs, _ := linuxMutationFixture(t)
	account := linuxFixtureAccountRef(t, refs[1])
	database, err := sql.Open("sqlite3", filepath.Join(root, "data", "mailcli", "mirror", "mail.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := database.ExecContext(t.Context(), `CREATE TRIGGER reject_effect_projection BEFORE UPDATE ON mirror_memberships
WHEN OLD.uid = 8 BEGIN SELECT RAISE(ABORT, 'fixture rejects old projection'); END`); err != nil {
		t.Fatal(err)
	}
	failed := run(1, nil, "messages", "mark", refs[8], "--read", "true")
	check := failed.Data.MessageState
	if check == nil || check.ServerTruth == nil || check.ServerTruth.Outcome != mail.ServerMutationOutcomeCompleted {
		t.Fatalf("fixture did not establish a completed server effect: %+v", failed)
	}
	message, err := mailref.DecodeMessage(refs[8])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), "DROP TRIGGER reject_effect_projection"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE mirror_memberships SET observed_revision = observed_revision + 1
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?`,
		message.AccountID, message.ExpectedStoreMailboxID, message.ExpectedIMAPUIDValidity, message.ExpectedIMAPUID); err != nil {
		t.Fatal(err)
	}
	setSeen := func(seen bool) {
		fixture.mu.Lock()
		defer fixture.mu.Unlock()
		box := fixture.boxes["INBOX"]
		for index := range box.messages {
			if box.messages[index].uid == 8 {
				box.messages[index].seen = seen
				return
			}
		}
		t.Fatal("missing fixture membership")
	}
	setSeen(false)
	observe := []string{"messages", "effect", "--account", account, "--operation-id", check.ServerTruth.OperationID, "--observe"}
	conflict := run(0, nil, observe...).Data.MailboxEffect
	if conflict == nil || conflict.Phase != "observed" || conflict.Certainty != mail.EffectComplete ||
		conflict.Observation != "conflict" || conflict.ObservationCode != "imap_flags_mismatch" {
		t.Fatalf("a zero-row projection masked the newer conflicting flags: %+v", conflict)
	}
	setSeen(true)
	verified := run(0, nil, observe...).Data.MailboxEffect
	fixture.mu.Lock()
	remoteStores := fixture.mutations.storeCount
	fixture.mu.Unlock()
	if verified == nil || verified.Phase != "settled" || verified.Observation != "verified" || remoteStores != 1 {
		t.Fatalf("fresh observation did not repair the stale projection without a second STORE: %+v, stores=%d", verified, remoteStores)
	}
}

func TestLinuxMirrorMutationBatchUsesExactUIDsAndConfirmation(t *testing.T) {
	root, fixture, invoke, refs, sent := linuxMutationFixture(t)
	stale, err := mailref.DecodeMessage(refs[8])
	if err != nil {
		t.Fatal(err)
	}
	stale.ExpectedIMAPUIDValidity++
	staleRef, err := mailref.EncodeMessage(stale)
	if err != nil {
		t.Fatal(err)
	}
	read := mail.BatchRequest{Operation: "read", Items: []mail.BatchItem{
		{ID: "body", Ref: refs[8]}, {ID: "stale", Ref: staleRef}, {ID: "other", Ref: refs[1]},
	}}
	assertLinuxMirrorReadBatch(t, invoke, read, "body", "other")
	attachments := invoke(0, nil, "attachments", "list", refs[8], "--offline").Data.Attachments
	if attachments == nil || len(*attachments) != 1 {
		t.Fatal("the synchronized fixture did not expose its attachment")
	}
	firstPath, lastPath := filepath.Join(root, "first.txt"), filepath.Join(root, "last.txt")
	attachment := (*attachments)[0].ID
	saves := mail.BatchRequest{Operation: "attachment_save", Items: []mail.BatchItem{
		{ID: "first", Ref: refs[8], AttachmentID: attachment, OutputPath: firstPath},
		{ID: "stale", Ref: staleRef, AttachmentID: attachment, OutputPath: filepath.Join(root, "stale.txt")},
		{ID: "last", Ref: refs[8], AttachmentID: attachment, OutputPath: lastPath},
	}}
	assertLinuxMirrorReadBatch(t, invoke, saves, "first", "last")
	for _, name := range []string{firstPath, lastPath} {
		data, err := os.ReadFile(name)
		if err != nil || string(data) != "fixture attachment" {
			t.Fatalf("batch exported unexpected bytes from the local mirror: %q, %v", data, err)
		}
	}
	trueValue := true
	for _, test := range []struct {
		operation string
		first     mail.BatchItem
		last      mail.BatchItem
		confirm   bool
	}{
		{"mark", mail.BatchItem{Ref: refs[1], Flagged: &trueValue}, mail.BatchItem{Ref: refs[2], Flagged: &trueValue}, false},
		{"copy", mail.BatchItem{Ref: refs[1], Mailbox: sent}, mail.BatchItem{Ref: refs[2], Mailbox: sent}, false},
		{"move", mail.BatchItem{Ref: refs[3], Mailbox: sent}, mail.BatchItem{Ref: refs[4], Mailbox: sent}, false},
		{"delete", mail.BatchItem{Ref: refs[5]}, mail.BatchItem{Ref: refs[6]}, true},
	} {
		fixture.mu.Lock()
		fixture.mutations.nativeMove = test.operation == "move"
		fixture.mutations.uidExpunge = test.confirm
		before := fixture.connections
		fixture.mu.Unlock()
		first, middle, last := test.first, test.first, test.last
		first.ID, middle.ID, last.ID, middle.Ref = "first", "stale", "last", staleRef
		request := mail.BatchRequest{Operation: test.operation, Items: []mail.BatchItem{first, middle, last}}
		input, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		args := []string{"batch", "--input", "-"}
		refused, refusalExit := append(slices.Clone(args), "--confirm"), 2
		if test.confirm {
			refused, refusalExit = args, 1
			args = append(args, "--confirm")
		}
		confirmation := invoke(refusalExit, input, refused...)
		if confirmation.Error == nil || confirmation.Data.BatchResult != nil {
			t.Fatalf("%s confirmation did not fail before execution: %+v", test.operation, confirmation)
		}
		result := invoke(1, input, args...)
		batch := result.Data.BatchResult
		if result.Error == nil || result.Error.Code != "batch_partial" || batch == nil || len(batch.Items) != 3 ||
			batch.Items[0].ID != "first" || batch.Items[1].ID != "stale" || batch.Items[2].ID != "last" ||
			batch.Items[0].State != mail.BatchItemCompleted || batch.Items[1].State != mail.BatchItemFailed ||
			batch.Items[2].State != mail.BatchItemCompleted || batch.Items[1].Error == nil || batch.Items[1].Error.Code != "stale_reference" {
			t.Fatalf("%s batch did not preserve mixed UID outcomes in input order: %+v, %+v", test.operation, batch, result.Error)
		}
		fixture.mu.Lock()
		connections := fixture.connections - before
		fixture.mu.Unlock()
		if connections != 1 {
			t.Fatalf("%s batch made %d authenticated connections for two compatible effects", test.operation, connections)
		}
	}
}

func assertLinuxMirrorReadBatch(t *testing.T, invoke func(int, []byte, ...string) envelope, request mail.BatchRequest, first, last string) {
	t.Helper()
	payload, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	result := invoke(1, payload, "batch", "--input", "-", "--offline")
	batch := result.Data.BatchResult
	if result.Error == nil || result.Error.Code != "batch_partial" || batch == nil || len(batch.Items) != 3 ||
		batch.Items[0].ID != first || batch.Items[1].ID != "stale" || batch.Items[2].ID != last ||
		batch.Items[0].State != mail.BatchItemCompleted || batch.Items[1].State != mail.BatchItemFailed ||
		batch.Items[2].State != mail.BatchItemCompleted || batch.Items[1].Error == nil || batch.Items[1].Error.Code != "stale_reference" {
		t.Fatalf("%s batch did not preserve ordered offline results: %+v, %+v", request.Operation, batch, result.Error)
	}
}

func TestLinuxMirrorMutationsSerializeWithSyncAcrossProcesses(t *testing.T) {
	root, fixture, invoke, refs, sent := linuxMutationFixture(t)
	otherFixture, port, ca := newLinuxMirrorFixture(t, t.TempDir(), false)
	otherFixture.mu.Lock()
	otherFixture.mutations = &mirrorFixtureMutations{}
	otherInbox := otherFixture.boxes["INBOX"]
	otherInbox.messages, otherInbox.next = otherInbox.messages[:1], 2
	otherFixture.boxes["Trash"] = &mirrorFixtureBox{validity: 88, next: 1}
	otherFixture.mu.Unlock()
	otherPublic, otherPrivate, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	otherCredential := "fixture-vault-identity-secondary"
	if err := os.WriteFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), otherCredential), []byte(otherPrivate+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherAccount := setupLinuxMutationAccount(t, root, ca, port, otherPublic, otherPrivate, otherCredential, "other@example.invalid")
	otherInvoke := func(args ...string) envelope {
		t.Helper()
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, nil, 0, time.Minute, nil, append(slices.Clone(args), "--json")...)
	}
	otherInvoke("sync", "--account", otherAccount)
	list := otherInvoke("messages", "list", "--offline", "--account", otherAccount, "--mailbox", "inbox")
	var secondPage mail.MessagePage
	if list.Data.Page == nil || json.Unmarshal(encodedPage(t, list.Data.Page), &secondPage) != nil || len(secondPage.Messages) != 1 {
		t.Fatal("secondary account did not synchronize its independent identity")
	}
	value, err := mailref.DecodeMessage(refs[1])
	if err != nil {
		t.Fatal(err)
	}
	account, err := mailref.EncodeAccount(value.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	pause := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
	fixture.mu.Lock()
	fixture.mutations.pause = pause
	fixture.mu.Unlock()
	var release sync.Once
	defer release.Do(func() { close(pause.release) })
	copyResult := make(chan envelope, 1)
	go func() {
		defer close(copyResult)
		copyResult <- invoke(0, nil, "messages", "copy", refs[1], "--mailbox", sent)
	}()
	select {
	case <-pause.ready:
	case <-time.After(8 * time.Second):
		t.Fatal("the first CLI process did not reach the server effect barrier")
	}
	markResult := make(chan envelope, 1)
	go func() {
		defer close(markResult)
		markResult <- invoke(1, nil, "messages", "mark", refs[1], "--read", "true")
	}()
	independent := otherInvoke("messages", "mark", secondPage.Messages[0].Ref, "--read", "true")
	if !independent.OK || independent.Data.MessageState == nil || !independent.Data.MessageState.Read ||
		!otherFixture.snapshot("INBOX").messages[0].seen {
		t.Fatal("an independent account could not progress while the other account held its lock")
	}
	syncResult := invoke(1, nil, "sync", "--account", account)
	mark := <-markResult
	if syncResult.Error == nil || syncResult.Error.Code != "imap_account_busy" ||
		mark.Error == nil || mark.Error.Code != "imap_account_busy" || mark.Error.Guidance == nil ||
		mark.Error.Guidance.EffectCertainty != mail.EffectNone {
		t.Fatalf("a waiting process bypassed the active account owner: %+v / %+v", syncResult.Error, mark.Error)
	}
	release.Do(func() { close(pause.release) })
	if result := <-copyResult; !result.OK {
		t.Fatal("the active operation did not finish")
	}
	fixture.mu.Lock()
	copies, stores := fixture.mutations.copyCount, fixture.mutations.storeCount
	fixture.mu.Unlock()
	if copies != 1 || stores != 0 {
		t.Fatalf("a canceled waiter dispatched an effect: %d copies, %d stores", copies, stores)
	}
	invoke(0, nil, "sync", "--account", account)
	listed := invoke(0, nil, "messages", "list", "--offline", "--mailbox", sent)
	var page mail.MessagePage
	if listed.Data.Page == nil || json.Unmarshal(encodedPage(t, listed.Data.Page), &page) != nil || len(page.Messages) != 3 ||
		len(fixture.snapshot("Sent").messages) != 3 {
		t.Fatal("the post-effect sync and independent server state disagree")
	}
}

func linuxMutationFixture(t *testing.T) (string, *linuxMirrorFixture, func(int, []byte, ...string) envelope, map[uint32]string, string) {
	t.Helper()
	root := t.TempDir()
	fixture, port, ca := newLinuxMirrorFixture(t, root, false)
	fixture.mu.Lock()
	fixture.mutations = &mirrorFixtureMutations{}
	inbox := fixture.boxes["INBOX"]
	inbox.messages, inbox.next = inbox.messages[:8], 9
	inbox.messages[5].flags = []string{`\Deleted`}
	inbox.messages[7].header = "From: sender@example.invalid\r\nSubject: fixture attachment\r\nMessage-ID: <fixture-attachment@example.invalid>\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=fixture\r\n\r\n"
	inbox.messages[7].source = inbox.messages[7].header + "--fixture\r\nContent-Type: text/plain\r\n\r\nmessage\r\n" +
		"--fixture\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=fixture.txt\r\n\r\nfixture attachment\r\n--fixture--\r\n"
	fixture.boxes["Trash"] = &mirrorFixtureBox{validity: 88, next: 1}
	fixture.mu.Unlock()
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "supervisor")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "fixture-vault-identity"), []byte(private+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", directory)
	account := setupLinuxMutationAccount(t, root, ca, port, public, private, "fixture-vault-identity", "reader@example.invalid")
	invoke := func(exit int, input []byte, args ...string) envelope {
		t.Helper()
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, input, nil, exit, time.Minute, nil, append(slices.Clone(args), "--json")...)
	}
	invoke(0, nil, "sync", "--account", account)
	list := invoke(0, nil, "messages", "list", "--offline")
	var page mail.MessagePage
	if list.Data.Page == nil || json.Unmarshal(encodedPage(t, list.Data.Page), &page) != nil {
		t.Fatal("missing fixture message references")
	}
	refs := make(map[uint32]string, 8)
	for _, row := range page.Messages {
		ref, err := mailref.DecodeMessage(row.Ref)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Equal(ref.MailboxPath, []string{"INBOX"}) {
			refs[ref.ExpectedIMAPUID] = row.Ref
		}
	}
	if len(refs) != 8 {
		t.Fatalf("expected eight bound source references, got %d", len(refs))
	}
	identity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := mailref.EncodeMailbox(identity.AccountID, []string{"Sent"})
	if err != nil {
		t.Fatal(err)
	}
	return root, fixture, invoke, refs, sent
}

func setupLinuxMutationAccount(t *testing.T, root, ca string, port int, public, private, credential, sender string) string {
	t.Helper()
	configuration, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: sender,
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}})
	if err != nil {
		t.Fatal(err)
	}
	setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, configuration, []string{mirrorFixturePassword, private}, 0, time.Minute, nil,
		"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", public,
		"--vault-credential", credential, "--credential-fd", "3", "--unlock-fd", "4", "--json")
	if setup.Data.AccountChange == nil {
		t.Fatal("missing fixture account")
	}
	return setup.Data.AccountChange.Ref
}
