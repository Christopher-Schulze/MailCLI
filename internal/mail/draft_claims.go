package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"mailcli/internal/mailref"
)

func rejectClaimedDraft(draft Draft) error {
	if draft.SendAttempt != nil {
		return &OperationError{
			Code: "send_retry_blocked",
			Message: fmt.Sprintf(
				"draft has send attempt %s with outcome %s; inspect it and discard explicitly instead of retrying",
				draft.SendAttempt.ID, draft.SendAttempt.Outcome,
			),
		}
	}
	if draft.SaveAttempt != nil {
		return &OperationError{
			Code:     "draft_save_retry_blocked",
			DraftRef: draft.Ref,
			Message: fmt.Sprintf(
				"draft has legacy native save attempt %s; recover it with `mailcli drafts reconcile --ref %s --json` (reconcile-only), or discard explicitly",
				draft.SaveAttempt.ID, draft.Ref,
			),
		}
	}
	if draft.HandoffAttempt != nil {
		return handoffRetryBlockedError(draft.HandoffAttempt.ID)
	}
	return nil
}

func cloneSendObservationBaseline(value *SendObservationBaseline) *SendObservationBaseline {
	if value == nil {
		return nil
	}
	clone := *value
	clone.SentMailboxIDs = append([]int64(nil), value.SentMailboxIDs...)
	return &clone
}

// sendAttemptOptions carries every field a send claim can record at creation.
// Root and Ref are required; Storage is optional and defaults to storage rooted
// at Root. DraftRevision, Baseline, MessageID, EnvelopeFingerprint,
// MIMEFingerprint, RecoverySpool and RecoveryIdentity are optional evidence
// fields retained verbatim in the claim.
type sendAttemptOptions struct {
	Root                string
	Ref                 string
	Storage             *draftStorage
	DraftRevision       string
	Baseline            *SendObservationBaseline
	MessageID           string
	EnvelopeFingerprint string
	EnvelopePolicy      string
	MIMEFingerprint     string
	MIMEPolicy          string
	MIMEAttachments     []sendAttachmentMIME
	RecoverySpool       *AcceptedMessageSpool
	RecoveryIdentity    *SendRecoveryIdentity
}

func cloneSendAttachmentMIMEs(values []sendAttachmentMIME) []sendAttachmentMIME {
	if len(values) == 0 {
		return nil
	}
	clone := make([]sendAttachmentMIME, len(values))
	copy(clone, values)
	return clone
}

func beginSendAttempt(options sendAttemptOptions) (SendAttempt, error) {
	id, err := newSendAttemptID()
	if err != nil {
		return SendAttempt{}, err
	}
	now := time.Now().UTC()
	attempt := SendAttempt{
		ID: id, StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown,
		DraftRevision:       options.DraftRevision,
		MessageID:           options.MessageID,
		EnvelopeFingerprint: options.EnvelopeFingerprint,
		MIMEFingerprint:     options.MIMEFingerprint,
		RecoverySpool:       cloneAcceptedMessageSpool(options.RecoverySpool),
		RecoveryIdentity:    cloneSendRecoveryIdentity(options.RecoveryIdentity),
		ObservationBaseline: cloneSendObservationBaseline(options.Baseline),
		envelopePolicy:      options.EnvelopePolicy,
		mimePolicy:          options.MIMEPolicy,
		mimeAttachments:     cloneSendAttachmentMIMEs(options.MIMEAttachments),
	}
	state := options.Storage
	if state == nil {
		state = draftStorageFor(options.Root)
	}
	name := options.Ref + ".send-claim"
	payload, err := encodeSendAttempt(options.Ref, attempt)
	if err != nil {
		return SendAttempt{}, err
	}
	if _, err := createPrivateDraftFile(state, name, payload); err != nil {
		if errors.Is(err, os.ErrExist) {
			return SendAttempt{}, &OperationError{
				Code:    "send_retry_blocked",
				Message: "draft already has a send attempt; inspect it and discard explicitly instead of retrying",
			}
		}
		return SendAttempt{}, fmt.Errorf("create send claim: %w", err)
	}
	return attempt, nil
}

func newSendAttemptID() (string, error) {
	var value [18]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate send attempt id: %w", err)
	}
	return "send_" + base64.RawURLEncoding.EncodeToString(value[:]), nil
}

