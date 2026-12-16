package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func (s *Service) SendDraft(ctx context.Context, request SendDraftRequest) (result SendResult, resultErr error) {
	if err := draftContextError(ctx, "send"); err != nil {
		return SendResult{}, err
	}
	if request.ExpectedRevision == "" {
		return SendResult{}, validationError("expected revision is required; inspect the draft and supply its revision")
	}
	ref := request.Ref
	root, err := s.resolveDraftRoot(ctx)
	if err != nil {
		return SendResult{}, err
	}
	lockContext, cancelLock := draftLockContext(ctx)
	defer cancelLock()
	lease, err := acquireDraftLease(lockContext, root, ref)
	if err != nil {
		return SendResult{}, classifyDraftContextError(ctx, err, "send")
	}
	storage := lease.storage
	defer func() {
		resultErr = errors.Join(classifyDraftContextError(ctx, resultErr, "send"), lease.release())
	}()
	if err := draftContextError(ctx, "send"); err != nil {
		return SendResult{}, err
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return SendResult{}, err
	}
	// Keep the lease's lock linked until receipt revision checks complete.
	draft, err := readDraftFileWithObserver(ctx, root, ref, nil, storage)
	if err != nil {
		var operation *OperationError
		if errors.As(err, &operation) && operation.Code == "not_found" {
			receipt, receiptErr := readActiveSendReceipt(ctx, root, ref, storage)
			if receiptErr == nil && receipt != nil {
				if epoch != "" && receipt.restoreEpoch != epoch {
					return SendResult{}, statepaths.ErrRestoreDraft
				}
				if err := requireDraftRevision(ref, request.ExpectedRevision, receipt.DraftRevision); err != nil {
					return SendResult{}, err
				}
				result := resultForReceipt(*receipt)
				if cleanupErr := errors.Join(removeDraftClaims(ctx, root, ref, storage), lease.removeLock()); cleanupErr != nil {
					return result, &OperationError{
						Code:    "send_cleanup_failed",
						Message: fmt.Sprintf("terminal send evidence was found, but stale local claims could not be removed: %v", cleanupErr),
					}
				}
				return result, nil
			}
			if receiptErr != nil {
				var receiptOperation *OperationError
				if !errors.As(receiptErr, &receiptOperation) || receiptOperation.Code != "not_found" {
					return SendResult{}, receiptErr
				}
			}
		}
		if errors.As(err, &operation) && operation.Code == "not_found" {
			err = errors.Join(err, lease.removeLock())
		}
		return SendResult{}, err
	}
	if epoch != "" && draft.restoreEpoch != epoch {
		return SendResult{}, statepaths.ErrRestoreDraft
	}
	if err := requireDraftRevision(ref, request.ExpectedRevision, draft.Revision); err != nil {
		return SendResult{}, err
	}
	if err := validateStoredDraftLimits(draft); err != nil {
		return SendResult{}, err
	}
	if draft.HandoffAttempt != nil {
		return SendResult{}, rejectClaimedDraft(draft)
	}
	if draft.SaveAttempt != nil {
		return SendResult{}, rejectClaimedDraft(draft)
	}
	if err := validateThreadSource(draft.SourceMessageID, draft.SourceReferences); err != nil {
		return SendResult{}, err
	}
	if len(draft.To)+len(draft.CC)+len(draft.BCC) == 0 {
		return SendResult{}, validationError("sending a draft requires at least one recipient")
	}
	if err := validateStoredDraftAddresses(draft); err != nil {
		return SendResult{}, err
	}
	if draft.SendAttempt != nil {
		if err := requireDraftRevision(ref, request.ExpectedRevision, draft.SendAttempt.DraftRevision); err != nil {
			return SendResult{}, err
		}
		return replaySendAttempt(ctx, lease, root, ref, draft.restoreEpoch, *draft.SendAttempt)
	}
	if receipt, receiptErr := readActiveSendReceipt(ctx, root, ref, storage); receiptErr != nil {
		var operation *OperationError
		if !errors.As(receiptErr, &operation) || operation.Code != "not_found" {
			return SendResult{}, receiptErr
		}
	} else if receipt != nil {
		if epoch != "" && receipt.restoreEpoch != epoch {
			return SendResult{}, statepaths.ErrRestoreDraft
		}
		if err := requireDraftRevision(ref, request.ExpectedRevision, receipt.DraftRevision); err != nil {
			return SendResult{}, err
		}
		result := resultForReceipt(*receipt)
		if cleanupErr := discardDraftFiles(ctx, lease, root, ref); cleanupErr != nil {
			return result, &OperationError{
				Code:    "send_cleanup_failed",
				Message: fmt.Sprintf("terminal send evidence was found, but the duplicate local draft could not be removed: %v", cleanupErr),
			}
		}
		result.DraftRetained = false
		return result, nil
	}
	if draft.Kind == DraftKindNew && strings.TrimSpace(draft.From) == "" {
		return SendResult{}, validationError("sending a new draft requires an explicit from address")
	}
	if draft.Kind == DraftKindForward && len(draft.To)+len(draft.CC)+len(draft.BCC) == 0 {
		return SendResult{}, validationError("sending a forward draft requires at least one explicit recipient")
	}
	if err := s.send.available(); err != nil {
		return SendResult{}, err
	}
	route, err := s.draftSubmitRoute(ctx, draft)
	if err != nil {
		return SendResult{}, err
	}
	if err := s.send.CheckMutationLock(ctx, route.sent); err != nil {
		return SendResult{}, err
	}
	messageID, err := newMessageID(route.sender)
	if err != nil {
		return SendResult{}, err
	}
	envelopeRecipients, err := draftEnvelopeRecipients(draft)
	if err != nil {
		return SendResult{}, err
	}
	message, err := composeDraftSpool(ctx, draft, messageID, &spoolPlacement{storage: storage, ref: ref})
	if err != nil {
		return SendResult{}, err
	}
	defer func() {
		if err := message.Remove(); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if route.profile == nil {
		password, err := s.loadDraftSendPassword(ctx, route.sender, route.credential)
		if err != nil {
			return SendResult{}, err
		}
		route.submit.Password, route.sent.Password = password, password
	}
	mimeFingerprint, err := draftMIMEFingerprintForDecisions(draft, message.attachmentMIME)
	if err != nil {
		return SendResult{}, err
	}
	if err := recoverUnclaimedAcceptedMessageSpool(ctx, root, ref, storage); err != nil {
		return SendResult{}, err
	}
	recoverySpool, err := persistAcceptedMessageSpool(ctx, root, ref, message, storage)
	if err != nil {
		return SendResult{}, &OperationError{
			Code:    "send_recovery_spool_persist_failed",
			Message: fmt.Sprintf("the composed message could not be retained before SMTP submission; SMTP was not contacted: %v", err),
			Err:     err,
		}
	}
	if s.afterSendRecoverySpoolPublished != nil {
		s.afterSendRecoverySpoolPublished(message)
	}
	if route.profile != nil {
		if err := route.profile.Verify(ctx); err != nil {
			return SendResult{}, errors.Join(err, recoverUnclaimedAcceptedMessageSpool(ctx, root, ref, storage))
		}
	}
	attempt, err := beginSendAttempt(sendAttemptOptions{
		Root:                root,
		Ref:                 ref,
		Storage:             storage,
		DraftRevision:       draft.Revision,
		MessageID:           messageID,
		EnvelopeFingerprint: framedEnvelopeFingerprint(draft, messageID),
		EnvelopePolicy:      envelopeFingerprintVersionV2,
		MIMEFingerprint:     mimeFingerprint,
		MIMEPolicy:          semanticMIMEFingerprintVersionV2,
		MIMEAttachments:     message.attachmentMIME,
		RecoverySpool:       recoverySpool,
		RecoveryIdentity:    route.recovery,
	})
	if err != nil {
		cleanupErr := recoverUnclaimedAcceptedMessageSpool(ctx, root, ref, storage)
		return SendResult{}, errors.Join(err, cleanupErr)
	}
	submitEvidence, submissionAccepted, submissionErr := submitComposedMessage(
		ctx,
		s.send.Submitter,
		route.submit,
		route.sender, envelopeRecipients, message,
	)
	if submissionErr != nil && !submissionAccepted {
		if submissionCause, ok := errors.AsType[*transport.SubmissionError](submissionErr); ok {
			attempt.InvocationStarted = true
			attempt.Transport = &TransportEvidence{
				MessageID:       attempt.MessageID,
				SubmissionStage: submissionCause.Stage,
			}
			attempt.Outcome = SendOutcomeUnknown
			attempt.UpdatedAt = time.Now().UTC()
			result = resultForAttempt(ref, attempt, true)
			if stateErr := replaceSendAttempt(ctx, root, ref, attempt, storage); stateErr != nil {
				return result, &OperationError{
					Code:    "send_state_unknown",
					Message: fmt.Sprintf("SMTP submission outcome is unknown and its local state could not be retained safely: %v", stateErr),
				}
			}
			return result, submissionErr
		}
		// The server never accepted the message, so the claim can be
		// released and a later send may retry the submission.
		if cleanupErr := removeSendAttempt(ctx, root, ref, storage); cleanupErr != nil {
			result = resultForAttempt(ref, attempt, true)
			return result, &OperationError{
				Code:    "send_state_cleanup_failed",
				Message: fmt.Sprintf("send was rejected, but its local claim could not be cleared: %v", cleanupErr),
			}
		}
		return SendResult{}, submissionErr
	}
	attempt.InvocationStarted = true
	attempt.AcceptedByMail = true
	attempt.Transport = &TransportEvidence{
		ServerResponse:     submitEvidence.ServerResponse,
		MessageID:          attempt.MessageID,
		SubmissionAccepted: true,
	}
	attempt.Outcome = SendOutcomeMirrorPending
	if route.profile != nil {
		attempt.UpdatedAt = time.Now().UTC()
		if err := replaceSendAttempt(ctx, root, ref, attempt, storage); err != nil {
			return resultForAttempt(ref, attempt, true), joinSubmissionError(submissionErr, &OperationError{
				Code: "send_state_unknown", Message: "SMTP acceptance could not be recorded safely", Err: err,
			})
		}
		result, err := s.completeSentMirror(ctx, lease, root, ref, draft, attempt, *route.profile, false)
		return result, joinSubmissionError(submissionErr, err)
	}
	if err := persistMirrorAttemptBeforeDispatch(ctx, root, ref, &attempt, storage); err != nil {
		return resultForAttempt(ref, attempt, true), joinSubmissionError(submissionErr, &OperationError{
			Code:    "send_state_unknown",
			Message: fmt.Sprintf("SMTP submission was accepted, but the Sent-copy state could not be armed safely: %v", err),
		})
	}
	result = resultForAttempt(ref, attempt, true)
	appendEvidence, err := mirrorComposedMessage(
		ctx,
		s.send.Mirror,
		route.sent,
		message,
		attempt.MessageID,
	)
	if err != nil {
		attempt.Transport.MirrorOutcomeUnknown = mirrorOutcomeUnknown(err)
		attempt.UpdatedAt = time.Now().UTC()
		if stateErr := replaceSendAttempt(ctx, root, ref, attempt, storage); stateErr != nil {
			result = resultForAttempt(ref, attempt, true)
			return result, joinSubmissionError(submissionErr, &OperationError{
				Code:    "send_state_unknown",
				Message: fmt.Sprintf("Sent mirroring failed, but its local outcome could not be recorded safely: %v", stateErr),
			})
		}
		result = resultForAttempt(ref, attempt, true)
		// The submission was accepted, so the send itself is never retried;
		// the claim stays reconcilable and only the mirror may be retried.
		return result, joinSubmissionError(submissionErr, mirrorPendingError(err))
	}
	attempt.SentStoreObserved = true
	attempt.Transport.MirrorMailbox = appendEvidence.Mailbox
	attempt.Transport.MirrorUIDValidity = appendEvidence.UIDValidity
	attempt.Transport.MirrorUID = appendEvidence.UID
	attempt.Transport.MirrorRef = s.sentCopyRef(ctx, attempt, appendEvidence.Listed, appendEvidence.UIDValidity, appendEvidence.UID)
	attempt.Transport.MirrorAppended = appendEvidence.Appended
	attempt.Transport.MirrorOutcomeUnknown = false
	attempt.Outcome = SendOutcomeSent
	attempt.UpdatedAt = time.Now().UTC()
	result = resultForAttempt(ref, attempt, true)
	if err := replaceSendAttempt(ctx, root, ref, attempt, storage); err != nil {
		return result, joinSubmissionError(submissionErr, &OperationError{
			Code:    "send_outcome_unknown",
			Message: fmt.Sprintf("the message was sent and mirrored, but its local send state could not be recorded safely: %v", err),
		})
	}
	result, finishErr := finishObservedSend(ctx, lease, root, ref, draft.restoreEpoch, attempt, false)
	return result, joinSubmissionError(submissionErr, finishErr)
}

func (s *Service) adoptObservedSentMessage(
	ctx context.Context,
	lease *draftLease,
	root string,
	ref string,
	draft Draft,
	attempt SendAttempt,
	imap transport.ImapOperator,
	cfg transport.ImapConfig,
	sentMailbox transport.MailboxInfo,
	uid uint32,
	uidValidity uint32,
	matchCount int,
	appended, reconciled bool,
) (SendResult, error) {
	result := resultForReconcile(ref, attempt)
	if matchCount > 1 {
		return result, unverifiableSendError(attempt, draft,
			fmt.Sprintf("the Sent mailbox contains %d messages with the claimed Message-ID", matchCount))
	}
	if uid == 0 || matchCount != 1 {
		return result, &OperationError{
			Code:    "send_reconcile_unavailable",
			Message: "the Sent Message-ID match did not include a usable UID",
		}
	}
	source, size, fetchErr := fetchSentMessageSource(ctx, imap, cfg, sentMailbox.WireName, uid, uidValidity)
	if fetchErr != nil {
		return result, mirrorPendingError(fetchErr)
	}
	if identityErr := verifyFetchedSentIdentity(ctx, source, size, draft, attempt); identityErr != nil {
		return result, identityErr
	}
	attempt.SentStoreObserved = true
	attempt.Transport.MirrorMailbox = sentMailbox.WireName
	attempt.Transport.MirrorUIDValidity = uidValidity
	attempt.Transport.MirrorUID = uid
	attempt.Transport.MirrorRef = s.sentCopyRef(ctx, attempt, &sentMailbox, uidValidity, uid)
	attempt.Transport.MirrorAppended = appended
	attempt.Transport.MirrorAttempted = true
	attempt.Transport.MirrorOutcomeUnknown = false
	attempt.Outcome = SendOutcomeSent
	attempt.UpdatedAt = time.Now().UTC()
	result = resultForReconcile(ref, attempt)
	if stateErr := replaceSendAttempt(ctx, root, ref, attempt, lease.storage); stateErr != nil {
		return result, &OperationError{
			Code:    "send_reconcile_state_failed",
			Message: fmt.Sprintf("the existing Sent message was verified, but the reconciled state could not be recorded: %v", stateErr),
		}
	}
	return finishObservedSend(ctx, lease, root, ref, draft.restoreEpoch, attempt, reconciled)
}

func fetchSentMessageSource(ctx context.Context, imap transport.ImapOperator, cfg transport.ImapConfig, mailbox string, uid uint32, validity uint32) (io.ReadCloser, int64, error) {
	if streaming, ok := imap.(transport.StreamingFetcher); ok {
		source, size, err := streaming.FetchMessageReader(ctx, cfg, mailbox, uid, validity, maximumAcceptedMessageSpoolBytes)
		if err != nil && source != nil {
			err = errors.Join(err, source.Close())
			return nil, 0, err
		}
		return source, size, err
	}
	raw, err := imap.FetchMessage(ctx, cfg, mailbox, uid, validity, MaximumRawSourceBytes)
	if err != nil {
		return nil, 0, err
	}
	if int64(len(raw)) > MaximumRawSourceBytes {
		return nil, 0, &OperationError{Code: "send_identity_unreadable", Message: "the legacy Sent FETCH exceeds the bounded byte-source limit"}
	}
	return io.NopCloser(bytes.NewReader(raw)), int64(len(raw)), nil
}

func mirrorOutcomeUnknownError(attempt SendAttempt) error {
	return &OperationError{
		Code: "send_mirror_outcome_unknown",
		Message: fmt.Sprintf(
			"the Sent APPEND outcome for %s is unknown and no matching message is currently provable; automatic APPEND retry is forbidden",
			attempt.MessageID,
		),
	}
}

type SendReconciler interface {
	ReconcileSend(ctx context.Context, draft Draft, attempt SendAttempt) (SendEvidence, error)
}

func (s *Service) ReconcileDraft(ctx context.Context, ref string) (result SendResult, resultErr error) {
	return s.reconcileDraft(ctx, ref, false)
}

// ObserveDraftSend can authenticate to the recorded IMAP destination and check
// an exact Sent copy. It leaves receipts, claims, draft state and spool intact.
func (s *Service) ObserveDraftSend(ctx context.Context, ref string) (SendResult, error) {
	return s.reconcileDraft(ctx, ref, true)
}

// draftHasLeasedState reports whether ref has a draft document or a send claim,
// the state a lease protects. A pure lookup without either needs no lease, so
// it creates no lock file; a draft created afterwards is ordered after it.
func draftHasLeasedState(root string, ref string) (bool, error) {
	if _, err := draftPath(root, ref); err != nil {
		return false, err
	}
	for _, name := range []string{ref + ".json", ref + ".send-claim"} {
		_, err := os.Lstat(filepath.Join(root, name))
		if err == nil {
			return true, nil
		}
		if !os.IsNotExist(err) {
			return false, fmt.Errorf("inspect draft state: %w", err)
		}
	}
	return false, nil
}

// observeUnleasedSendReceipt answers an observation for a ref without a draft
// or claim from its retained receipt, read without a lease like
// GetSendReceipt.
func observeUnleasedSendReceipt(ctx context.Context, root string, ref string) (SendResult, error) {
	receipt, err := readSendReceipt(ctx, root, ref)
	if err != nil {
		return SendResult{}, classifyDraftContextError(ctx, err, "reconcile")
	}
	if receipt == nil {
		return SendResult{}, &OperationError{Code: "not_found", Message: "draft not found"}
	}
	result := resultForReceipt(*receipt)
	result.Reconciled = true
	return result, nil
}

func (s *Service) reconcileDraft(ctx context.Context, ref string, observeOnly bool) (result SendResult, resultErr error) {
	if err := draftContextError(ctx, "reconcile"); err != nil {
		return SendResult{}, err
	}
	// Without a draft directory there is neither a draft nor a receipt to
	// reconcile; the directory is not created for this.
	root, err := s.readableDraftRoot(ctx, ref)
	if err != nil {
		return SendResult{}, err
	}
	if observeOnly {
		leased, err := draftHasLeasedState(root, ref)
		if err != nil {
			return SendResult{}, err
		}
		if !leased {
			return observeUnleasedSendReceipt(ctx, root, ref)
		}
	}
	lockContext, cancelLock := draftLockContext(ctx)
	defer cancelLock()
	lease, err := acquireDraftLease(lockContext, root, ref)
	if err != nil {
		return SendResult{}, classifyDraftContextError(ctx, err, "reconcile")
	}
	storage := lease.storage
	defer func() { resultErr = errors.Join(resultErr, lease.release()) }()
	if err := draftContextError(ctx, "reconcile"); err != nil {
		return SendResult{}, err
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return SendResult{}, err
	}
	var draft Draft
	if observeOnly || epoch != "" {
		draft, err = readDraftFileWithObserver(ctx, root, ref, nil, storage)
	} else {
		draft, err = readDraftForMutation(ctx, lease, root, ref)
	}
	err = classifyDraftContextError(ctx, err, "reconcile")
	if observeOnly {
		if err != nil {
			var operation *OperationError
			if !errors.As(err, &operation) || operation.Code != "not_found" {
				return SendResult{}, err
			}
		}
		receipt, receiptErr := readSendReceipt(ctx, root, ref, storage)
		if receiptErr != nil {
			return SendResult{}, receiptErr
		}
		if receipt != nil {
			result := resultForReceipt(*receipt)
			result.Reconciled, result.DraftRetained = true, draft.Ref != ""
			return result, nil
		}
		if err != nil {
			// The draft disappeared between the state check and the lease;
			// the lock this lease created is removed through the lease.
			return SendResult{}, errors.Join(err, lease.removeLock())
		}
		if draft.SendAttempt == nil {
			return SendResult{}, &OperationError{Code: "send_reconcile_unavailable", Message: "draft has no send attempt to observe"}
		}
		// Observation never finalizes claim, draft or spool, so the result is
		// not reconciled even when the exact Sent copy was confirmed.
		result, err := s.reconcileUnknownViaImap(ctx, lease, root, ref, draft, *draft.SendAttempt, true)
		result.Reconciled = false
		return result, err
	}
	if err != nil {
		var operation *OperationError
		if errors.As(err, &operation) && operation.Code == "not_found" {
			receipt, receiptErr := readActiveSendReceipt(ctx, root, ref, storage)
			if receiptErr == nil && receipt != nil {
				if epoch != "" && receipt.restoreEpoch != epoch {
					return SendResult{}, statepaths.ErrRestoreDraft
				}
				result := resultForReceipt(*receipt)
				result.Reconciled = true
				if cleanupErr := errors.Join(removeDraftClaims(ctx, root, ref, storage), lease.removeLock()); cleanupErr != nil {
					return result, &OperationError{
						Code:    "send_cleanup_failed",
						Message: fmt.Sprintf("terminal send evidence was found, but stale local claims could not be removed: %v", cleanupErr),
					}
				}
				return result, nil
			}
			if receiptErr != nil {
				var receiptOperation *OperationError
				if !errors.As(receiptErr, &receiptOperation) || receiptOperation.Code != "not_found" {
					return SendResult{}, receiptErr
				}
			}
			if epoch != "" {
				err = errors.Join(err, lease.removeLock())
			}
		}
		return SendResult{}, err
	}
	if epoch != "" && draft.restoreEpoch != epoch {
		return s.reconcileRestoredSend(ctx, lease, root, ref, draft, epoch)
	}
	if draft.SendAttempt == nil {
		if receipt, receiptErr := readActiveSendReceipt(ctx, root, ref, storage); receiptErr != nil {
			return SendResult{}, receiptErr
		} else if receipt != nil {
			if epoch != "" && receipt.restoreEpoch != epoch {
				return SendResult{}, statepaths.ErrRestoreDraft
			}
			result := resultForReceipt(*receipt)
			result.Reconciled = true
			if cleanupErr := discardDraftFiles(ctx, lease, root, ref); cleanupErr != nil {
				return result, &OperationError{
					Code:    "send_cleanup_failed",
					Message: fmt.Sprintf("terminal send evidence was found, but the duplicate local draft could not be removed: %v", cleanupErr),
				}
			}
			result.DraftRetained = false
			return result, nil
		}
		return SendResult{}, &OperationError{Code: "send_reconcile_unavailable", Message: "draft has no send attempt to reconcile"}
	}
	attempt := *draft.SendAttempt
	if attempt.Outcome == SendOutcomeObserved || attempt.Outcome == SendOutcomeSent {
		result, err := replaySendAttempt(ctx, lease, root, ref, draft.restoreEpoch, attempt)
		result.Reconciled = true
		return result, err
	}
	if attempt.Outcome == SendOutcomeMirrorPending {
		return s.reconcileMirrorPending(ctx, lease, root, ref, draft, attempt)
	}
	if attempt.ObservationBaseline == nil {
		if attempt.Outcome != SendOutcomeUnknown || attempt.MessageID == "" {
			return resultForReconcile(ref, attempt), &OperationError{
				Code: "send_reconcile_unavailable",
				Message: fmt.Sprintf(
					"send attempt from %s carries no Message-ID and predates durable store observation; it remains blocked and must not be retried",
					attempt.StartedAt.Format(time.RFC3339),
				),
			}
		}
		return s.reconcileUnknownViaImap(ctx, lease, root, ref, draft, attempt, false)
	}
	reconciler, ok := s.gateway.(SendReconciler)
	if !ok {
		return resultForReconcile(ref, attempt), &OperationError{
			Code: "send_reconcile_unavailable", Message: "the selected Mail backend cannot reconcile send outcomes safely",
		}
	}
	evidence, err := reconciler.ReconcileSend(ctx, draft, attempt)
	if err != nil {
		return resultForReconcile(ref, attempt), err
	}
	if evidence.SentStoreObserved && evidence.ObservedMessageRef != "" {
		attempt.InvocationStarted = true
		attempt.AcceptedByMail = true
		attempt.SentStoreObserved = true
		attempt.ObservedMessageRef = evidence.ObservedMessageRef
		attempt.Outcome = SendOutcomeObserved
		attempt.UpdatedAt = time.Now().UTC()
		result := resultForReconcile(ref, attempt)
		if err := replaceSendAttempt(ctx, root, ref, attempt, lease.storage); err != nil {
			return result, &OperationError{
				Code:    "send_reconcile_state_failed",
				Message: fmt.Sprintf("the Sent copy was observed, but the reconciled state could not be recorded: %v", err),
			}
		}
		return finishObservedSend(ctx, lease, root, ref, draft.restoreEpoch, attempt, true)
	}
	result = resultForReconcile(ref, attempt)
	if attempt.Outcome == SendOutcomeAccepted {
		return result, &OperationError{
			Code:    "send_not_observed",
			Message: "Mail.app accepted the send request, but SMTP submission and an exact Sent copy are still not evidenced; the draft is retained and retries remain blocked",
		}
	}
	return result, &OperationError{
		Code:    "send_outcome_unknown",
		Message: "the sent store still does not prove this send; the draft is retained and retries remain blocked",
	}
}

// reconcileUnknownViaImap resolves a crash-stranded unknown claim: the claim
// carries the Message-ID and envelope fingerprint written before submission,
// so the Sent mailbox can be searched over IMAP without store observation.
// Absence in Sent never proves non-delivery (APPEND may still crash), so the
// claim stays unknown and automatic retries remain blocked.
func (s *Service) reconcileUnknownViaImap(
	ctx context.Context,
	lease *draftLease,
	root string,
	ref string,
	draft Draft,
	attempt SendAttempt,
	observeOnly bool,
) (SendResult, error) {
	sentCopy, err := s.observeExactSentCopy(ctx, draft, attempt)
	if err != nil {
		return resultForReconcile(ref, attempt), err
	}
	if observeOnly {
		result := resultForReconcile(ref, attempt)
		result.SentStoreObserved, result.SentCopyObserved, result.SentRef = true, true, sentCopy.ref
		return result, nil
	}
	return finalizeObservedSentCopy(ctx, lease, root, ref, draft.restoreEpoch, attempt, sentCopy)
}

// reconcileRestoredSend finishes a historical draft's open send claim only
// when IMAP proves the exact Sent copy. It never submits SMTP or appends to
// Sent; any other outcome keeps the restore quarantine and changes no file.
func (s *Service) reconcileRestoredSend(
	ctx context.Context,
	lease *draftLease,
	root string,
	ref string,
	draft Draft,
	epoch string,
) (SendResult, error) {
	if draft.SendAttempt == nil || draft.SendAttempt.MessageID == "" {
		return SendResult{}, statepaths.ErrRestoreDraft
	}
	attempt := *draft.SendAttempt
	sentCopy, err := s.observeExactSentCopy(ctx, draft, attempt)
	if err != nil {
		return SendResult{}, errors.Join(statepaths.ErrRestoreDraft, err)
	}
	// The receipt belongs to the active recovery epoch, so the current store
	// keeps it as terminal evidence.
	return finalizeObservedSentCopy(ctx, lease, root, ref, epoch, attempt, sentCopy)
}

// observedSentCopy locates the verified Sent copy of a claimed submission; ref
// is its server ref, see sentCopyRef.
type observedSentCopy struct {
	mailbox     string
	uidValidity uint32
	uid         uint32
	ref         string
}

// observeExactSentCopy proves over IMAP that the Sent mailbox holds exactly one
// message with the claim's Message-ID and exact content. It changes no state.
func (s *Service) observeExactSentCopy(ctx context.Context, draft Draft, attempt SendAttempt) (observedSentCopy, error) {
	if attempt.EnvelopeFingerprint != envelopeFingerprintForAttempt(draft, attempt) {
		return observedSentCopy{}, &OperationError{
			Code:    "send_fingerprint_mismatch",
			Message: "the draft no longer matches the claimed send envelope; reconciliation is blocked and retries remain forbidden",
		}
	}
	if strings.TrimSpace(attempt.MIMEFingerprint) == "" {
		return observedSentCopy{}, &OperationError{
			Code:    "send_identity_unverifiable",
			Message: "the retained send claim has no versioned MIME fingerprint; reconciliation cannot prove the exact content",
		}
	}
	if err := s.send.available(); err != nil {
		return observedSentCopy{}, err
	}
	imap := s.send.ImapClient()
	if imap == nil {
		return observedSentCopy{}, &OperationError{
			Code:    "send_transport_unavailable",
			Message: "direct send transport has no IMAP operator; reconciliation over the Sent mailbox is unavailable",
		}
	}
	route, err := s.resolveRecoveryRoute(ctx, draft, attempt)
	if err != nil {
		return observedSentCopy{}, err
	}
	cfg := route.Sent
	sentMailbox, resolveErr := resolveAttemptSentMailbox(ctx, imap, route)
	if resolveErr != nil {
		if transport.IsSentMailboxNotFound(resolveErr) {
			return observedSentCopy{}, unverifiableSendError(attempt, draft, "no Sent mailbox found on the IMAP server")
		}
		return observedSentCopy{}, resolveErr
	}
	sentBox := sentMailbox.WireName
	uid, uidValidity, matchCount, err := imap.SearchUID(ctx, cfg, sentBox, attempt.MessageID)
	if err != nil && !transport.IsMessageNotFound(err) {
		return observedSentCopy{}, err
	}
	if cfg.SentMailbox != "" && uid != 0 && uidValidity != cfg.SentUIDValidity {
		return observedSentCopy{}, unverifiableSendError(attempt, draft, "the Sent mailbox generation changed during observation")
	}
	if matchCount > 1 {
		return observedSentCopy{}, unverifiableSendError(attempt, draft,
			fmt.Sprintf("the Sent mailbox contains %d messages with the claimed Message-ID", matchCount))
	}
	if uid == 0 || matchCount != 1 {
		return observedSentCopy{}, unverifiableSendError(attempt, draft, "the Sent mailbox contains no message with the claimed Message-ID")
	}
	source, size, fetchErr := fetchSentMessageSource(ctx, imap, cfg, sentBox, uid, uidValidity)
	if fetchErr != nil {
		return observedSentCopy{}, fetchErr
	}
	if identityErr := verifyFetchedSentIdentity(ctx, source, size, draft, attempt); identityErr != nil {
		return observedSentCopy{}, identityErr
	}
	return observedSentCopy{mailbox: sentBox, uidValidity: uidValidity, uid: uid,
		ref: s.sentCopyRef(ctx, attempt, &sentMailbox, uidValidity, uid)}, nil
}

// finalizeObservedSentCopy records the verified Sent copy and retires the
// claim, draft and spool behind a receipt in the given restore epoch.
func finalizeObservedSentCopy(ctx context.Context, lease *draftLease, root, ref, epoch string, attempt SendAttempt, sentCopy observedSentCopy) (SendResult, error) {
	attempt.InvocationStarted = true
	attempt.AcceptedByMail = true
	attempt.SentStoreObserved = true
	attempt.Outcome = SendOutcomeSent
	attempt.Transport = &TransportEvidence{
		MessageID: attempt.MessageID, MirrorMailbox: sentCopy.mailbox,
		MirrorUIDValidity: sentCopy.uidValidity, MirrorUID: sentCopy.uid, MirrorRef: sentCopy.ref,
	}
	attempt.UpdatedAt = time.Now().UTC()
	result := resultForReconcile(ref, attempt)
	result.Reconciled = true
	if err := replaceSendAttempt(ctx, root, ref, attempt, lease.storage); err != nil {
		return result, &OperationError{
			Code:    "send_reconcile_state_failed",
			Message: fmt.Sprintf("the Sent copy was located over IMAP, but the reconciled state could not be recorded: %v", err),
		}
	}
	return finishObservedSend(ctx, lease, root, ref, epoch, attempt, true)
}

// unverifiableSendError turns an unreconcilable unknown claim into an
// actionable typed error: Message-ID, attempt start, recipients, and manual
// remediation, without ever unlocking automatic retries.
func unverifiableSendError(attempt SendAttempt, draft Draft, finding string) error {
	recipients, err := draftEnvelopeRecipients(draft)
	if err != nil {
		recipients = draftRecipientValues(draft)
	}
	return &OperationError{
		Code: "send_outcome_unverifiable",
		Message: fmt.Sprintf(
			"send outcome unknown: %s (Message-ID %s, started %s, recipients %s); SMTP submission and recipient delivery are unverified; verify the message in the Sent or spam folder manually, or discard the draft to stop reconciliation",
			finding, attempt.MessageID, attempt.StartedAt.Format(time.RFC3339),
			strings.Join(recipients, ", "),
		),
	}
}

func resultForReconcile(ref string, attempt SendAttempt) SendResult {
	result := resultForAttempt(ref, attempt, true)
	result.Reconciled = true
	return result
}

// reconcileMirrorPending finishes a direct send whose SMTP submission was
// accepted but whose Sent-mailbox mirror did not complete. It retries only a
// mirror with a known failed APPEND; an unknown APPEND outcome is searched and
// verified but never replayed.
func (s *Service) reconcileMirrorPending(
	ctx context.Context,
	lease *draftLease,
	root string,
	ref string,
	draft Draft,
	attempt SendAttempt,
) (result SendResult, resultErr error) {
	result = resultForReconcile(ref, attempt)
	if attempt.Transport == nil || strings.TrimSpace(attempt.Transport.MessageID) == "" {
		return result, &OperationError{
			Code:    "send_reconcile_unavailable",
			Message: "the send attempt carries no Message-ID; the Sent mirror cannot be completed safely",
		}
	}
	if strings.TrimSpace(attempt.MIMEFingerprint) == "" {
		return result, &OperationError{
			Code:    "send_identity_unverifiable",
			Message: "the retained send claim has no versioned MIME fingerprint; Sent adoption and mirror retry are blocked",
		}
	}
	if s.send.Mirror == nil || (s.send.Credentials == nil && s.send.ResolveProfile == nil) {
		return result, &OperationError{
			Code:    "send_transport_unavailable",
			Message: "direct SMTP send is unavailable because no send transport is configured",
		}
	}
	route, err := s.resolveRecoveryRoute(ctx, draft, attempt)
	if err != nil {
		return result, err
	}
	return s.completeSentMirror(ctx, lease, root, ref, draft, attempt, route, true)
}

func (s *Service) completeSentMirror(ctx context.Context, lease *draftLease, root, ref string, draft Draft,
	attempt SendAttempt, route ProfileSendRoute, reconciled bool) (SendResult, error) {
	if route.LockAccount == nil {
		return s.settleSentMirror(ctx, lease, root, ref, draft, attempt, route, reconciled)
	}
	result := resultForAttempt(ref, attempt, true)
	err := route.LockAccount(ctx, func() error {
		var err error
		result, err = s.settleSentMirror(ctx, lease, root, ref, draft, attempt, route, reconciled)
		return err
	})
	if waiting, ok := errors.AsType[*statepaths.AccountOwnerWaitError](err); ok {
		// Account contention occurred after SMTP acceptance. Retain the
		// durable attempt and make only Sent reconciliation replayable.
		err = &OperationError{Code: "send_mirror_pending", DraftRef: ref,
			Message: "SMTP submission was accepted and the Sent copy is pending: " + waiting.Error()}
	}
	result.Reconciled = reconciled
	return result, err
}

func (s *Service) settleSentMirror(ctx context.Context, lease *draftLease, root, ref string, draft Draft,
	attempt SendAttempt, route ProfileSendRoute, reconciled bool) (result SendResult, resultErr error) {
	defer func() { result.Reconciled = reconciled }()
	result = resultForAttempt(ref, attempt, true)
	if err := ctx.Err(); err != nil {
		return result, err
	}
	outcomeUnknown := attempt.Transport.MirrorOutcomeUnknown
	imap := s.send.ImapClient()
	sentConfig, sentMailbox := route.Sent, route.SentMailbox
	if imap != nil {
		if sentConfig.SentMailbox == "" {
			mailboxes, listErr := imap.ListMailboxes(ctx, sentConfig)
			if listErr != nil {
				return result, mirrorPendingError(listErr)
			}
			var resolveErr error
			sentMailbox, resolveErr = transport.ResolveSentMailboxInfo(mailboxes)
			if resolveErr != nil {
				if transport.IsSentMailboxNotFound(resolveErr) {
					return result, &OperationError{Code: "send_reconcile_unavailable", Message: "no Sent mailbox is available to verify the accepted message before mirroring"}
				}
				return result, resolveErr
			}
		}
		uid, uidValidity, matchCount, searchErr := imap.SearchUID(
			ctx,
			sentConfig,
			sentMailbox.WireName,
			attempt.MessageID,
		)
		if searchErr != nil && !transport.IsMessageNotFound(searchErr) {
			return result, mirrorPendingError(searchErr)
		}
		if matchCount > 1 {
			return result, unverifiableSendError(attempt, draft,
				fmt.Sprintf("the Sent mailbox contains %d messages with the claimed Message-ID", matchCount))
		}
		if uid != 0 && matchCount == 1 {
			if sentConfig.SentMailbox != "" && uidValidity != sentConfig.SentUIDValidity {
				return result, unverifiableSendError(attempt, draft, "the Sent mailbox generation changed during observation")
			}
			return s.adoptObservedSentMessage(
				ctx,
				lease,
				root,
				ref,
				draft,
				attempt,
				imap,
				sentConfig,
				sentMailbox,
				uid,
				uidValidity,
				matchCount,
				false, reconciled,
			)
		}
	}
	if outcomeUnknown {
		return result, mirrorOutcomeUnknownError(attempt)
	}
	message, err := openAcceptedMessageSpool(ctx, ref, attempt, lease.storage)
	if err != nil {
		return result, err
	}
	if err := persistMirrorAttemptBeforeDispatch(ctx, root, ref, &attempt, lease.storage); err != nil {
		return resultForReconcile(ref, attempt), &OperationError{
			Code:    "send_reconcile_state_failed",
			Message: fmt.Sprintf("the Sent mirror attempt could not be armed safely: %v", err),
		}
	}
	appendEvidence, err := mirrorComposedMessage(
		ctx,
		s.send.Mirror,
		sentConfig,
		message,
		attempt.MessageID,
	)
	if err != nil {
		attempt.Transport.MirrorOutcomeUnknown = mirrorOutcomeUnknown(err)
		attempt.UpdatedAt = time.Now().UTC()
		result = resultForReconcile(ref, attempt)
		if stateErr := replaceSendAttempt(ctx, root, ref, attempt, lease.storage); stateErr != nil {
			return result, &OperationError{
				Code:    "send_reconcile_state_failed",
				Message: fmt.Sprintf("Sent mirroring failed, but its outcome could not be recorded safely: %v", stateErr),
			}
		}
		return result, mirrorPendingError(err)
	}
	owned := appendEvidence.Appended && appendEvidence.AppendUID && appendEvidence.UID != 0 &&
		sentConfig.SentMailbox != "" && appendEvidence.Mailbox == sentConfig.SentMailbox &&
		appendEvidence.UIDValidity != 0 && appendEvidence.UIDValidity == sentConfig.SentUIDValidity
	if imap != nil && !owned {
		uid, uidValidity, matchCount, searchErr := imap.SearchUID(
			ctx,
			sentConfig,
			sentMailbox.WireName,
			attempt.MessageID,
		)
		if searchErr != nil && !transport.IsMessageNotFound(searchErr) {
			return result, mirrorPendingError(searchErr)
		}
		if matchCount > 0 {
			if sentConfig.SentMailbox != "" && uidValidity != sentConfig.SentUIDValidity {
				return result, unverifiableSendError(attempt, draft, "the Sent mailbox generation changed after APPEND")
			}
			return s.adoptObservedSentMessage(
				ctx,
				lease,
				root,
				ref,
				draft,
				attempt,
				imap,
				sentConfig,
				sentMailbox,
				uid,
				uidValidity,
				matchCount,
				appendEvidence.Appended && appendEvidence.UID == uid && appendEvidence.UIDValidity == uidValidity && sentConfig.SentMailbox != "",
				reconciled,
			)
		}
		return result, mirrorOutcomeUnknownError(attempt)
	}
	listed := appendEvidence.Listed
	if listed == nil && sentConfig.SentMailbox != "" {
		listed = &sentMailbox
	}
	attempt.SentStoreObserved = true
	attempt.Transport.MirrorMailbox = appendEvidence.Mailbox
	attempt.Transport.MirrorUIDValidity = appendEvidence.UIDValidity
	attempt.Transport.MirrorUID = appendEvidence.UID
	attempt.Transport.MirrorRef = s.sentCopyRef(ctx, attempt, listed, appendEvidence.UIDValidity, appendEvidence.UID)
	attempt.Transport.MirrorAppended = appendEvidence.Appended
	attempt.Transport.MirrorOutcomeUnknown = false
	attempt.Outcome = SendOutcomeSent
	attempt.UpdatedAt = time.Now().UTC()
	result = resultForReconcile(ref, attempt)
	if err := replaceSendAttempt(ctx, root, ref, attempt, lease.storage); err != nil {
		return result, &OperationError{
			Code:    "send_reconcile_state_failed",
			Message: fmt.Sprintf("the Sent copy was mirrored, but the reconciled state could not be recorded: %v", err),
		}
	}
	return finishObservedSend(ctx, lease, root, ref, draft.restoreEpoch, attempt, reconciled)
}

// resolveAttemptSentMailbox returns the Sent mailbox that the route pins, or
// the one the server lists.
func resolveAttemptSentMailbox(ctx context.Context, imap transport.ImapOperator, route ProfileSendRoute) (transport.MailboxInfo, error) {
	if route.Sent.SentMailbox != "" {
		return route.SentMailbox, nil
	}
	mailboxes, err := imap.ListMailboxes(ctx, route.Sent)
	if err != nil {
		return transport.MailboxInfo{}, err
	}
	return transport.ResolveSentMailboxInfo(mailboxes)
}

func persistMirrorAttemptBeforeDispatch(ctx context.Context, root string, ref string, attempt *SendAttempt, storage *draftStorage) error {
	if attempt == nil || attempt.Transport == nil {
		return errors.New("send attempt has no transport evidence")
	}
	mirrorAttemptID, err := newMirrorAttemptID()
	if err != nil {
		return err
	}
	attempt.Transport.MirrorAttemptID = mirrorAttemptID
	attempt.Transport.MirrorAttempted = true
	attempt.Transport.MirrorOutcomeUnknown = true
	attempt.UpdatedAt = time.Now().UTC()
	return replaceSendAttempt(ctx, root, ref, *attempt, storage)
}

func mirrorOutcomeUnknown(err error) bool {
	return transport.IsMirrorOutcomeUncertain(err)
}

// envelopeFingerprint identifies the exact claimed envelope: Message-ID,
// sender, recipients, subject, and body. Draft edits after the claim (or a
// mismatched claim) are detected before reconciliation trusts the claim.
// The fingerprint hashes the immutable draft fields, deliberately NOT the
// composed message bytes: message composition generates fresh random multipart
// boundaries per invocation, so a byte hash would never reproduce at reconcile
// time and would falsely reject legitimate multipart sends.
