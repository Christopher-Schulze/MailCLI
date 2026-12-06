package mail

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"mailcli/internal/mailref"
)

// maximumDraftStateBytes bounds one stored draft JSON document. It is derived
// from the product limits so that every draft passing input validation fits:
// five body representations (body, body_source, body_html, quote.body,
// signature.body), each at most MaximumDraftBodyBytes (4 MiB), expand at most
// 6x under JSON encoding without HTML escaping (a C0 control character
// becomes \u00XX), so 5 x 4 MiB x 6 = 120 MiB, plus an 8 MiB allowance for
// metadata (subject and five quote headers at 64 KiB each, 200 recipients,
// 100 attachment entries) = 128 MiB.
const (
	draftStateBodyRepresentations = 5
	maximumJSONEscapeExpansion    = 6
	draftStateMetadataAllowance   = 8 * 1024 * 1024
	maximumDraftStateBytes        = int64(draftStateBodyRepresentations*MaximumDraftBodyBytes*maximumJSONEscapeExpansion + draftStateMetadataAllowance)
	maximumDraftStateLabel        = "128 MiB"
)

type storedDraftDocument struct {
	Draft
	RestoreEpoch            string                  `json:"restore_epoch,omitempty"`
	AdoptedPlainAlternative bool                    `json:"adopted_plain_alternative,omitempty"`
	Quote                   *DraftQuoteSnapshot     `json:"quote,omitempty"`
	Signature               *DraftSignatureSnapshot `json:"signature,omitempty"`
}

// JSON publication shares the ref lease with update, claims and prune. Initial
// creation acquires it only after attachment preparation has completed.
func writeDraftFileContext(ctx context.Context, root string, draft Draft, storage ...*draftStorage) (resultErr error) {
	state := draftStorageFor(root, storage...)
	if _, err := draftPath(root, draft.Ref); err != nil {
		return err
	}
	if state.root == nil {
		lockContext, cancel := draftLockContext(ctx)
		defer cancel()
		lease, err := acquireDraftLease(lockContext, root, draft.Ref)
		if err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, lease.release()) }()
		state = lease.storage
	}
	name := draft.Ref + ".json"
	draft.SendAttempt = nil
	draft.SaveAttempt = nil
	draft.HandoffAttempt = nil
	// HTML escaping is off so `&`, `<` and `>` stay one byte; Encode appends
	// the trailing newline. Readers accept both encodings.
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(storedDraftDocument{
		Draft:                   draft,
		RestoreEpoch:            draft.restoreEpoch,
		AdoptedPlainAlternative: draft.adoptedPlainAlternative,
		Quote:                   cloneDraftQuoteSnapshot(draft.quote),
		Signature:               cloneDraftSignatureSnapshot(draft.signature),
	}); err != nil {
		return fmt.Errorf("encode draft: %w", err)
	}
	if int64(encoded.Len()) > maximumDraftStateBytes {
		return validationError("draft state exceeds " + maximumDraftStateLabel)
	}
	return replacePrivateDraftFile(ctx, state, name, encoded.Bytes(), "write draft", "publish draft")
}

func readDraftFileWithObserver(ctx context.Context, root string, ref string, observer draftContentObserver, storage ...*draftStorage) (Draft, error) {
	return readDraftFileChecked(ctx, root, ref, observer, true, storage...)
}

// readDraftFileForInspection loads a draft for display without the canonical
// re-render; mutation gates still verify the canonical transformation.
func readDraftFileForInspection(ctx context.Context, root string, ref string, observer draftContentObserver, storage ...*draftStorage) (Draft, error) {
	return readDraftFileChecked(ctx, root, ref, observer, false, storage...)
}

func readDraftFileChecked(ctx context.Context, root string, ref string, observer draftContentObserver, canonical bool, storage ...*draftStorage) (Draft, error) {
	draft, err := loadDraftDocument(ctx, root, ref, storage...)
	if contextErr := ctx.Err(); err != nil && contextErr != nil {
		return Draft{}, contextErr
	}
	if err != nil {
		return Draft{}, wrapDraftStateError(root, ref, err)
	}
	if canonical {
		err = validateStoredDraftContentWithObserver(ctx, &draft, observer)
	} else {
		err = validateStoredDraftContentStructuralWithObserver(ctx, &draft, observer)
	}
	// An ended operation is not a damaged draft: callers classify it as a
	// cancellation or timeout.
	if contextErr := ctx.Err(); err != nil && contextErr != nil {
		return Draft{}, contextErr
	}
	if err != nil {
		return Draft{}, wrapDraftStateError(root, ref, fmt.Errorf("validate draft content: %w", err))
	}
	if err := refreshDraftRevision(&draft); err != nil {
		return Draft{}, wrapDraftStateError(root, ref, err)
	}
	if err := attachDraftAttempts(ctx, root, ref, &draft, storage...); err != nil {
		return Draft{}, wrapDraftStateError(root, ref, err)
	}
	return draft, nil
}

