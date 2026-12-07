package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPruneSweepsOrphanSendClaimAndSpool(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	spoolPath := filepath.Join(root, draft.Ref+".send-spool")
	if err := os.WriteFile(spoolPath, []byte("orphaned mime bytes"), 0o600); err != nil {
		t.Fatalf("write spool error = %v", err)
	}
	// Simulate discard dying after the draft JSON removal but before claim cleanup.
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("remove draft error = %v", err)
	}
	result, err := service.PruneDraftsContext(context.Background(),
		PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true},
	)
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if len(result.SweptArtifacts) != 1 || result.SweptArtifacts[0] != draft.Ref {
		t.Fatalf("SweptArtifacts = %v, want [%s]", result.SweptArtifacts, draft.Ref)
	}
	for _, suffix := range []string{".send-claim", ".send-spool", ".lock"} {
		if _, err := os.Lstat(filepath.Join(root, draft.Ref+suffix)); !os.IsNotExist(err) {
			t.Fatalf("orphan %s still present: %v", draft.Ref+suffix, err)
		}
	}
}

func writePreparedHandoffClaimFixture(t *testing.T, root string, ref string, attemptID string, snapshots []HandoffSnapshot) HandoffAttempt {
	t.Helper()
	if snapshots == nil {
		snapshots = []HandoffSnapshot{}
	}
	now := time.Now().UTC()
	attempt := HandoffAttempt{
		ID: attemptID, DraftRef: ref, StartedAt: now, UpdatedAt: now,
		Outcome: HandoffOutcomePrepared, Snapshots: snapshots,
		SnapshotsRetained: len(snapshots) > 0,
	}
	payload, err := encodeHandoffAttempt(ref, attempt)
	if err != nil {
		t.Fatalf("encode prepared handoff fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, ref+handoffClaimSuffix), payload, 0o600); err != nil {
		t.Fatalf("write prepared handoff fixture: %v", err)
	}
	return attempt
}

func TestPrunePreservesAmbiguousOrphanHandoffArtifacts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	snapshotFile := filepath.Join(
		root, draft.Ref+handoffSnapshotSuffix, "handoff_123456789012345678901234", "0", "staged.eml",
	)
	if err := os.MkdirAll(filepath.Dir(snapshotFile), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(snapshotFile, []byte("staged"), 0o600); err != nil {
		t.Fatalf("write snapshot error = %v", err)
	}
	claimPath := filepath.Join(root, draft.Ref+handoffClaimSuffix)
	if err := os.WriteFile(claimPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write handoff claim error = %v", err)
	}
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("remove draft error = %v", err)
	}
	claimBefore, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshotBefore, err := os.ReadFile(snapshotFile)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.PruneDraftsContext(context.Background(),
		PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true},
	)
	if err == nil || len(result.Failed) != 1 || result.Failed[0].Ref != draft.Ref || len(result.SweptArtifacts) != 0 {
		t.Fatalf("PruneDrafts() = %+v, %v; want ambiguous evidence preserved", result, err)
	}
	if claimAfter, err := os.ReadFile(claimPath); err != nil || string(claimAfter) != string(claimBefore) {
		t.Fatalf("ambiguous claim changed: %q, %v", claimAfter, err)
	}
	if snapshotAfter, err := os.ReadFile(snapshotFile); err != nil || string(snapshotAfter) != string(snapshotBefore) {
		t.Fatalf("ambiguous snapshot changed: %q, %v", snapshotAfter, err)
	}
}

func TestPruneKeepsArtifactsWhileDraftExists(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	result, err := service.PruneDraftsContext(context.Background(),
		PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true},
	)
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if len(result.SweptArtifacts) != 0 || len(result.Failed) != 0 {
		t.Fatalf("live-draft artifacts touched: %+v", result)
	}
	if _, err := os.Lstat(filepath.Join(root, draft.Ref+".send-claim")); err != nil {
		t.Fatalf("send claim removed while draft exists: %v", err)
	}
}

func TestPruneDryRunListsOrphanArtifactsWithoutRemoving(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("remove draft error = %v", err)
	}
	result, err := service.PruneDraftsContext(context.Background(),
		PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour},
	)
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if !result.DryRun || len(result.OrphanArtifacts) != 1 || result.OrphanArtifacts[0] != draft.Ref {
		t.Fatalf("OrphanArtifacts = %v, want [%s]", result.OrphanArtifacts, draft.Ref)
	}
	if _, err := os.Lstat(filepath.Join(root, draft.Ref+".send-claim")); err != nil {
		t.Fatalf("dry-run removed orphan claim: %v", err)
	}
}

func TestPruneSkipsOrphanArtifactsWhileLocked(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("remove draft error = %v", err)
	}
	lockContext, cancel := draftLockContext(context.Background())
	defer cancel()
	lease, err := acquireDraftLease(lockContext, root, draft.Ref)
	if err != nil {
		t.Fatalf("acquireDraftLease() error = %v", err)
	}
	defer func() {
		if err := lease.release(); err != nil {
			t.Fatalf("release() error = %v", err)
		}
	}()
	result, err := service.PruneDraftsContext(context.Background(),
		PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true},
	)
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	for _, ref := range result.SweptArtifacts {
		if strings.EqualFold(ref, draft.Ref) {
			t.Fatalf("locked orphan ref was swept: %+v", result)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, draft.Ref+".send-claim")); err != nil {
		t.Fatalf("claim removed while lock held: %v", err)
	}
}

