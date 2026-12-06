package mail

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"mailcli/internal/statepaths"
)

func (s *Service) CreateDraft(request CreateDraftRequest) (Draft, error) {
	return s.CreateDraftContext(context.Background(), request)
}

func (s *Service) CreateDraftContext(ctx context.Context, request CreateDraftRequest) (Draft, error) {
	if err := draftContextError(ctx, "create"); err != nil {
		return Draft{}, err
	}
	// Attachment fingerprinting is byte-proportional work; the operation
	// budget scales with the input sizes instead of a flat limit.
	ctx, cancel := context.WithTimeout(ctx, draftOperationBudget(draftAttachmentPathBytes(request.Input.Attachments)))
	defer cancel()
	if !request.NoSignature && request.preassignedRef == "" && request.signature == nil {
		signature, err := s.resolveSignatureForDraft(ctx, request.Input.AccountRef, request.Input.From, false)
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "create")
		}
		request.signature = signature
	}
	draft, err := prepareDraftWithAttachmentsObserverContext(ctx, request, nil, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "create")
	}
	if err := draftContextError(ctx, "create"); err != nil {
		return Draft{}, err
	}
	root, err := s.resolveDraftRoot(ctx)
	if err != nil {
		return Draft{}, err
	}
	draft.restoreEpoch, err = s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return Draft{}, err
	}
	if err := refreshDraftRevision(&draft); err != nil {
		return Draft{}, err
	}
	if err := writeDraftFileContext(ctx, root, draft); err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "create")
	}
	return draft, nil
}

func (s *Service) GetDraft(ref string) (Draft, error) {
	return s.GetDraftContext(context.Background(), ref)
}

// readableDraftRoot resolves the root for single-draft reads; a missing
// directory means the draft does not exist and is never created here.
func (s *Service) readableDraftRoot(ctx context.Context, ref string) (string, error) {
	root, present, err := s.resolveExistingDraftRoot(ctx)
	if err != nil {
		return "", err
	}
	if !present {
		if _, err := draftPath(root, ref); err != nil {
			return "", err
		}
		return "", &OperationError{Code: "not_found", Message: "draft not found"}
	}
	return root, nil
}

// GetDraftContext reads a draft for display; ctx bounds the content check.
func (s *Service) GetDraftContext(ctx context.Context, ref string) (Draft, error) {
	root, err := s.readableDraftRoot(ctx, ref)
	if err != nil {
		return Draft{}, err
	}
	draft, err := readDraftFileForInspection(ctx, root, ref, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "inspect")
	}
	return draft, nil
}

// GetDraftForEdit verifies that the current revision may leave the draft store
// for an editor. UpdateDraftContext still checks revision and epoch at save.
func (s *Service) GetDraftForEdit(ctx context.Context, ref string) (Draft, error) {
	root, err := s.readableDraftRoot(ctx, ref)
	if err != nil {
		return Draft{}, err
	}
	draft, err := readDraftFileForInspection(ctx, root, ref, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "edit")
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return Draft{}, err
	}
	if epoch != "" && draft.restoreEpoch != epoch {
		return Draft{}, statepaths.ErrRestoreDraft
	}
	return draft, nil
}

// GetSendReceipt returns the compact terminal proof for a consumed draft.
// Expired receipts are treated as absent; unresolved send claims are never
// represented by this method.
func (s *Service) GetSendReceipt(ctx context.Context, ref string) (SendReceipt, error) {
	root, present, err := s.resolveExistingDraftRoot(ctx)
	if err != nil {
		return SendReceipt{}, err
	}
	if !present {
		if _, err := draftPath(root, ref); err != nil {
			return SendReceipt{}, err
		}
		return SendReceipt{}, &OperationError{Code: "not_found", Message: "send receipt not found"}
	}
	receipt, err := readActiveSendReceipt(ctx, root, ref)
	if err != nil {
		var operation *OperationError
		if errors.As(err, &operation) && operation.Code == "send_receipt_expired" {
			return SendReceipt{}, &OperationError{Code: "not_found", Message: "send receipt expired"}
		}
		return SendReceipt{}, err
	}
	if receipt == nil {
		return SendReceipt{}, &OperationError{Code: "not_found", Message: "send receipt not found"}
	}
	return *receipt, nil
}

func (s *Service) PrepareDraftHandoff(ref string) (Draft, error) {
	return s.PrepareDraftHandoffContext(context.Background(), ref)
}

func (s *Service) PrepareDraftHandoffContext(ctx context.Context, ref string) (Draft, error) {
	if err := draftContextError(ctx, "handoff"); err != nil {
		return Draft{}, err
	}
	root, err := s.readableDraftRoot(ctx, ref)
	if err != nil {
		return Draft{}, err
	}
	draft, err := readDraftFileForInspection(ctx, root, ref, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "handoff")
	}
	if err := draftContextError(ctx, "handoff"); err != nil {
		return Draft{}, err
	}
	if err := validateDraftHandoffContext(ctx, draft); err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "handoff")
	}
	return draft, nil
}