func wrapDraftStateError(root, ref string, err error) error {
	var operation *OperationError
	if errors.As(err, &operation) && operation.Code == "not_found" {
		return err
	}
	if errors.Is(err, os.ErrPermission) {
		message := "cannot read draft state; correct file permissions or grant Full Disk Access before retrying"
		if runtime.GOOS == "linux" {
			message = "cannot read draft state; correct file permissions before retrying"
		}
		return &OperationError{Code: "draft_state_error", Message: message, DraftRef: ref, Err: err}
	}
	return &OperationError{
		Code: "draft_state_error",
		Err:  err,
		Message: fmt.Sprintf(
			"draft %s has invalid state in %s: %v; delete the corrupt state file or discard the draft",
			ref, filepath.Base(filepath.Join(root, ref+".json")), err,
		),
	}
}

// loadDraftDocument decodes one draft file: bounded regular file, exactly
// one JSON object with strict fields, reference match. No content
// validation and no attempt sidecars; callers add what their path needs.
func loadDraftDocument(ctx context.Context, root string, ref string, storage ...*draftStorage) (Draft, error) {
	state := draftStorageFor(root, storage...)
	if _, err := draftPath(root, ref); err != nil {
		return Draft{}, err
	}
	name := ref + ".json"
	info, err := state.lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return Draft{}, &OperationError{Code: "not_found", Message: "draft not found"}
		}
		return Draft{}, fmt.Errorf("inspect draft: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maximumDraftStateBytes {
		return Draft{}, errors.New("draft is not a bounded regular file")
	}
	payload, err := readBoundedRegularFile(ctx, name, info, maximumDraftStateBytes, state)
	if err != nil {
		return Draft{}, fmt.Errorf("read draft: %w", err)
	}
	// One Unmarshal over the bounded payload keeps the v1 semantics and the
	// unknown-field rejection of a v1 Decoder without its growing read
	// buffer; trailing data after the one object is rejected as before.
	var document storedDraftDocument
	if err := jsonv2.Unmarshal(payload, &document, json.DefaultOptionsV1(), jsonv2.RejectUnknownMembers(true)); err != nil {
		return Draft{}, fmt.Errorf("decode draft: %w", err)
	}
	draft := document.Draft
	if document.RestoreEpoch != "" && !mailref.ValidUUID(document.RestoreEpoch) {
		return Draft{}, errors.New("invalid restore epoch in draft document")
	}
	draft.restoreEpoch = document.RestoreEpoch
	draft.adoptedPlainAlternative = document.AdoptedPlainAlternative
	draft.quote = cloneDraftQuoteSnapshot(document.Quote)
	draft.signature = cloneDraftSignatureSnapshot(document.Signature)
	if draft.Ref != ref {
		return Draft{}, errors.New("draft reference does not match its file")
	}
	if draft.BodyFormat == "" {
		draft.BodyFormat = DraftBodyPlain
	}
	return draft, nil
}

// attachDraftAttempts loads the send/save attempt sidecars onto a decoded
// draft, enforcing the same claim-conflict rule on every read path.
func attachDraftAttempts(ctx context.Context, root string, ref string, draft *Draft, storage ...*draftStorage) error {
	state := draftStorageFor(root, storage...)
	draft.SendAttempt = nil
	attempt, err := readSendAttempt(ctx, root, ref, state)
	if err != nil {
		return err
	}
	draft.SendAttempt = attempt
	draft.SaveAttempt = nil
	saveAttempt, err := readDraftSaveAttempt(ctx, root, ref, state)
	if err != nil {
		return err
	}
	draft.SaveAttempt = saveAttempt
	draft.HandoffAttempt = nil
	handoffAttempt, err := readHandoffAttempt(ctx, ref, state)
	if err != nil {
		return err
	}
	draft.HandoffAttempt = handoffAttempt
	if draft.SendAttempt != nil && draft.SaveAttempt != nil {
		return errors.New("draft has conflicting send and save claims")
	}
	if draft.HandoffAttempt != nil && (draft.SendAttempt != nil || draft.SaveAttempt != nil) {
		return errors.New("draft has conflicting handoff and send/save claims")
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open state directory: %w", err)
	}
	if err := directory.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync state directory: %w", err), directory.Close())
	}
	if err := directory.Close(); err != nil {
		return fmt.Errorf("close state directory: %w", err)
	}
	return nil
}

func readBoundedRegularFile(ctx context.Context, name string, expected os.FileInfo, maximum int64, storage ...*draftStorage) ([]byte, error) {
	state := draftStorageFor("", storage...)
	file, _, err := state.openFile(name, expected, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	// The checked size presizes the buffer; bytes.Buffer.ReadFrom keeps
	// bytes.MinRead free, so a file that did not grow is read without a
	// reallocation, and growth past maximum is still detected.
	var payload bytes.Buffer
	payload.Grow(int(min(expected.Size(), maximum)) + bytes.MinRead)
	_, readErr := payload.ReadFrom(io.LimitReader(contextReader{ctx: ctx, reader: file}, maximum+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	if int64(payload.Len()) > maximum {
		return nil, errors.New("file exceeds maximum size")
	}
	return payload.Bytes(), nil
}