func TestPruneSweepsPreparedOrphanHandoffAttempt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	attachment := filepath.Join(t.TempDir(), "attachment.txt")
	if err := os.WriteFile(attachment, []byte("staged attachment"), 0o600); err != nil {
		t.Fatal(err)
	}
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "ada@example.com"}}, Body: "Body", Attachments: []string{attachment},
	}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.BeginDraftHandoffContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	prepared := session.Preparation()
	if err := session.lease.release(); err != nil {
		t.Fatal(err)
	}
	session.closed = true
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatal(err)
	}
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: true})
	if err != nil || len(result.SweptArtifacts) != 1 || result.SweptArtifacts[0] != draft.Ref {
		t.Fatalf("prepared orphan prune = %+v, %v", result, err)
	}
	for _, path := range []string{
		filepath.Join(root, draft.Ref+handoffClaimSuffix),
		filepath.Join(root, draft.Ref+handoffSnapshotSuffix),
		filepath.Join(root, draft.Ref+".lock"),
		prepared.AttachmentPaths[0],
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("prepared orphan path remains %q: %v", path, err)
		}
	}
}

func TestPrunePreservesDispatchedOrphanHandoffAttempt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	attachment := filepath.Join(t.TempDir(), "attachment.txt")
	if err := os.WriteFile(attachment, []byte("retained attachment"), 0o600); err != nil {
		t.Fatal(err)
	}
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "ada@example.com"}}, Body: "Body", Attachments: []string{attachment},
	}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.BeginDraftHandoffContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.MarkDispatched(context.Background()); err != nil {
		t.Fatal(err)
	}
	prepared := session.Preparation()
	stagedPath := prepared.AttachmentPaths[0]
	stagedBefore, err := os.ReadFile(stagedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.lease.release(); err != nil {
		t.Fatal(err)
	}
	session.closed = true
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatal(err)
	}
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: true})
	if err == nil || len(result.Failed) != 1 || result.Failed[0].Ref != draft.Ref || len(result.SweptArtifacts) != 0 {
		t.Fatalf("dispatched orphan prune = %+v, %v; want retained evidence", result, err)
	}
	if stagedAfter, err := os.ReadFile(stagedPath); err != nil || string(stagedAfter) != string(stagedBefore) {
		t.Fatalf("dispatched snapshot changed: %q, %v", stagedAfter, err)
	}
	if _, err := os.Stat(filepath.Join(root, draft.Ref+handoffClaimSuffix)); err != nil {
		t.Fatalf("dispatched claim was removed: %v", err)
	}
}

func TestPruneFindsAndRemovesOrphanDraftJSONTemporary(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	ref := "draft_123456789012345678901234"
	validName := "." + ref + ".json.mailcli-0123456789abcdef01234567"
	invalidName := "." + ref + ".json.mailcli-0123456789abcdef0123456g"
	for _, name := range []string{validName, invalidName} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("unpublished draft bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Crash cleanup now requires age as well as exclusive ref ownership.
	ageDraftTemporary(t, filepath.Join(root, validName))
	dryRun, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour})
	if err != nil || !dryRun.DryRun || len(dryRun.OrphanArtifacts) != 1 || dryRun.OrphanArtifacts[0] != ref {
		t.Fatalf("orphan temporary dry run = %+v, %v", dryRun, err)
	}
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: true})
	if err != nil || len(result.SweptArtifacts) != 1 || result.SweptArtifacts[0] != ref {
		t.Fatalf("orphan temporary cleanup = %+v, %v", result, err)
	}
	if _, err := os.Lstat(filepath.Join(root, validName)); !os.IsNotExist(err) {
		t.Fatalf("valid temporary remains: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, invalidName)); err != nil {
		t.Fatalf("unmatched temporary was removed: %v", err)
	}
}

func TestDraftMutationLeavesJSONTemporaryForConfirmedPrune(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	name := "." + draft.Ref + ".json.mailcli-0123456789abcdef01234567"
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte("partial draft update"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDraftTemporary(t, path)
	lease, err := acquireDraftLease(context.Background(), root, draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readDraftForMutation(context.Background(), lease, root, draft.Ref); err != nil {
		t.Fatalf("readDraftForMutation() error = %v", err)
	}
	if err := lease.release(); err != nil {
		t.Fatal(err)
	}
	for _, confirm := range []bool{false, true} {
		if got, err := os.ReadFile(path); err != nil || string(got) != "partial draft update" {
			t.Fatalf("mutation or dry run changed crash temporary: %q, %v", got, err)
		}
		result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: confirm})
		if err != nil || len(result.TemporaryArtifacts) != 1 || result.TemporaryArtifacts[0].Name != name {
			t.Fatalf("prune confirm=%t: %+v, %v", confirm, result, err)
		}
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("confirmed prune retained stale JSON temporary: %v", err)
	}
	if stored, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil || stored.Ref != draft.Ref || stored.Revision != draft.Revision {
		t.Fatalf("temporary recovery changed the stable draft: %+v, %v", stored, err)
	}
}

func TestDraftJSONTemporaryRecoveryPreservesSymlinkAndReplacement(t *testing.T) {
	for _, replacement := range []string{"symlink", "file"} {
		t.Run(replacement, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			service := NewServiceWithDraftRoot(&draftGateway{}, root)
			draft := createSendTestDraft(t, service)
			name := "." + draft.Ref + ".json.mailcli-0123456789abcdef01234567"
			path := filepath.Join(root, name)
			sentinel := filepath.Join(t.TempDir(), "sentinel")
			if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sentinel, []byte("sentinel bytes"), 0o600); err != nil {
				t.Fatal(err)
			}
			lease, err := acquireDraftLease(context.Background(), root, draft.Ref)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := lease.release(); err != nil {
					t.Error(err)
				}
			}()
			if replacement == "symlink" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(sentinel, path); err != nil {
					t.Fatal(err)
				}
				expected, err := lease.storage.lstat(name)
				if err != nil {
					t.Fatal(err)
				}
				entries := []draftPruneDirectoryEntry{{
					name: name, ref: draft.Ref, kind: pruneEntryKnownTemporary, identity: expected,
				}}
				if _, err := removeDraftTemporaryFiles(lease.storage, draft.Ref, entries); err == nil {
					t.Fatal("symlink temporary was removed")
				}
				if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("symlink temporary changed: %v, %v", info, err)
				}
			} else {
				expected, err := lease.storage.lstat(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path, path+".retained"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := removeDraftTemporaryFile(lease.storage, name, expected); err == nil {
					t.Fatal("replacement temporary was removed")
				}
				if payload, err := os.ReadFile(path); err != nil || string(payload) != "replacement" {
					t.Fatalf("replacement changed: %q, %v", payload, err)
				}
			}
			if payload, err := os.ReadFile(sentinel); err != nil || string(payload) != "sentinel bytes" {
				t.Fatalf("sentinel changed: %q, %v", payload, err)
			}
		})
	}
}

