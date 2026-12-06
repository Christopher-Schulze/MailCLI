package mail

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const unknownDraftRef = "draft_AAAAAAAAAAAAAAAAAAAAAAAA"

// Pure lookups of an unknown draft answer not_found and leave the state root
// exactly as they found it: absent stays absent, empty stays empty.
func TestDraftLookupsOfUnknownRefCreateNoState(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "drafts")
		if existing {
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		service := NewServiceWithDraftRoot(nil, root)
		ctx := context.Background()
		lookups := map[string]func() error{
			"GetDraftContext": func() error { _, err := service.GetDraftContext(ctx, unknownDraftRef); return err },
			"GetDraftForEdit": func() error { _, err := service.GetDraftForEdit(ctx, unknownDraftRef); return err },
			"PrepareDraftHandoffContext": func() error {
				_, err := service.PrepareDraftHandoffContext(ctx, unknownDraftRef)
				return err
			},
			"GetSendReceipt":   func() error { _, err := service.GetSendReceipt(ctx, unknownDraftRef); return err },
			"ObserveDraftSend": func() error { _, err := service.ObserveDraftSend(ctx, unknownDraftRef); return err },
		}
		for name, lookup := range lookups {
			if err := lookup(); errorCode(err) != "not_found" {
				t.Fatalf("existing root %t: %s() error = %v, want not_found", existing, name, err)
			}
		}
		entries, err := os.ReadDir(root)
		if !existing {
			if !os.IsNotExist(err) {
				t.Fatalf("absent root: lookups left %v, %v; want the root still absent", entries, err)
			}
			continue
		}
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty root: lookups left %v, %v; want no entries", entries, err)
		}
	}
}

// Observing a consumed draft answers from its retained receipt without taking
// a lease, so no lock file reappears after the send removed it.
func TestObserveConsumedDraftReadsReceiptWithoutLock(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	lockPath := filepath.Join(root, draft.Ref+".lock")
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock after send = %v, want absent", err)
	}
	result, err := service.ObserveDraftSend(context.Background(), draft.Ref)
	if err != nil || result.Receipt == nil || !result.Reconciled || result.DraftRetained || result.DraftRef != draft.Ref {
		t.Fatalf("ObserveDraftSend() = %+v, error = %v; want the reconciled receipt", result, err)
	}
	receipt, err := service.GetSendReceipt(context.Background(), draft.Ref)
	if err != nil || receipt.MessageID != result.Receipt.MessageID {
		t.Fatalf("GetSendReceipt() = %+v, %v; want message id %q", receipt, err, result.Receipt.MessageID)
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock after observation = %v, want absent", err)
	}
}

// An observation racing a discard sees the leased draft, nothing, or the
// discarded lock (draft_lock_changed, as every lease waiter does), and never
// leaves a lock for a draft that is gone.
func TestObserveRacingDiscardSerializes(t *testing.T) {
	t.Parallel()
	for round := range 20 {
		root := filepath.Join(t.TempDir(), "drafts")
		service := NewServiceWithDraftRoot(nil, root)
		draft := createTransportDraft(t, service)
		var observeErr, discardErr error
		var group sync.WaitGroup
		group.Go(func() { _, observeErr = service.ObserveDraftSend(context.Background(), draft.Ref) })
		group.Go(func() { discardErr = service.DiscardDraftContext(context.Background(), draft.Ref) })
		group.Wait()
		if discardErr != nil {
			t.Fatalf("round %d: DiscardDraftContext() error = %v", round, discardErr)
		}
		switch errorCode(observeErr) {
		case "send_reconcile_unavailable", "not_found", "draft_lock_changed":
		default:
			t.Fatalf("round %d: ObserveDraftSend() error = %v, want a serialized outcome", round, observeErr)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("round %d: ReadDir() error = %v", round, err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), draft.Ref) {
				t.Fatalf("round %d: %s remains after discard and observation", round, entry.Name())
			}
		}
	}
}