// draftSummaryFrom maps a loaded draft to its list summary. Body content
// never leaves this function: the summary carries counts and state only.
func draftSummaryFrom(draft Draft) DraftSummary {
	return DraftSummary{
		Ref:             draft.Ref,
		Kind:            draft.Kind,
		AccountRef:      draft.AccountRef,
		Subject:         draft.Subject,
		From:            draft.From,
		To:              draft.To,
		CC:              draft.CC,
		CreatedAt:       draft.CreatedAt,
		UpdatedAt:       draft.UpdatedAt,
		BodyFormat:      draft.BodyFormat,
		AttachmentCount: len(draft.Attachments),
		EverSent:        draft.SendAttempt != nil,
		SendAttempt:     draftSendAttemptSummaryFrom(draft.SendAttempt),
		SaveAttempt:     draftSaveAttemptSummaryFrom(draft.SaveAttempt),
		HandoffAttempt:  DraftHandoffAttemptSummaryFrom(draft.HandoffAttempt),
	}
}

func draftSendAttemptSummaryFrom(attempt *SendAttempt) *DraftSendAttemptSummary {
	if attempt == nil {
		return nil
	}
	summary := &DraftSendAttemptSummary{
		ID:                  attempt.ID,
		DraftRevision:       attempt.DraftRevision,
		StartedAt:           attempt.StartedAt,
		UpdatedAt:           attempt.UpdatedAt,
		MessageID:           attempt.MessageID,
		EnvelopeFingerprint: attempt.EnvelopeFingerprint,
		MIMEFingerprint:     attempt.MIMEFingerprint,
		RecoveryIdentity:    cloneSendRecoveryIdentity(attempt.RecoveryIdentity),
		Outcome:             attempt.Outcome,
		InvocationStarted:   attempt.InvocationStarted,
		AcceptedByMail:      attempt.AcceptedByMail,
		SubmissionAccepted:  submissionAcceptedForAttempt(*attempt),
		SentStoreObserved:   attempt.SentStoreObserved,
		SentCopyObserved:    attempt.SentStoreObserved,
		ObservedMessageRef:  attempt.ObservedMessageRef,
		ObservationBaseline: cloneSendObservationBaseline(attempt.ObservationBaseline),
	}
	if attempt.Transport != nil {
		transport := *attempt.Transport
		summary.Transport = &transport
	}
	return summary
}

func draftSaveAttemptSummaryFrom(attempt *DraftSaveAttempt) *DraftSaveAttemptSummary {
	if attempt == nil {
		return nil
	}
	return &DraftSaveAttemptSummary{
		ID:                  attempt.ID,
		StartedAt:           attempt.StartedAt,
		UpdatedAt:           attempt.UpdatedAt,
		InvocationStarted:   attempt.InvocationStarted,
		AcceptedByMail:      attempt.AcceptedByMail,
		ObservedMessageRef:  attempt.ObservedMessageRef,
		ObservationBaseline: cloneSendObservationBaseline(attempt.ObservationBaseline),
	}
}

// DraftHandoffAttemptSummaryFrom provides the shared list/detail recovery
// projection without exposing retained attachment names, hashes or contents.
func DraftHandoffAttemptSummaryFrom(attempt *HandoffAttempt) *DraftHandoffAttemptSummary {
	if attempt == nil {
		return nil
	}
	var snapshotBytes int64
	for _, snapshot := range attempt.Snapshots {
		snapshotBytes += snapshot.Size
	}
	return &DraftHandoffAttemptSummary{
		ID: attempt.ID, StartedAt: attempt.StartedAt, UpdatedAt: attempt.UpdatedAt,
		Outcome: attempt.Outcome, DispatchStarted: attempt.DispatchStarted,
		SnapshotsRetained: attempt.SnapshotsRetained, SnapshotCount: len(attempt.Snapshots),
		SnapshotBytes: snapshotBytes,
	}
}

func (s *Service) UpdateDraft(request UpdateDraftRequest) (result Draft, resultErr error) {
	return s.UpdateDraftContext(context.Background(), request)
}