func cloneAcceptedMessageSpool(value *AcceptedMessageSpool) *AcceptedMessageSpool {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func newMirrorAttemptID() (string, error) {
	id, err := newSendAttemptID()
	if err != nil {
		return "", fmt.Errorf("generate mirror attempt id: %w", err)
	}
	return "mirror_" + strings.TrimPrefix(id, "send_"), nil
}

type storedSendAttempt struct {
	Version         int                  `json:"version"`
	DraftRef        string               `json:"draft_ref"`
	Attempt         SendAttempt          `json:"attempt"`
	EnvelopePolicy  string               `json:"envelope_policy,omitempty"`
	MIMEPolicy      string               `json:"mime_policy,omitempty"`
	MIMEAttachments []sendAttachmentMIME `json:"mime_attachments,omitempty"`
}

func encodeSendAttempt(ref string, attempt SendAttempt) ([]byte, error) {
	payload, err := json.Marshal(storedSendAttempt{
		Version:         1,
		DraftRef:        ref,
		Attempt:         attempt,
		EnvelopePolicy:  attempt.envelopePolicy,
		MIMEPolicy:      attempt.mimePolicy,
		MIMEAttachments: cloneSendAttachmentMIMEs(attempt.mimeAttachments),
	})
	if err != nil {
		return nil, fmt.Errorf("encode send claim: %w", err)
	}
	return append(payload, '\n'), nil
}

func readSendAttempt(ctx context.Context, root string, ref string, storage ...*draftStorage) (*SendAttempt, error) {
	state := draftStorageFor(root, storage...)
	name := ref + ".send-claim"
	info, err := state.lstat(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect send claim: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maximumDraftStateBytes {
		return nil, errors.New("send claim is not a bounded regular file")
	}
	payload, err := readBoundedRegularFile(ctx, name, info, maximumDraftStateBytes, state)
	if err != nil {
		return nil, fmt.Errorf("read send claim: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var stored storedSendAttempt
	if err := decoder.Decode(&stored); err != nil {
		return nil, fmt.Errorf("decode send claim: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("send claim must contain exactly one JSON object")
	}
	if !validSendAttempt(stored, ref) {
		return nil, errors.New("send claim is invalid")
	}
	stored.Attempt.envelopePolicy = stored.EnvelopePolicy
	stored.Attempt.mimePolicy = stored.MIMEPolicy
	stored.Attempt.mimeAttachments = cloneSendAttachmentMIMEs(stored.MIMEAttachments)
	return &stored.Attempt, nil
}

func validSendAttempt(stored storedSendAttempt, ref string) bool {
	attempt := stored.Attempt
	if stored.Version != 1 || stored.DraftRef != ref || attempt.ID == "" ||
		attempt.StartedAt.IsZero() || attempt.UpdatedAt.IsZero() {
		return false
	}
	if stored.EnvelopePolicy != "" && stored.EnvelopePolicy != envelopeFingerprintVersionV2 {
		return false
	}
	if !validSendAttachmentMIMEs(stored.MIMEPolicy, attempt.MIMEFingerprint, stored.MIMEAttachments) {
		return false
	}
	if !validObservationBaseline(attempt.ObservationBaseline) {
		return false
	}
	if !validStoredDraftRevision(attempt.DraftRevision) {
		return false
	}
	if !validAcceptedMessageSpool(attempt.RecoverySpool) {
		return false
	}
	if attempt.RecoveryIdentity != nil {
		normalized, err := normalizeSendRecoveryIdentity(*attempt.RecoveryIdentity)
		if err != nil || normalized != *attempt.RecoveryIdentity {
			return false
		}
	}
	if !validSendMaterialization(attempt.Materialized) {
		return false
	}
	switch attempt.Outcome {
	case SendOutcomeUnknown:
		return !attempt.SentStoreObserved && !attempt.AcceptedByMail
	case SendOutcomeAccepted:
		return attempt.InvocationStarted && attempt.AcceptedByMail && !attempt.SentStoreObserved
	case SendOutcomeObserved:
		return attempt.InvocationStarted && attempt.SentStoreObserved
	case SendOutcomeSent:
		return attempt.InvocationStarted && attempt.AcceptedByMail && attempt.SentStoreObserved &&
			validTransportEvidence(attempt.Transport)
	case SendOutcomeMirrorPending:
		return attempt.InvocationStarted && attempt.AcceptedByMail && !attempt.SentStoreObserved &&
			validTransportEvidence(attempt.Transport)
	default:
		return false
	}
}

func validTransportEvidence(value *TransportEvidence) bool {
	return value != nil && strings.TrimSpace(value.MessageID) != ""
}

func validSendMaterialization(value *SendMaterialization) bool {
	if value == nil {
		return true
	}
	if value.AttachmentCount < 0 || strings.TrimSpace(value.From) == "" ||
		len(value.To)+len(value.CC)+len(value.BCC) == 0 {
		return false
	}
	if value.Body != nil && int64(len(*value.Body)) > maximumDraftStateBytes {
		return false
	}
	return validateDraftAddresses(DraftInput{
		From: value.From, To: value.To, CC: value.CC, BCC: value.BCC,
	}) == nil
}

func validObservationBaseline(value *SendObservationBaseline) bool {
	if value == nil {
		return true
	}
	if value.StoreUUID == "" || value.MaximumRowID < 0 || value.CapturedUnix < 1 || len(value.SentMailboxIDs) == 0 {
		return false
	}
	seen := make(map[int64]struct{}, len(value.SentMailboxIDs))
	for _, identifier := range value.SentMailboxIDs {
		if identifier < 1 {
			return false
		}
		if _, exists := seen[identifier]; exists {
			return false
		}
		seen[identifier] = struct{}{}
	}
	return true
}

// replaceSendAttempt records a claim update, which must persist even after the
// caller is canceled, so it runs under draftCleanupContext.
func replaceSendAttempt(ctx context.Context, root string, ref string, attempt SendAttempt, storage ...*draftStorage) error {
	state := draftStorageFor(root, storage...)
	name := ref + ".send-claim"
	payload, err := encodeSendAttempt(ref, attempt)
	if err != nil {
		return err
	}
	writeContext, cancel := draftCleanupContext(ctx)
	defer cancel()
	return replacePrivateDraftFile(writeContext, state, name, payload, "write send claim update", "publish send claim update")
}

// removeSendAttempt is terminal cleanup and runs under draftCleanupContext.
func removeSendAttempt(ctx context.Context, root string, ref string, state *draftStorage) error {
	ctx, cancel := draftCleanupContext(ctx)
	defer cancel()
	attempt, err := readSendAttempt(ctx, root, ref, state)
	if err != nil {
		return err
	}
	if attempt != nil {
		if err := removeAcceptedMessageSpool(ctx, ref, attempt, state); err != nil {
			return err
		}
	}
	name := ref + ".send-claim"
	return removeDraftStorageFile(state, name, nil, "send claim")
}

const maximumSendReceiptBytes = 64 * 1024

type storedSendReceipt struct {
	Version  int         `json:"version"`
	DraftRef string      `json:"draft_ref"`
	Receipt  SendReceipt `json:"receipt"`

	RestoreEpoch string `json:"restore_epoch,omitempty"`
}

func receiptFromAttempt(ref string, attempt SendAttempt) SendReceipt {
	receipt := SendReceipt{
		DraftRef:           ref,
		DraftRevision:      attempt.DraftRevision,
		AttemptID:          attempt.ID,
		StartedAt:          attempt.StartedAt,
		CompletedAt:        attempt.UpdatedAt,
		Outcome:            attempt.Outcome,
		Accepted:           attempt.AcceptedByMail || attempt.SentStoreObserved,
		SubmissionAccepted: submissionAcceptedForAttempt(attempt),
		SentCopyObserved:   attempt.SentStoreObserved,
		ObservedMessageRef: attempt.ObservedMessageRef,
	}
	receipt.ExpiresAt = receipt.CompletedAt.Add(SendReceiptRetention)
	if attempt.Transport != nil {
		receipt.MessageID = attempt.Transport.MessageID
		receipt.ServerResponse = attempt.Transport.ServerResponse
		receipt.SentMailbox = attempt.Transport.MirrorMailbox
		receipt.UIDValidity = attempt.Transport.MirrorUIDValidity
		receipt.UID = attempt.Transport.MirrorUID
		receipt.SentRef = attempt.Transport.MirrorRef
		receipt.SentAppended = attempt.Transport.MirrorAppended
	}
	if receipt.MessageID == "" {
		receipt.MessageID = attempt.MessageID
	}
	return receipt
}

func normalizeSendReceipt(receipt SendReceipt) SendReceipt {
	if !receipt.SubmissionAccepted && strings.TrimSpace(receipt.ServerResponse) != "" {
		receipt.SubmissionAccepted = true
	}
	if !receipt.SentCopyObserved && (receipt.Outcome == SendOutcomeObserved || receipt.Outcome == SendOutcomeSent) {
		receipt.SentCopyObserved = true
	}
	return receipt
}

func resultForReceipt(receipt SendReceipt) SendResult {
	receipt = normalizeSendReceipt(receipt)
	return SendResult{
		DraftRef: receipt.DraftRef, AttemptID: receipt.AttemptID, Outcome: receipt.Outcome,
		Accepted: receipt.Accepted, SubmissionAccepted: receipt.SubmissionAccepted,
		InvocationStarted: true, AcceptedByMail: receipt.Accepted,
		SentStoreObserved: receipt.SentCopyObserved, SentCopyObserved: receipt.SentCopyObserved,
		SentRef: receipt.SentRef, DraftRetained: false, Replayed: true,
		Receipt: &receipt,
	}
}

func encodeSendReceipt(receipt SendReceipt) ([]byte, error) {
	payload, err := json.Marshal(storedSendReceipt{
		Version: 1, DraftRef: receipt.DraftRef, Receipt: receipt, RestoreEpoch: receipt.restoreEpoch,
	})
	if err != nil {
		return nil, fmt.Errorf("encode send receipt: %w", err)
	}
	payload = append(payload, '\n')
	if len(payload) > maximumSendReceiptBytes {
		return nil, validationError("send receipt exceeds 64 KiB")
	}
	return payload, nil
}

func readSendReceipt(ctx context.Context, root string, ref string, storage ...*draftStorage) (*SendReceipt, error) {
	if _, err := draftPath(root, ref); err != nil {
		return nil, err
	}
	state := draftStorageFor(root, storage...)
	name := ref + ".send-receipt"
	info, err := state.lstat(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect send receipt: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maximumSendReceiptBytes {
		return nil, &OperationError{Code: "send_receipt_invalid", Message: "send receipt is not a bounded regular file"}
	}
	payload, err := readBoundedRegularFile(ctx, name, info, maximumSendReceiptBytes, state)
	if err != nil {
		return nil, fmt.Errorf("read send receipt: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var stored storedSendReceipt
	if err := decoder.Decode(&stored); err != nil {
		return nil, &OperationError{Code: "send_receipt_invalid", Message: fmt.Sprintf("decode send receipt: %v", err)}
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, &OperationError{Code: "send_receipt_invalid", Message: "send receipt must contain exactly one JSON object"}
	}
	stored.Receipt = normalizeSendReceipt(stored.Receipt)
	if !validSendReceipt(stored, ref) {
		return nil, &OperationError{Code: "send_receipt_invalid", Message: "send receipt is invalid"}
	}
	receipt := stored.Receipt
	receipt.restoreEpoch = stored.RestoreEpoch
	return &receipt, nil
}

func readActiveSendReceipt(ctx context.Context, root string, ref string, storage ...*draftStorage) (*SendReceipt, error) {
	receipt, err := readSendReceipt(ctx, root, ref, storage...)
	if err != nil || receipt == nil {
		return receipt, err
	}
	if !time.Now().UTC().Before(receipt.ExpiresAt) {
		return nil, &OperationError{Code: "send_receipt_expired", Message: "the terminal send receipt has expired"}
	}
	return receipt, nil
}

func validSendReceipt(stored storedSendReceipt, ref string) bool {
	receipt := stored.Receipt
	if stored.Version != 1 || stored.DraftRef != ref || receipt.DraftRef != ref ||
		stored.RestoreEpoch != "" && !mailref.ValidUUID(stored.RestoreEpoch) ||
		receipt.AttemptID == "" || receipt.StartedAt.IsZero() || receipt.CompletedAt.IsZero() ||
		receipt.ExpiresAt.IsZero() || receipt.CompletedAt.Before(receipt.StartedAt) ||
		receipt.ExpiresAt.Before(receipt.CompletedAt) || !receipt.Accepted {
		return false
	}
	if receipt.ExpiresAt.Sub(receipt.CompletedAt) != SendReceiptRetention {
		return false
	}
	if !validStoredDraftRevision(receipt.DraftRevision) {
		return false
	}
	switch receipt.Outcome {
	case SendOutcomeObserved, SendOutcomeSent:
		return true
	default:
		return false
	}
}

func sendReceiptsEqual(left SendReceipt, right SendReceipt) bool {
	return left.DraftRef == right.DraftRef && left.AttemptID == right.AttemptID &&
		left.DraftRevision == right.DraftRevision && left.restoreEpoch == right.restoreEpoch &&
		left.StartedAt.Equal(right.StartedAt) && left.CompletedAt.Equal(right.CompletedAt) &&
		left.ExpiresAt.Equal(right.ExpiresAt) && left.Outcome == right.Outcome &&
		left.Accepted == right.Accepted && left.SubmissionAccepted == right.SubmissionAccepted &&
		left.SentCopyObserved == right.SentCopyObserved && left.ObservedMessageRef == right.ObservedMessageRef &&
		left.MessageID == right.MessageID &&
		left.ServerResponse == right.ServerResponse && left.SentMailbox == right.SentMailbox &&
		left.UIDValidity == right.UIDValidity && left.UID == right.UID &&
		left.SentRef == right.SentRef && left.SentAppended == right.SentAppended
}

// persistSendReceipt records terminal send evidence, which must persist even
// after the caller is canceled, so it runs under draftCleanupContext.
func persistSendReceipt(ctx context.Context, root string, ref string, receipt SendReceipt, storage ...*draftStorage) error {
	ctx, cancel := draftCleanupContext(ctx)
	defer cancel()
	state := draftStorageFor(root, storage...)
	receipt = normalizeSendReceipt(receipt)
	if !validSendReceipt(storedSendReceipt{Version: 1, DraftRef: ref, Receipt: receipt, RestoreEpoch: receipt.restoreEpoch}, ref) {
		return &OperationError{Code: "send_receipt_invalid", Message: "terminal send receipt is invalid"}
	}
	existing, err := readSendReceipt(ctx, root, ref, state)
	if err != nil {
		return err
	}
	if existing != nil {
		if !sendReceiptsEqual(*existing, receipt) {
			return &OperationError{Code: "send_receipt_conflict", Message: "an immutable send receipt already exists with different evidence"}
		}
		return nil
	}
	payload, err := encodeSendReceipt(receipt)
	if err != nil {
		return err
	}
	name := ref + ".send-receipt"
	if _, err := createPrivateDraftFile(state, name, payload); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("persist send receipt: %w", err)
		}
		existing, readErr := readSendReceipt(ctx, root, ref, state)
		if readErr != nil {
			return readErr
		}
		if existing == nil || !sendReceiptsEqual(*existing, receipt) {
			return &OperationError{Code: "send_receipt_conflict", Message: "an immutable send receipt already exists with different evidence"}
		}
	}
	return nil
}

// ensureSendReceipt reads or records terminal send evidence under
// draftCleanupContext, like persistSendReceipt.
func ensureSendReceipt(ctx context.Context, root string, ref string, attempt SendAttempt, epoch string, storage ...*draftStorage) (*SendReceipt, error) {
	ctx, cancel := draftCleanupContext(ctx)
	defer cancel()
	state := draftStorageFor(root, storage...)
	derived := receiptFromAttempt(ref, attempt)
	derived.restoreEpoch = epoch
	if !time.Now().UTC().Before(derived.ExpiresAt) {
		return nil, &OperationError{Code: "send_receipt_expired", Message: "the terminal send evidence is older than the receipt retention window"}
	}
	receipt, err := readSendReceipt(ctx, root, ref, state)
	if err != nil {
		return nil, err
	}
	if receipt != nil {
		if !time.Now().UTC().Before(receipt.ExpiresAt) {
			return nil, &OperationError{Code: "send_receipt_expired", Message: "the terminal send receipt has expired; the retained claim remains available for explicit recovery"}
		}
		if receipt.DraftRef != derived.DraftRef || receipt.AttemptID != derived.AttemptID || receipt.restoreEpoch != epoch ||
			receipt.DraftRevision != derived.DraftRevision ||
			receipt.Outcome != derived.Outcome || receipt.Accepted != derived.Accepted ||
			receipt.SubmissionAccepted != derived.SubmissionAccepted ||
			receipt.SentCopyObserved != derived.SentCopyObserved {
			return nil, &OperationError{Code: "send_receipt_conflict", Message: "the terminal send receipt does not match the retained send attempt"}
		}
		return receipt, nil
	}
	if err := persistSendReceipt(ctx, root, ref, derived, state); err != nil {
		return nil, err
	}
	return &derived, nil
}

type storedDraftSaveAttempt struct {
	Version  int              `json:"version"`
	DraftRef string           `json:"draft_ref"`
	Attempt  DraftSaveAttempt `json:"attempt"`
}

func encodeDraftSaveAttempt(ref string, attempt DraftSaveAttempt) ([]byte, error) {
	payload, err := json.Marshal(storedDraftSaveAttempt{
		Version: 1, DraftRef: ref, Attempt: attempt,
	})
	if err != nil {
		return nil, fmt.Errorf("encode draft-save claim: %w", err)
	}
	payload = append(payload, '\n')
	if int64(len(payload)) > maximumDraftStateBytes {
		return nil, validationError("draft-save claim exceeds " + maximumDraftStateLabel)
	}
	return payload, nil
}

func readDraftSaveAttempt(ctx context.Context, root string, ref string, storage ...*draftStorage) (*DraftSaveAttempt, error) {
	state := draftStorageFor(root, storage...)
	name := ref + ".save-claim"
	info, err := state.lstat(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect draft-save claim: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maximumDraftStateBytes {
		return nil, errors.New("draft-save claim is not a bounded regular file")
	}
	payload, err := readBoundedRegularFile(ctx, name, info, maximumDraftStateBytes, state)
	if err != nil {
		return nil, fmt.Errorf("read draft-save claim: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var stored storedDraftSaveAttempt
	if err := decoder.Decode(&stored); err != nil {
		return nil, fmt.Errorf("decode draft-save claim: %w", err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("draft-save claim must contain exactly one JSON object")
	}
	if !validDraftSaveAttempt(stored, ref) {
		return nil, errors.New("draft-save claim is invalid")
	}
	return &stored.Attempt, nil
}

func validDraftSaveAttempt(stored storedDraftSaveAttempt, ref string) bool {
	attempt := stored.Attempt
	if stored.Version != 1 || stored.DraftRef != ref || attempt.ID == "" ||
		attempt.StartedAt.IsZero() || attempt.UpdatedAt.IsZero() ||
		attempt.ObservationBaseline == nil || !validObservationBaseline(attempt.ObservationBaseline) ||
		!validSendMaterialization(attempt.Materialized) {
		return false
	}
	if attempt.AcceptedByMail && !attempt.InvocationStarted {
		return false
	}
	return attempt.ObservedMessageRef == "" || attempt.InvocationStarted && attempt.AcceptedByMail
}

func validateDraftSaveAttempt(ref string, attempt DraftSaveAttempt) error {
	if attempt.ObservationBaseline == nil {
		return validationError("draft-save claim requires an observation baseline")
	}
	if !validDraftSaveAttempt(storedDraftSaveAttempt{
		Version: 1, DraftRef: ref, Attempt: attempt,
	}, ref) {
		return validationError("draft-save claim is invalid")
	}
	return nil
}

// replaceDraftSaveAttempt records a claim update, which must persist even
// after the caller is canceled, so it runs under draftCleanupContext.
func replaceDraftSaveAttempt(ctx context.Context, root string, ref string, attempt DraftSaveAttempt, storage ...*draftStorage) error {
	state := draftStorageFor(root, storage...)
	name := ref + ".save-claim"
	if err := validateDraftSaveAttempt(ref, attempt); err != nil {
		return err
	}
	payload, err := encodeDraftSaveAttempt(ref, attempt)
	if err != nil {
		return err
	}
	writeContext, cancel := draftCleanupContext(ctx)
	defer cancel()
	return replacePrivateDraftFile(writeContext, state, name, payload, "write draft-save claim update", "publish draft-save claim update")
}