func BenchmarkDraftPruneDirectoryScan100K(b *testing.B) {
	const count = 100000
	root := b.TempDir()
	for index := count - 1; index >= 0; index-- {
		name := fmt.Sprintf("unknown-%06d", index)
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o600); err != nil {
			b.Fatalf("write fixture %s: %v", name, err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		inventory, err := collectDraftPruneInventory(context.Background(), root, time.Now(), "")
		if err != nil {
			b.Fatal(err)
		}
		result, err := prepareDraftPruneResult(context.Background(), root, inventory, false)
		if err != nil {
			b.Fatal(err)
		}
		if inventory.entryVisits != count || inventory.classificationVisits != count ||
			len(inventory.entries) != count || inventory.metadataBytes > maximumPruneCandidateMetadataBytes || len(result.Candidates) != 0 {
			b.Fatalf("invalid inventory: visits=%d classified=%d entries=%d metadata=%d candidates=%d", inventory.entryVisits, inventory.classificationVisits, len(inventory.entries), inventory.metadataBytes, len(result.Candidates))
		}
		b.ReportMetric(float64(inventory.entryVisits), "root_entries/op")
		b.ReportMetric(float64(inventory.classificationVisits), "classified_entries/op")
		b.ReportMetric(float64(inventory.metadataBytes), "metadata_bytes/op")
	}
}

type pruneReportTemporaries struct {
	stale   string
	young   string
	unknown string
	unsafe  string
}

type prunePathSnapshot struct {
	identity os.FileInfo
	content  string
	link     string
}

func TestPruneMixedDirectoryReportsAndPreservesArtifacts(t *testing.T) {
	service, refs := createPruneReportDrafts(t)
	temporaries, sentinel := createPruneReportArtifacts(t, service.draftRoot, refs)
	lease, err := acquireDraftLease(context.Background(), service.draftRoot, refs[6])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lease.release(); err != nil {
			t.Error(err)
		}
	})
	entries, err := os.ReadDir(service.draftRoot)
	if err != nil {
		t.Fatal(err)
	}
	for index := 1000 - len(entries) - 1; index >= 0; index-- {
		if err := os.WriteFile(filepath.Join(service.draftRoot, fmt.Sprintf("foreign-%04d", index)), []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshotPrunePaths(t, service.draftRoot)
	inventory, err := collectDraftPruneInventory(context.Background(), service.draftRoot, time.Now().Add(-30*24*time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	assertPruneInventoryPaths(t, inventory, before)
	dryRun, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	assertPruneArtifactReport(t, refs, temporaries, dryRun, true)
	assertPrunePathChanges(t, before, snapshotPrunePaths(t, service.draftRoot), nil)
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true})
	if errorCode(err) != "prune_failed" {
		t.Fatalf("confirmed mixed prune error = %v, want unsafe temporary refusal", err)
	}
	assertPruneArtifactReport(t, refs, temporaries, result, false)
	removed := []string{refs[0] + ".json", refs[0] + ".lock", refs[1] + ".json", refs[1] + ".lock",
		refs[4] + ".send-claim", refs[4] + ".send-spool", refs[4] + ".lock", temporaries.stale,
		refs[7] + ".send-receipt", refs[7] + ".lock", refs[8] + handoffSnapshotSuffix, refs[8] + ".lock", refs[9] + ".lock"}
	assertPrunePathChanges(t, before, snapshotPrunePaths(t, service.draftRoot), removed)
	if content, err := os.ReadFile(sentinel); err != nil || string(content) != "foreign sentinel" {
		t.Fatalf("symlink target changed: %q, %v", content, err)
	}
}

func createPruneReportDrafts(t *testing.T) (*Service, []string) {
	t.Helper()
	service, refs := createDraftListFixture(t, 10, 32)
	for _, index := range []int{0, 1, 3} {
		ageDraftFile(t, service.draftRoot, refs[index], 40)
	}
	for _, index := range []int{3, 4, 6} {
		if _, err := beginSendAttempt(sendAttemptOptions{Root: service.draftRoot, Ref: refs[index]}); err != nil {
			t.Fatal(err)
		}
	}
	for _, index := range []int{4, 6, 7, 8, 9} {
		if err := os.Remove(filepath.Join(service.draftRoot, refs[index]+".json")); err != nil {
			t.Fatal(err)
		}
	}
	completed := time.Now().UTC().Add(-SendReceiptRetention - time.Hour)
	receipt := SendReceipt{DraftRef: refs[7], AttemptID: "send_expired", StartedAt: completed.Add(-time.Minute),
		CompletedAt: completed, ExpiresAt: completed.Add(SendReceiptRetention), Outcome: SendOutcomeSent, Accepted: true}
	if err := persistSendReceipt(context.Background(), service.draftRoot, refs[7], receipt); err != nil {
		t.Fatal(err)
	}
	return service, refs
}

func createPruneReportArtifacts(t *testing.T, root string, refs []string) (pruneReportTemporaries, string) {
	t.Helper()
	names := pruneReportTemporaries{
		stale: "." + refs[5] + ".json.mailcli-000000000000000000000001", young: "." + refs[5] + ".send-spool.mailcli-000000000000000000000002",
		unknown: "." + refs[5] + ".unknown.mailcli-000000000000000000000003", unsafe: "." + refs[9] + ".json.mailcli-000000000000000000000004",
	}
	for _, name := range []string{refs[4] + ".send-spool", names.stale, names.young, names.unknown} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ageDraftTemporary(t, filepath.Join(root, names.stale))
	if err := os.Mkdir(filepath.Join(root, refs[8]+handoffSnapshotSuffix), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	if err := os.WriteFile(sentinel, []byte("foreign sentinel"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(root, names.unsafe)); err != nil {
		t.Fatal(err)
	}
	return names, sentinel
}

func snapshotPrunePaths(t *testing.T, root string) map[string]prunePathSnapshot {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	paths := make(map[string]prunePathSnapshot, len(entries))
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		identity, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := prunePathSnapshot{identity: identity}
		if identity.Mode().IsRegular() {
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.content = string(content)
		} else if identity.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				t.Fatal(err)
			}
			snapshot.link = link
		}
		paths[entry.Name()] = snapshot
	}
	return paths
}

