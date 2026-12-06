package mail

import (
	"context"
	"errors"
)

// DraftReconcileRequiresMailStore reports whether the selected retained send
// claim needs the local Mail store's observation baseline. It only reads the
// private draft state and never creates the draft directory, opens SQLite, or
// contacts Mail.app. Invalid or incomplete state is conservative and keeps
// the store-backed path enabled.
//
// It runs in cli.RequiresMailService before the process creates its signal
// context, so no caller context exists; the reads are bounded files.
func DraftReconcileRequiresMailStore(ref string) bool {
	ctx := context.Background()
	root, err := defaultDraftRoot()
	if err != nil {
		return true
	}
	draft, err := loadDraftDocument(ctx, root, ref)
	if err != nil {
		if !isDraftNotFound(err) {
			return true
		}
		return !hasActiveSendReceipt(ctx, root, ref)
	}
	if err := attachDraftAttempts(ctx, root, ref, &draft); err != nil {
		return true
	}
	if draft.SendAttempt == nil {
		return !hasActiveSendReceipt(ctx, root, ref)
	}
	switch draft.SendAttempt.Outcome {
	case SendOutcomeObserved, SendOutcomeSent, SendOutcomeMirrorPending:
		return false
	default:
		return draft.SendAttempt.ObservationBaseline != nil
	}
}

func hasActiveSendReceipt(ctx context.Context, root string, ref string) bool {
	receipt, err := readActiveSendReceipt(ctx, root, ref)
	return err == nil && receipt != nil
}

func isDraftNotFound(err error) bool {
	var operation *OperationError
	return errors.As(err, &operation) && operation.Code == "not_found"
}