func (s *Service) UpdateDraftContext(ctx context.Context, request UpdateDraftRequest) (result Draft, resultErr error) {
	if err := draftContextError(ctx, "update"); err != nil {
		return Draft{}, err
	}
	// Re-fingerprinting every attachment is byte-proportional work, so the
	// operation budget scales with the input sizes instead of a flat limit.
	ctx, cancel := context.WithTimeout(ctx, draftOperationBudget(draftAttachmentPathBytes(request.Input.Attachments)))
	defer cancel()
	root, err := s.resolveDraftRoot(ctx)
	if err != nil {
		return Draft{}, err
	}
	lockContext, cancel := draftLockContext(ctx)
	defer cancel()
	lease, err := acquireDraftLease(lockContext, root, request.Ref)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "update")
	}
	defer func() { resultErr = errors.Join(resultErr, lease.release()) }()
	current, err := readDraftForMutation(ctx, lease, root, request.Ref)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "update")
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return Draft{}, err
	}
	if epoch != "" && current.restoreEpoch != epoch {
		return Draft{}, statepaths.ErrRestoreDraft
	}
	if err := draftContextError(ctx, "update"); err != nil {
		return Draft{}, err
	}
	if err := requireDraftRevision(request.Ref, request.ExpectedRevision, current.Revision); err != nil {
		return Draft{}, err
	}
	if err := rejectClaimedDraft(current); err != nil {
		return Draft{}, err
	}
	nextSignature := cloneDraftSignatureSnapshot(current.signature)
	switch request.SignatureAction {
	case DraftSignatureActionKeep:
	case DraftSignatureActionRemove:
		nextSignature = nil
	case DraftSignatureActionApply:
		resolved, err := s.resolveSignatureForDraft(ctx, request.Input.AccountRef, request.Input.From, true)
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "update")
		}
		nextSignature = resolved
	default:
		return Draft{}, validationError("unsupported draft signature action")
	}
	replacement, err := prepareDraftWithAttachmentsObserverContext(ctx, CreateDraftRequest{
		Kind: current.Kind, SourceRef: current.SourceRef,
		ReplyAll: current.ReplyAll, SourceMessageID: current.SourceMessageID,
		SourceReferences: current.SourceReferences, Input: request.Input,
		Quote:     cloneDraftQuoteSnapshot(current.quote),
		signature: nextSignature,
	}, current.Attachments, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "update")
	}
	if err := draftContextError(ctx, "update"); err != nil {
		return Draft{}, err
	}
	replacement.Ref = current.Ref
	replacement.CreatedAt = current.CreatedAt
	replacement.restoreEpoch = current.restoreEpoch
	preserveVerifiedOwnedAttachmentFilenames(root, current.Ref, current.Attachments, replacement.Attachments)
	if current.adoptedPlainAlternative && !current.HasSnapshots() && !replacement.HasSnapshots() &&
		replacement.BodyFormat == current.BodyFormat && replacement.BodySource == current.BodySource {
		replacement.Body, replacement.adoptedPlainAlternative = current.Body, true
	}
	if err := refreshDraftRevision(&replacement); err != nil {
		return Draft{}, err
	}
	if err := writeDraftFileContext(ctx, root, replacement, lease.storage); err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "update")
	}
	return replacement, nil
}

func (s *Service) DiscardDraft(ref string) (resultErr error) {
	return s.DiscardDraftContext(context.Background(), ref)
}

func (s *Service) DiscardDraftContext(ctx context.Context, ref string) error {
	if err := draftContextError(ctx, "discard"); err != nil {
		return err
	}
	root, err := s.resolveDraftRoot(ctx)
	if err != nil {
		return err
	}
	lockContext, cancel := draftLockContext(ctx)
	defer cancel()
	lease, err := acquireDraftLease(lockContext, root, ref)
	if err != nil {
		return classifyDraftContextError(ctx, err, "discard")
	}
	if err := draftContextError(ctx, "discard"); err != nil {
		return errors.Join(err, lease.release())
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return errors.Join(err, lease.release())
	}
	if epoch != "" {
		draft, err := readDraftForMutation(ctx, lease, root, ref)
		if err != nil {
			return errors.Join(classifyDraftContextError(ctx, err, "discard"), lease.release())
		}
		if draft.restoreEpoch != epoch {
			return errors.Join(statepaths.ErrRestoreDraft, lease.release())
		}
	}
	return errors.Join(discardDraftFiles(ctx, lease, root, ref), lease.release())
}

func isDraftOwnedAttachmentPath(root, ref, path string) bool {
	if root == "" || ref == "" || path == "" {
		return false
	}
	ownedDir := filepath.Clean(filepath.Join(root, adoptedAttachmentDirName(ref)))
	cleanPath := filepath.Clean(path)
	base := filepath.Base(cleanPath)
	return cleanPath == path && filepath.Dir(cleanPath) == ownedDir && base != "" && base != "." && base != ".."
}

func preserveVerifiedOwnedAttachmentFilenames(root, ref string, previous []DraftAttachment, next []DraftAttachment) {
	if len(previous) == 0 || len(next) == 0 {
		return
	}
	owned := make(map[string]DraftAttachment, len(previous))
	for _, item := range previous {
		if item.Filename == "" || !validDraftAttachmentFilename(item.Filename) {
			continue
		}
		if !isDraftOwnedAttachmentPath(root, ref, item.Path) {
			continue
		}
		owned[item.Path] = item
	}
	if len(owned) == 0 {
		return
	}
	for index := range next {
		prev, ok := owned[next[index].Path]
		if !ok {
			continue
		}
		if next[index].Size == prev.Size && strings.EqualFold(next[index].SHA256, prev.SHA256) {
			next[index].Filename = prev.Filename
		}
	}
}