func assertPruneInventoryPaths(t *testing.T, inventory *draftPruneInventory, paths map[string]prunePathSnapshot) {
	t.Helper()
	if len(paths) != 1000 || len(inventory.entries) != len(paths) {
		t.Fatalf("actual inventory entries = %d, directory paths = %d, want 1000 each", len(inventory.entries), len(paths))
	}
	seen := make(map[string]bool, len(paths))
	for _, entry := range inventory.entries {
		if _, exists := paths[entry.name]; !exists || seen[entry.name] {
			t.Fatalf("inventory returned missing or duplicate path %q", entry.name)
		}
		seen[entry.name] = true
	}
}

func assertPrunePathChanges(t *testing.T, before, after map[string]prunePathSnapshot, removed []string) {
	t.Helper()
	if len(after) != len(before)-len(removed) {
		t.Fatalf("remaining paths = %d, want %d", len(after), len(before)-len(removed))
	}
	removedSet := make(map[string]bool, len(removed))
	for _, name := range removed {
		if _, existed := before[name]; !existed {
			t.Fatalf("expected removal %q was not in the fixture", name)
		}
		if _, exists := after[name]; exists {
			t.Fatalf("eligible path %q remains", name)
		}
		removedSet[name] = true
	}
	for name, expected := range before {
		if removedSet[name] {
			continue
		}
		actual, exists := after[name]
		if !exists || !os.SameFile(expected.identity, actual.identity) || actual.identity.Mode() != expected.identity.Mode() ||
			actual.identity.Size() != expected.identity.Size() || !actual.identity.ModTime().Equal(expected.identity.ModTime()) ||
			actual.content != expected.content || actual.link != expected.link {
			t.Fatalf("preserved path %q changed: before=%+v after=%+v", name, expected, actual)
		}
	}
}

func assertPruneArtifactReport(t *testing.T, refs []string, names pruneReportTemporaries, result PruneDraftsResult, dryRun bool) {
	t.Helper()
	candidates := []PruneCandidate{{Ref: refs[0], Subject: "Listed", AgeDays: 40}, {Ref: refs[1], Subject: "Listed", AgeDays: 40}}
	temporaries := []PruneTemporaryArtifact{{Ref: refs[5], Name: names.stale, Size: 5}}
	if result.DryRun != dryRun || !slices.Equal(result.Candidates, candidates) ||
		!slices.Equal(result.ExpiredReceipts, []string{refs[7]}) || !slices.Equal(result.TemporaryArtifacts, temporaries) ||
		!slices.Equal(result.PreservedTemporaries, []string{names.unknown}) || result.PreservedTemporaryCount != 1 {
		t.Fatalf("mixed prune report = %+v, want exact candidate/receipt/temporary evidence", result)
	}
	if dryRun {
		if result.Revision == "" || result.Stable == nil || !*result.Stable ||
			!slices.Equal(result.OrphanArtifacts, []string{refs[4], refs[8], refs[9]}) ||
			len(result.Removed)+len(result.SweptArtifacts)+len(result.SweptLocks)+len(result.Failed) != 0 {
			t.Fatalf("mixed dry-run report = %+v, want sorted orphan evidence without effects", result)
		}
		return
	}
	if !slices.Equal(result.Removed, []string{refs[0], refs[1]}) || !slices.Equal(result.SweptArtifacts, []string{refs[4], refs[5], refs[8]}) ||
		!slices.Equal(result.SweptLocks, []string{refs[9]}) || len(result.Failed) != 1 || result.Failed[0].Ref != refs[9] || result.Failed[0].Error == "" ||
		len(result.OrphanArtifacts) != 0 || result.Revision != "" || result.Stable != nil {
		t.Fatalf("mixed confirmed report = %+v, want exact completed effects and retained unsafe artifact", result)
	}
}

type observedPruneDirectoryReader struct {
	directory *os.File
	calls     int
	entries   int64
}

func collectPruneTestInventory(t testing.TB, root string) *draftPruneInventory {
	t.Helper()
	inventory, err := collectDraftPruneInventory(context.Background(), root, time.Now(), "")
	if err != nil {
		t.Fatalf("collectDraftPruneInventory() error = %v", err)
	}
	return inventory
}

func (reader *observedPruneDirectoryReader) Readdirnames(count int) ([]string, error) {
	reader.calls++
	names, err := reader.directory.Readdirnames(count)
	reader.entries += int64(len(names))
	return names, err
}

