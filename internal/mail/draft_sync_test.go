package mail

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// newCountedDraftStorage returns path-based and descriptor-backed storage for
// one fresh directory, both counting their flushes.
func newCountedDraftStorage(t testing.TB) []*draftStorage {
	t.Helper()
	directoryPath := t.TempDir()
	root, err := os.OpenRoot(directoryPath)
	if err != nil {
		t.Fatalf("OpenRoot() error = %v", err)
	}
	directory, err := os.Open(directoryPath)
	if err != nil {
		t.Fatalf("Open() error = %v", errors.Join(err, root.Close()))
	}
	t.Cleanup(func() {
		if err := errors.Join(root.Close(), directory.Close()); err != nil {
			t.Errorf("close pinned storage: %v", err)
		}
	})
	return []*draftStorage{
		{rootName: t.TempDir(), syncs: &draftStorageSyncCounts{}},
		{rootName: directoryPath, root: root, directory: directory, syncs: &draftStorageSyncCounts{}},
	}
}

// Replacing a file flushes the file and, after the rename, the directory;
// creating a final file flushes the file and its directory entry.
func TestPrivateDraftFileWritesFlushOncePerLevel(t *testing.T) {
	t.Parallel()
	for index, storage := range newCountedDraftStorage(t) {
		for round, payload := range []string{"first", "second"} {
			*storage.syncs = draftStorageSyncCounts{}
			if err := replacePrivateDraftFile(context.Background(), storage, "state.json", []byte(payload), "write", "publish"); err != nil {
				t.Fatalf("storage %d round %d: replacePrivateDraftFile() error = %v", index, round, err)
			}
			if *storage.syncs != (draftStorageSyncCounts{files: 1, directories: 1}) {
				t.Fatalf("storage %d round %d: replace flushes = %+v, want one file and one directory", index, round, *storage.syncs)
			}
			got, err := os.ReadFile(filepath.Join(storage.rootName, "state.json"))
			if err != nil || string(got) != payload {
				t.Fatalf("storage %d round %d: target = %q, %v; want %q", index, round, got, err, payload)
			}
		}
		*storage.syncs = draftStorageSyncCounts{}
		if _, err := createPrivateDraftFile(storage, "claim", []byte("claim")); err != nil {
			t.Fatalf("storage %d: createPrivateDraftFile() error = %v", index, err)
		}
		if *storage.syncs != (draftStorageSyncCounts{files: 1, directories: 1}) {
			t.Fatalf("storage %d: create flushes = %+v, want one file and one directory", index, *storage.syncs)
		}
		if _, err := createPrivateDraftFile(storage, "claim", []byte("other")); !errors.Is(err, os.ErrExist) {
			t.Fatalf("storage %d: second createPrivateDraftFile() error = %v, want os.ErrExist", index, err)
		}
		entries, err := os.ReadDir(storage.rootName)
		if err != nil {
			t.Fatalf("storage %d: ReadDir() error = %v", index, err)
		}
		if len(entries) != 2 {
			t.Fatalf("storage %d: directory holds %d entries, want state.json and claim only", index, len(entries))
		}
	}
}

// A budget that ends before or during a replace returns the typed deadline
// error, keeps the previous target and leaves no temporary file behind.
func TestReplacePrivateDraftFileExpiredBudgetLeavesNoPartialFile(t *testing.T) {
	t.Parallel()
	for index, storage := range newCountedDraftStorage(t) {
		if err := replacePrivateDraftFile(context.Background(), storage, "state.json", []byte("old"), "write", "publish"); err != nil {
			t.Fatalf("storage %d: initial replace error = %v", index, err)
		}
		// The budget ends at the first check (before the write) or the second
		// (after the temporary file is written, before the rename).
		for live := range 2 {
			ctx := &expiringContext{Context: context.Background(), expireAt: live + 1}
			err := replacePrivateDraftFile(ctx, storage, "state.json", []byte("new"), "write", "publish")
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("storage %d live %d: replace error = %v, want context.DeadlineExceeded", index, live, err)
			}
			got, err := os.ReadFile(filepath.Join(storage.rootName, "state.json"))
			if err != nil || string(got) != "old" {
				t.Fatalf("storage %d live %d: target = %q, %v; want the previous content", index, live, got, err)
			}
			entries, err := os.ReadDir(storage.rootName)
			if err != nil || len(entries) != 1 {
				t.Fatalf("storage %d live %d: directory = %v, %v; want state.json only", index, live, entries, err)
			}
		}
	}
}

// Reads follow the caller's cancellation; claim updates and terminal claim
// cleanup still complete under the detached cleanup budget.
func TestDraftStateOperationsUnderCallerCancellation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	service := NewServiceWithDraftRoot(nil, root)
	draft := createTransportDraft(t, service)
	now := time.Now().UTC()
	attempt := SendAttempt{ID: "send_canceled_caller", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeObserved,
		InvocationStarted: true, SentStoreObserved: true, ObservedMessageRef: "observed"}
	if err := replaceSendAttempt(context.Background(), root, draft.Ref, attempt); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureSendReceipt(context.Background(), root, draft.Ref, attempt, ""); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	if claim, err := readSendAttempt(canceled, root, draft.Ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("readSendAttempt(canceled) = %+v, %v; want context.Canceled", claim, err)
	}
	if receipt, err := readSendReceipt(canceled, root, draft.Ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("readSendReceipt(canceled) = %+v, %v; want context.Canceled", receipt, err)
	}
	if receipt, err := service.GetSendReceipt(canceled, draft.Ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetSendReceipt(canceled) = %+v, %v; want context.Canceled", receipt, err)
	}

	attempt.UpdatedAt = now.Add(time.Second)
	if err := replaceSendAttempt(canceled, root, draft.Ref, attempt); err != nil {
		t.Fatalf("replaceSendAttempt(canceled) error = %v, want the update persisted", err)
	}
	stored, err := readSendAttempt(context.Background(), root, draft.Ref)
	if err != nil || stored == nil || !stored.UpdatedAt.Equal(attempt.UpdatedAt) {
		t.Fatalf("claim after canceled update = %+v, %v; want UpdatedAt %v", stored, err, attempt.UpdatedAt)
	}
	if err := removeSendAttempt(canceled, root, draft.Ref, &draftStorage{rootName: root}); err != nil {
		t.Fatalf("removeSendAttempt(canceled) error = %v, want the cleanup completed", err)
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func BenchmarkReplacePrivateDraftFile(b *testing.B) {
	storage := newCountedDraftStorage(b)[1]
	payload := []byte(`{"draft":"benchmark"}`)
	for b.Loop() {
		if err := replacePrivateDraftFile(context.Background(), storage, "state.json", payload, "write", "publish"); err != nil {
			b.Fatalf("replacePrivateDraftFile() error = %v", err)
		}
	}
}