func TestPruneInventoryUsesOneObservedDirectoryStream(t *testing.T) {
	const count = 700
	root, _ := draftSelectionFixture(t, count)
	pinned, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pinned.Close(); err != nil {
			t.Error(err)
		}
	}()
	directory, err := pinned.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
	}()
	identity, err := directory.Stat()
	if err != nil {
		t.Fatal(err)
	}
	revision, err := draftListRevision(root, identity)
	if err != nil {
		t.Fatal(err)
	}
	reader := &observedPruneDirectoryReader{directory: directory}
	inventory, err := collectDraftPruneInventoryFromReader(
		context.Background(), root, time.Now(), time.Now().UTC(),
		&draftStorage{rootName: root, root: pinned, directory: directory}, identity, revision, reader, "",
	)
	if err != nil {
		t.Fatalf("collectDraftPruneInventoryFromReader() error = %v", err)
	}
	wantCalls := (count+draftPruneDirectoryBatchSize-1)/draftPruneDirectoryBatchSize + 1
	if reader.calls != wantCalls || reader.entries != count || inventory.entryVisits != count || inventory.classificationVisits != count || len(inventory.entries) != count {
		t.Fatalf("actual reads=%d entries=%d inventory reads=%d classified=%d retained=%d", reader.calls, reader.entries, inventory.entryVisits, inventory.classificationVisits, len(inventory.entries))
	}
}

func TestPruneInventoryBoundsMixedEntryClassification(t *testing.T) {
	const entriesPerClass = 2000
	root := createPruneMixedDirectoryFixture(t)
	inventory, err := collectDraftPruneInventory(context.Background(), root, time.Now(), "")
	if err != nil {
		t.Fatalf("collectDraftPruneInventory() error = %v", err)
	}
	result, err := prepareDraftPruneResult(context.Background(), root, inventory, false)
	if err != nil {
		t.Fatalf("prepareDraftPruneResult() error = %v", err)
	}
	var drafts, receipts, artifacts, locks, knownTemporaries, unknowns int
	for _, entry := range inventory.entries {
		switch {
		case entry.kind&pruneEntryDraftJSON != 0:
			drafts++
		case entry.kind&pruneEntryReceipt != 0:
			receipts++
		case entry.kind&pruneEntryArtifact != 0:
			artifacts++
		case entry.kind&pruneEntryLock != 0:
			locks++
		case entry.kind&pruneEntryKnownTemporary != 0:
			knownTemporaries++
		case entry.kind == 0:
			unknowns++
		}
	}
	if inventory.entryVisits != 10000 || inventory.classificationVisits != 10000 || len(inventory.entries) != 10000 ||
		drafts != entriesPerClass || receipts != entriesPerClass || artifacts != entriesPerClass || locks != entriesPerClass ||
		knownTemporaries != 1000 || unknowns != 1000 || len(result.TemporaryArtifacts) != 1000 ||
		inventory.metadataBytes > maximumPruneCandidateMetadataBytes {
		t.Fatalf("inventory=%+v classes draft=%d receipt=%d artifact=%d lock=%d known-temp=%d unknown=%d temporary-results=%d",
			inventory, drafts, receipts, artifacts, locks, knownTemporaries, unknowns, len(result.TemporaryArtifacts))
	}
}

func TestPruneSkipsIncompleteAndCorruptDrafts(t *testing.T) {
	service, refs := createDraftListFixture(t, 1, 32)
	ageDraftFile(t, service.draftRoot, refs[0], 40)
	incompleteRef := "draft_000000000000000000000001"
	corruptRef := "draft_000000000000000000000002"
	fixtures := map[string]string{
		incompleteRef: `{"ref":"draft_000000000000000000000001","subject":`,
		corruptRef:    `{"ref":"draft_000000000000000000000002","subject":42}`,
	}
	for ref, content := range fixtures {
		if err := os.WriteFile(filepath.Join(service.draftRoot, ref+".json"), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s fixture: %v", ref, err)
		}
	}

	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{
		OlderThan: 30 * 24 * time.Hour, Confirm: true,
	})
	if err != nil || len(result.Candidates) != 1 || result.Candidates[0].Ref != refs[0] ||
		len(result.Removed) != 1 || result.Removed[0] != refs[0] {
		t.Fatalf("PruneDraftsContext() = %+v, %v; want only the validated stale draft", result, err)
	}
	for ref, content := range fixtures {
		actual, err := os.ReadFile(filepath.Join(service.draftRoot, ref+".json"))
		if err != nil || string(actual) != content {
			t.Fatalf("invalid draft %s changed: %q, %v", ref, actual, err)
		}
	}
}

func TestPruneCancellationDuringCandidateCollectionDoesNotDelete(t *testing.T) {
	service, refs := createDraftListFixture(t, 1, 32)
	ageDraftFile(t, service.draftRoot, refs[0], 40)
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &draftListBoundaryContext{Context: base, trigger: 4, action: cancel}
	result, err := service.PruneDraftsContext(ctx, PruneDraftsRequest{
		OlderThan: 30 * 24 * time.Hour, Confirm: true,
	})
	if ctx.checks < 2 || errorCode(err) != "draft_operation_canceled" || len(result.Removed) != 0 {
		t.Fatalf("PruneDraftsContext() = %+v, %v after %d checks; want bounded cancellation before deletion", result, err, ctx.checks)
	}
	if _, err := os.Stat(filepath.Join(service.draftRoot, refs[0]+".json")); err != nil {
		t.Fatalf("canceled prune removed the draft: %v", err)
	}
}

func TestPruneDryRunReportsDirectoryStability(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprint(change), func(t *testing.T) {
			service, refs := createDraftListFixture(t, 1, 32)
			ageDraftFile(t, service.draftRoot, refs[0], 40)
			path := filepath.Join(service.draftRoot, refs[0]+".json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := os.Stat(service.draftRoot)
			if err != nil {
				t.Fatal(err)
			}
			revision, err := draftListRevision(service.draftRoot, identity)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(service.draftRoot, "unrelated-marker")
			ctx := &draftListBoundaryContext{Context: context.Background(), trigger: 4, action: func() {
				if !change {
					return
				}
				if err := os.WriteFile(marker, []byte("retain marker"), 0o600); err != nil {
					t.Fatal(err)
				}
				future := identity.ModTime().Add(2 * time.Second)
				if err := os.Chtimes(service.draftRoot, future, future); err != nil {
					t.Fatal(err)
				}
			}}
			result, err := service.PruneDraftsContext(ctx, PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour})
			if err != nil || ctx.checks < ctx.trigger || !result.DryRun || result.Revision != revision ||
				result.Stable == nil || *result.Stable == change || len(result.Candidates) != 1 || result.Candidates[0].Ref != refs[0] ||
				len(result.Removed)+len(result.SweptLocks)+len(result.SweptArtifacts) != 0 {
				t.Fatalf("dry-run result = %+v, %v; want original revision %s, stable=%t, no effects", result, err, revision, !change)
			}
			if after, err := os.ReadFile(path); err != nil || string(after) != string(before) {
				t.Fatalf("dry run changed draft: %q, %v", after, err)
			}
			if change {
				if after, err := os.ReadFile(marker); err != nil || string(after) != "retain marker" {
					t.Fatalf("dry run changed marker: %q, %v", after, err)
				}
			}
		})
	}
}

func TestPruneDryRunRejectsDirectoryIdentityAndIOChanges(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
	}{
		{name: "replaced"},
		{name: "vanished", cause: os.ErrNotExist},
		{name: "stat failure", cause: syscall.ELOOP},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			identity, err := os.Stat(root)
			if err != nil {
				t.Fatal(err)
			}
			retained := root + "-retained"
			ctx := &draftListBoundaryContext{Context: context.Background(), trigger: 4, action: func() {
				if err := os.Rename(root, retained); err != nil {
					t.Fatal(err)
				}
				switch test.name {
				case "replaced":
					if err := os.Mkdir(root, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(root, identity.ModTime(), identity.ModTime()); err != nil {
						t.Fatal(err)
					}
				case "stat failure":
					if err := os.Symlink(filepath.Base(root), root); err != nil {
						t.Fatal(err)
					}
				}
			}}
			result, err := NewServiceWithDraftRoot(nil, root).PruneDraftsContext(ctx, PruneDraftsRequest{OlderThan: 24 * time.Hour})
			if ctx.checks < ctx.trigger || errorCode(err) != "prune_state_changed" || result.Stable != nil ||
				len(result.Removed)+len(result.SweptLocks)+len(result.SweptArtifacts) != 0 ||
				(test.cause != nil && !errors.Is(err, test.cause)) {
				t.Fatalf("unsafe dry run = %+v, %v after %d checks; want refusal with cause %v", result, err, ctx.checks, test.cause)
			}
			if current, err := os.Stat(retained); err != nil || !os.SameFile(identity, current) {
				t.Fatalf("original directory changed: %v, %v", current, err)
			}
		})
	}
}

func TestPruneDirectoryRevisionChangeBeforeCleanupDoesNotDelete(t *testing.T) {
	service, refs := createDraftListFixture(t, 1, 32)
	ageDraftFile(t, service.draftRoot, refs[0], 40)
	ctx := &draftListBoundaryContext{
		Context: context.Background(),
		trigger: 4,
		action: func() {
			marker := filepath.Join(service.draftRoot, "external-revision-change")
			if err := os.WriteFile(marker, []byte("changed"), 0o600); err != nil {
				t.Errorf("write revision marker: %v", err)
				return
			}
			future := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(service.draftRoot, future, future); err != nil {
				t.Errorf("advance directory revision: %v", err)
			}
		},
	}
	result, err := service.PruneDraftsContext(ctx, PruneDraftsRequest{
		OlderThan: 30 * 24 * time.Hour, Confirm: true,
	})
	if ctx.checks < 2 || errorCode(err) != "prune_state_changed" || len(result.Removed) != 0 {
		t.Fatalf("PruneDraftsContext() = %+v, %v after %d checks; want revision refusal before deletion", result, err, ctx.checks)
	}
	if _, err := os.Stat(filepath.Join(service.draftRoot, refs[0]+".json")); err != nil {
		t.Fatalf("revision-changed prune removed the draft: %v", err)
	}
}

func TestPruneCandidateMetadataLimitReturnsTypedNoDeletionError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("create draft root: %v", err)
	}
	subject := strings.Repeat("s", MaximumDraftSubjectBytes)
	updatedAt := time.Now().Add(-40 * 24 * time.Hour).UTC()
	for index := range 1024 {
		ref := fmt.Sprintf("draft_%024d", index)
		payload, err := json.Marshal(Draft{Ref: ref, Subject: subject, UpdatedAt: updatedAt})
		if err != nil {
			t.Fatalf("marshal %s fixture: %v", ref, err)
		}
		if err := os.WriteFile(filepath.Join(root, ref+".json"), payload, 0o600); err != nil {
			t.Fatalf("write %s fixture: %v", ref, err)
		}
	}
	firstPath := filepath.Join(root, "draft_000000000000000000000000.json")
	lastPath := filepath.Join(root, "draft_000000000000000000001023.json")
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{
		OlderThan: 30 * 24 * time.Hour, Confirm: true,
	})
	if errorCode(err) != "prune_candidate_limit_exceeded" || len(result.Candidates) != 0 || len(result.Removed) != 0 {
		t.Fatalf("PruneDraftsContext() = %+v, %v; want typed refusal before deletion", result, err)
	}
	for _, path := range []string{firstPath, lastPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("candidate file missing after bounded refusal: %v", err)
		}
	}
}

func BenchmarkDraftPruneCandidateSelection(b *testing.B) {
	const count = 10000
	root, _ := draftSelectionFixture(b, count)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		inventory, err := collectDraftPruneInventory(context.Background(), root, time.Now(), "")
		if err != nil || inventory.entryVisits != count {
			b.Fatalf("entry visits = %d, error = %v; want %d", inventory.entryVisits, err, count)
		}
	}
	b.ReportMetric(float64(count), "entry_visits/op")
}

// BenchmarkDraftPruneLegacyMultiScan10K records the pre-inventory root-read pattern:
// one candidate stream, five full scans, and one full temporary scan per ref.
// It measures directory enumeration only; its allocation and byte totals are
// lower bounds because it does not replay the old per-entry parsing work.
func BenchmarkDraftPruneLegacyMultiScan10K(b *testing.B) {
	const temporaryRefs = 100
	root := createPruneMixedDirectoryFixture(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		visits, err := benchmarkLegacyPruneRootEntryVisits(root, temporaryRefs)
		if err != nil || visits != 1_060_000 {
			b.Fatalf("legacy root-entry visits = %d, error = %v; want 1060000", visits, err)
		}
		b.ReportMetric(float64(visits), "root_entries/op")
	}
}

func BenchmarkDraftPruneOnePassInventory10K(b *testing.B) {
	const count = 10000
	root := createPruneMixedDirectoryFixture(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		inventory, err := collectDraftPruneInventory(context.Background(), root, time.Now(), "")
		if err != nil {
			b.Fatal(err)
		}
		result, err := prepareDraftPruneResult(context.Background(), root, inventory, false)
		if err != nil {
			b.Fatal(err)
		}
		if inventory.entryVisits != count || inventory.classificationVisits != count || len(inventory.entries) != count || len(result.TemporaryArtifacts) != 1000 {
			b.Fatalf("visits=%d classified=%d retained=%d temporary=%d", inventory.entryVisits, inventory.classificationVisits, len(inventory.entries), len(result.TemporaryArtifacts))
		}
		b.ReportMetric(float64(inventory.entryVisits), "root_entries/op")
		b.ReportMetric(float64(inventory.classificationVisits), "classified_entries/op")
	}
}

func createPruneMixedDirectoryFixture(t testing.TB) string {
	t.Helper()
	const entriesPerClass = 2000
	const temporaryRefs = 100
	root := t.TempDir()
	for index := range entriesPerClass {
		ref := fmt.Sprintf("draft_%024d", index)
		for _, suffix := range []string{".json", ".send-receipt", ".lock", ".send-spool"} {
			if err := os.WriteFile(filepath.Join(root, ref+suffix), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for index := range 1000 {
		ref := fmt.Sprintf("draft_%024d", index%temporaryRefs)
		name := fmt.Sprintf(".%s.send-spool.mailcli-%024x", ref, index)
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte("temporary"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * draftTemporaryMinimumAge)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("unknown-%04d", index)), []byte("unknown"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func benchmarkLegacyPruneRootEntryVisits(root string, temporaryRefs int) (int64, error) {
	var visits int64
	directory, err := os.Open(root)
	if err != nil {
		return 0, err
	}
	for {
		names, readErr := directory.Readdirnames(draftPruneDirectoryBatchSize)
		visits += int64(len(names))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return visits, errors.Join(readErr, directory.Close())
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if err := directory.Close(); err != nil {
		return visits, err
	}
	for range 5 {
		entries, err := os.ReadDir(root)
		if err != nil {
			return visits, err
		}
		visits += int64(len(entries))
	}
	for range temporaryRefs {
		directory, err := os.Open(root)
		if err != nil {
			return visits, err
		}
		names, readErr := directory.Readdirnames(-1)
		visits += int64(len(names))
		if err := errors.Join(readErr, directory.Close()); err != nil {
			return visits, err
		}
	}
	return visits, nil
}

func ageDraftTemporary(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-2 * draftTemporaryMinimumAge)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDraftTemporaryWriterSuffixes(t *testing.T) {
	for _, suffix := range []string{".json", ".send-spool", ".send-claim", ".save-claim", handoffClaimSuffix} {
		for _, live := range []bool{false, true} {
			for _, state := range []string{"old", "young", "busy", "symlink", "replacement"} {
				t.Run(fmt.Sprintf("%s/live_%t/%s", suffix, live, state), func(t *testing.T) {
					root := t.TempDir()
					service := NewServiceWithDraftRoot(nil, root)
					ref := "draft_123456789012345678901234"
					finalArtifacts := make(map[string][]byte)
					if live {
						draft := createSendTestDraft(t, service)
						ref = draft.Ref
						finalArtifacts[".send-spool"] = []byte("retained final evidence")
						now := time.Now().UTC()
						claimSuffix := ".send-claim"
						var claim []byte
						var err error
						switch suffix {
						case ".save-claim":
							claimSuffix = suffix
							claim, err = encodeDraftSaveAttempt(ref, DraftSaveAttempt{ID: "save-retained", StartedAt: now, UpdatedAt: now, ObservationBaseline: &SendObservationBaseline{StoreUUID: "store", CapturedUnix: now.Unix(), SentMailboxIDs: []int64{1}}})
						case handoffClaimSuffix:
							claimSuffix = suffix
							claim, err = encodeHandoffAttempt(ref, HandoffAttempt{ID: "handoff_0123456789abcdefghijklmn", DraftRef: ref, StartedAt: now, UpdatedAt: now, Outcome: HandoffOutcomeUnknown, DispatchStarted: true})
						default:
							claim, err = encodeSendAttempt(ref, SendAttempt{ID: "send-retained", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, DraftRevision: draft.Revision})
						}
						if err != nil {
							t.Fatal(err)
						}
						finalArtifacts[claimSuffix] = claim
						for finalSuffix, payload := range finalArtifacts {
							if err := os.WriteFile(filepath.Join(root, ref+finalSuffix), payload, 0o600); err != nil {
								t.Fatal(err)
							}
						}
					}
					name := "." + ref + suffix + ".mailcli-0123456789abcdef01234567"
					path := filepath.Join(root, name)
					payload := []byte("verified unpublished bytes")
					if err := os.WriteFile(path, payload, 0o600); err != nil {
						t.Fatal(err)
					}
					if state != "young" {
						ageDraftTemporary(t, path)
					}
					var lease *draftLease
					if state == "busy" || state == "replacement" {
						var err error
						lease, err = acquireDraftLease(context.Background(), root, ref)
						if err != nil {
							t.Fatal(err)
						}
						t.Cleanup(func() {
							if err := lease.release(); err != nil {
								t.Error(err)
							}
						})
					}
					if state == "replacement" {
						identity, err := lease.storage.lstat(name)
						if err != nil {
							t.Fatal(err)
						}
						if err := os.Rename(path, path+".original"); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, []byte("replacement"), 0o600); err != nil {
							t.Fatal(err)
						}
						if err := removeDraftTemporaryFile(lease.storage, name, identity); errorCode(err) != "draft_lock_changed" {
							t.Fatalf("replacement cleanup = %v", err)
						}
						if got, err := os.ReadFile(path); err != nil || string(got) != "replacement" {
							t.Fatalf("replacement changed: %q, %v", got, err)
						}
						return
					}
					if state == "symlink" {
						if err := os.Rename(path, path+".original"); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(path+".original", path); err != nil {
							t.Fatal(err)
						}
					}
					var jsonBefore []byte
					if live {
						var err error
						jsonBefore, err = os.ReadFile(filepath.Join(root, ref+".json"))
						if err != nil {
							t.Fatal(err)
						}
					}
					for _, confirm := range []bool{false, true} {
						result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: confirm})
						wantFailure := confirm && state == "symlink"
						if (err != nil) != wantFailure {
							t.Fatalf("prune confirm=%t: %+v, %v", confirm, result, err)
						}
						wantCandidates := 0
						if state == "old" {
							wantCandidates = 1
						}
						if len(result.TemporaryArtifacts) != wantCandidates {
							t.Fatalf("temporary candidates=%+v", result.TemporaryArtifacts)
						}
						if wantCandidates == 1 && (result.TemporaryArtifacts[0].Name != name || result.TemporaryArtifacts[0].Ref != ref || result.TemporaryArtifacts[0].Size != int64(len(payload))) {
							t.Fatalf("temporary evidence=%+v", result.TemporaryArtifacts)
						}
						if confirm && state == "old" {
							if _, err := os.Lstat(path); !os.IsNotExist(err) {
								t.Fatalf("old temporary remains: %v", err)
							}
						} else if _, err := os.Lstat(path); err != nil {
							t.Fatalf("retained temporary missing: %v", err)
						}
					}
					if live {
						if got, err := os.ReadFile(filepath.Join(root, ref+".json")); err != nil || string(got) != string(jsonBefore) {
							t.Fatalf("live draft changed: %q, %v", got, err)
						}
						for finalSuffix, payload := range finalArtifacts {
							if got, err := os.ReadFile(filepath.Join(root, ref+finalSuffix)); err != nil || string(got) != string(payload) {
								t.Fatalf("live final artifact %s changed: %q, %v", finalSuffix, got, err)
							}
						}
					}
					if state == "symlink" {
						if got, err := os.ReadFile(path + ".original"); err != nil || string(got) != string(payload) {
							t.Fatalf("symlink target changed: %q, %v", got, err)
						}
					}
				})
			}
		}
	}
}

func TestPruneDraftTemporaryUnknownAndMalformedNames(t *testing.T) {
	root := t.TempDir()
	ref := "draft_123456789012345678901234"
	var names []string
	for _, suffix := range []string{".json", ".send-spool", ".send-claim", ".save-claim", handoffClaimSuffix} {
		names = append(names, ref+suffix+".mailcli-0123456789abcdef01234567", "."+ref+suffix+".mailcli-0123456789abcdef0123456g", "."+ref+suffix+".mailcli-0123456789abcdef012345678", ".bad"+suffix+".mailcli-0123456789abcdef01234567")
	}
	for index := range maximumPreservedTemporaryDiagnostics + 5 {
		names = append(names, fmt.Sprintf(".%s.unknown.mailcli-%024x", ref, index))
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(root, name), []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}
		ageDraftTemporary(t, filepath.Join(root, name))
	}
	service := NewServiceWithDraftRoot(nil, root)
	for _, confirm := range []bool{false, true} {
		result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: confirm})
		if err != nil || result.PreservedTemporaryCount != maximumPreservedTemporaryDiagnostics+5 || len(result.PreservedTemporaries) != maximumPreservedTemporaryDiagnostics || len(result.SweptArtifacts) != 0 {
			t.Fatalf("unknown cleanup=%+v, %v", result, err)
		}
		for index, name := range result.PreservedTemporaries {
			want := fmt.Sprintf(".%s.unknown.mailcli-%024x", ref, index)
			if name != want {
				t.Fatalf("preserved temporary %d = %q, want sorted name %q", index, name, want)
			}
		}
		for _, name := range names {
			if got, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(got) != "preserve" {
				t.Fatalf("preserved temporary=%q, %v", got, err)
			}
		}
	}
}
