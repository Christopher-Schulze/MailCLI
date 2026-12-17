package mail

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

const (
	DefaultBatchConcurrency = 2
	MaximumBatchConcurrency = 8
	MaximumBatchItems       = 100
	MaximumBatchInputBytes  = 16 * 1024 * 1024
)

type BatchOperation = string

const (
	BatchOperationRead           = "read"
	BatchOperationAttachmentSave = "attachment_save"
	BatchOperationMark           = "mark"
	BatchOperationMove           = "move"
	BatchOperationCopy           = "copy"
	BatchOperationDelete         = "delete"
)

type BatchItemState = string

const (
	BatchItemCompleted     = "completed"
	BatchItemFailed        = "failed"
	BatchItemSkipped       = "skipped"
	BatchItemSkippedBudget = "skipped_budget"
	BatchItemUncertain     = "uncertain"
)

// BatchRequest is an explicit, bounded set of independent operations. Items
// are never discovered implicitly and retain their input order in the result.
type BatchRequest struct {
	Operation            BatchOperation         `json:"operation"`
	Defaults             *BatchReadDefaults     `json:"defaults,omitempty"`
	Items                []BatchItem            `json:"items"`
	Concurrency          int                    `json:"concurrency,omitempty"`
	ReadContentAdmission BatchReadAdmissionFunc `json:"-"`
	// ReadResultAdmission runs serially, in completion order, on a snapshot of
	// the counts that shares the live item slice. False stops only this read
	// batch; the callback must neither mutate nor retain the items.
	ReadResultAdmission func(BatchResult, int) bool `json:"-"`
}

// BatchReadDefaults selects the projection inherited by batch read items.
type BatchReadDefaults struct {
	View   *string   `json:"view,omitempty"`
	Fields *[]string `json:"fields,omitempty"`
	Links  *string   `json:"links,omitempty"`
}

// BatchReadAdmission carries content retention and an explicit output-budget
// stop after the caller measures its own representation. A retention-only
// rejection does not cancel reads.
type BatchReadAdmission struct {
	RetainContent  bool
	RetainHeaders  bool
	BudgetExceeded bool
}

// BatchReadAdmissionFunc returns the caller's requested-content retention
// decision. It may run concurrently; shared admission state must be synchronized.
type BatchReadAdmissionFunc func(content, headers string, retainContent, retainHeaders bool) BatchReadAdmission

// BatchItem identifies one request. Ref is a store-bound message reference or a
// server reference for every operation; attachment fields are used only by
// attachment_save, state fields only by mark, Mailbox by move/copy, and
// view/fields by read.
type BatchItem struct {
	ID                 string            `json:"id"`
	Ref                string            `json:"ref"`
	AttachmentID       string            `json:"attachment_id"`
	OutputPath         string            `json:"output_path"`
	Read               *bool             `json:"read"`
	Flagged            *bool             `json:"flagged"`
	Junk               *bool             `json:"junk"`
	Mailbox            string            `json:"mailbox"`
	AllowDraftMutation bool              `json:"allow_draft_mutation,omitempty"`
	View               *string           `json:"view,omitempty"`
	Fields             *[]string         `json:"fields,omitempty"`
	Links              *string           `json:"links,omitempty"`
	ReadIntent         MessageReadIntent `json:"-"`
	RetainReadContent  bool              `json:"-"`
	RetainReadHeaders  bool              `json:"-"`
}

type BatchItemError struct {
	Code      string             `json:"code"`
	Message   string             `json:"message"`
	Retryable bool               `json:"retryable,omitempty"`
	Guidance  *OperationGuidance `json:"guidance,omitempty"`
	// Cause lets the output boundary classify the item like its single command.
	Cause error `json:"-"`
}

type BatchItemResult struct {
	ID              string           `json:"id"`
	State           BatchItemState   `json:"state"`
	Message         *Message         `json:"message,omitempty"`
	MessageState    *MessageSummary  `json:"message_state,omitempty"`
	SavedAttachment *SavedAttachment `json:"saved_attachment,omitempty"`
	DeleteResult    *DeleteResult    `json:"delete_result,omitempty"`
	Error           *BatchItemError  `json:"error,omitempty"`
}

type BatchResult struct {
	Operation   BatchOperation    `json:"operation"`
	Concurrency int               `json:"concurrency"`
	Total       int               `json:"total"`
	Completed   int               `json:"completed"`
	Failed      int               `json:"failed"`
	Skipped     int               `json:"skipped"`
	Uncertain   int               `json:"uncertain"`
	Items       []BatchItemResult `json:"items"`
}

type batchExecution struct {
	ctx            context.Context
	service        *Service
	request        BatchRequest
	result         *BatchResult
	jobs           chan int
	wait           sync.WaitGroup
	next           int
	resultMu       sync.Mutex
	readCancel     context.CancelFunc
	budgetExceeded atomic.Bool
}

func (r BatchResult) Complete() bool {
	return r.Total > 0 && r.Completed == r.Total
}

func (s *Service) ExecuteBatch(ctx context.Context, request BatchRequest) (BatchResult, error) {
	if s == nil || s.reads == nil {
		return BatchResult{}, &OperationError{Code: "mail_service_unavailable", Message: "mail service is unavailable"}
	}
	_, canMutate := s.reads.(MailboxMutator)
	if request.Operation != BatchOperationRead && request.Operation != BatchOperationAttachmentSave && (!canMutate || OfflineRead(ctx)) {
		return BatchResult{}, &ValidationError{Message: "this invocation can only read messages or export attachments"}
	}
	concurrency, err := validateBatchRequest(request)
	if err != nil {
		return BatchResult{}, err
	}
	if err := s.rejectMixedRefDuplicates(ctx, request); err != nil {
		return BatchResult{}, err
	}
	request.Concurrency = concurrency
	result := BatchResult{
		Operation: request.Operation, Concurrency: concurrency, Total: len(request.Items),
		Items: make([]BatchItemResult, len(request.Items)),
	}
	canceledError := &OperationError{Code: "batch_canceled", Message: "batch was canceled before item started"}
	canceledGuidance := GuidanceForError(string(request.Operation), canceledError)
	for index, item := range request.Items {
		result.Items[index] = BatchItemResult{
			ID: item.ID, State: BatchItemSkipped,
			Error: &BatchItemError{
				Code: canceledError.Code, Message: canceledError.Message,
				Retryable: canceledGuidance.ReplayAllowed, Guidance: &canceledGuidance,
			},
		}
	}
	execution := batchExecution{ctx: ctx, service: s, request: request, result: &result}
	if request.Operation == BatchOperationRead {
		execution.ctx, execution.readCancel = context.WithCancel(ctx)
		defer execution.readCancel()
	}
	execution.run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		for index := range result.Items {
			if result.Items[index].State == BatchItemSkipped {
				result.Items[index].Error.Message = "batch time limit ended before item started"
			}
		}
	}
	return result, nil
}

func (run *batchExecution) run() {
	run.jobs = make(chan int)
	run.wait.Add(min(run.request.Concurrency, len(run.request.Items)))
	for worker := 0; worker < run.request.Concurrency && worker < len(run.request.Items); worker++ {
		go run.worker()
	}
	for run.next < len(run.request.Items) {
		if run.ctx.Err() != nil {
			run.next = len(run.request.Items)
			break
		}
		select {
		case run.jobs <- run.next:
			run.next++
		case <-run.ctx.Done():
			run.next = len(run.request.Items)
		}
	}
	close(run.jobs)
	run.wait.Wait()
	if run.budgetExceeded.Load() {
		for index := range run.result.Items {
			if run.result.Items[index].State == BatchItemSkipped {
				run.result.Items[index].State = BatchItemSkippedBudget
				run.result.Items[index].Error = nil
			}
		}
	}
	*run.result = summarizeBatchResult(*run.result)
}

func summarizeBatchResult(result BatchResult) BatchResult {
	result.Completed, result.Failed, result.Uncertain, result.Skipped = 0, 0, 0, 0
	for _, item := range result.Items {
		switch item.State {
		case BatchItemCompleted:
			result.Completed++
		case BatchItemFailed:
			result.Failed++
		case BatchItemUncertain:
			result.Uncertain++
		case BatchItemSkipped, BatchItemSkippedBudget:
			result.Skipped++
		}
	}
	return result
}

func (run *batchExecution) worker() {
	defer run.wait.Done()
	for index := range run.jobs {
		if run.ctx.Err() == nil {
			run.recordResult(index, run.execute(run.request.Items[index]))
		}
	}
}

func (run *batchExecution) recordResult(index int, item BatchItemResult) {
	run.resultMu.Lock()
	defer run.resultMu.Unlock()
	run.result.Items[index] = item
	if run.request.Operation != BatchOperationRead || run.request.ReadResultAdmission == nil ||
		run.budgetExceeded.Load() || run.ctx.Err() != nil {
		return
	}
	// The snapshot shares the item slice: every item write holds resultMu,
	// which the callback runs under.
	if !run.request.ReadResultAdmission(summarizeBatchResult(*run.result), index) {
		run.stopReadBudget()
	}
}

func (run *batchExecution) stopReadBudget() {
	if run.readCancel != nil && !run.budgetExceeded.Swap(true) {
		run.readCancel()
	}
}

func validateBatchRequest(request BatchRequest) (int, error) {
	switch request.Operation {
	case BatchOperationRead, BatchOperationAttachmentSave, BatchOperationMark,
		BatchOperationMove, BatchOperationCopy, BatchOperationDelete:
	default:
		return 0, validationError(fmt.Sprintf("unsupported batch operation %q", request.Operation))
	}
	if request.Defaults != nil && request.Operation != BatchOperationRead {
		return 0, validationError("batch defaults are supported only for read operations")
	}
	if len(request.Items) == 0 {
		return 0, validationError("batch requires at least one item")
	}
	if len(request.Items) > MaximumBatchItems {
		return 0, validationError(fmt.Sprintf("batch contains %d items; maximum is %d", len(request.Items), MaximumBatchItems))
	}
	concurrency := request.Concurrency
	if concurrency == 0 {
		concurrency = DefaultBatchConcurrency
	}
	if concurrency < 1 || concurrency > MaximumBatchConcurrency {
		return 0, validationError(fmt.Sprintf("batch concurrency must be between 1 and %d", MaximumBatchConcurrency))
	}
	ids := make(map[string]struct{}, len(request.Items))
	destinations := make(map[string]string)
	targets := make(map[batchTarget]string)
	for _, item := range request.Items {
		if item.ID == "" || item.ID != strings.TrimSpace(item.ID) {
			return 0, validationError("batch item id must be non-empty and trimmed")
		}
		if _, exists := ids[item.ID]; exists {
			return 0, validationError(fmt.Sprintf("duplicate batch item id %q", item.ID))
		}
		ids[item.ID] = struct{}{}
		if item.Ref == "" {
			return 0, validationError(fmt.Sprintf("batch item %q requires ref", item.ID))
		}
		switch request.Operation {
		case BatchOperationRead:
			if item.AttachmentID != "" || item.OutputPath != "" || item.Read != nil || item.Flagged != nil || item.Junk != nil ||
				item.Mailbox != "" || item.AllowDraftMutation {
				return 0, validationError(fmt.Sprintf("batch read item %q contains unsupported fields", item.ID))
			}
			if item.View != nil && item.Fields != nil {
				return 0, validationError(fmt.Sprintf("batch read item %q cannot combine view and fields", item.ID))
			}
		case BatchOperationAttachmentSave:
			if item.AttachmentID == "" || item.OutputPath == "" {
				return 0, validationError(fmt.Sprintf("batch attachment item %q requires attachment_id and output_path", item.ID))
			}
			if item.Read != nil || item.Flagged != nil || item.Junk != nil || item.Mailbox != "" || item.AllowDraftMutation || item.View != nil || item.Fields != nil || item.Links != nil {
				return 0, validationError(fmt.Sprintf("batch attachment item %q contains unsupported fields", item.ID))
			}
			if err := validateAttachmentRequest(SaveAttachmentRequest{
				MessageRef: item.Ref, AttachmentID: item.AttachmentID, OutputPath: item.OutputPath,
			}); err != nil {
				return 0, fmt.Errorf("validate batch attachment %q: %w", item.ID, err)
			}
			path := batchPathKey(item.OutputPath)
			if prior, exists := destinations[path]; exists {
				return 0, validationError(fmt.Sprintf("batch attachment items %q and %q use the same output path", prior, item.ID))
			}
			destinations[path] = item.ID
		case BatchOperationMark:
			if item.AttachmentID != "" || item.OutputPath != "" || item.Mailbox != "" || item.View != nil || item.Fields != nil || item.Links != nil ||
				(item.Read == nil && item.Flagged == nil && item.Junk == nil) {
				return 0, validationError(fmt.Sprintf("batch mark item %q requires state fields only", item.ID))
			}
		case BatchOperationMove:
			if item.Mailbox == "" {
				return 0, validationError(fmt.Sprintf("batch move item %q requires mailbox", item.ID))
			}
			if item.AttachmentID != "" || item.OutputPath != "" || item.Read != nil || item.Flagged != nil || item.Junk != nil || item.View != nil || item.Fields != nil || item.Links != nil {
				return 0, validationError(fmt.Sprintf("batch move item %q contains unsupported fields", item.ID))
			}
		case BatchOperationCopy:
			if item.Mailbox == "" {
				return 0, validationError(fmt.Sprintf("batch copy item %q requires mailbox", item.ID))
			}
			if item.AttachmentID != "" || item.OutputPath != "" || item.Read != nil || item.Flagged != nil || item.Junk != nil ||
				item.AllowDraftMutation || item.View != nil || item.Fields != nil || item.Links != nil {
				return 0, validationError(fmt.Sprintf("batch copy item %q contains unsupported fields", item.ID))
			}
		case BatchOperationDelete:
			if item.AttachmentID != "" || item.OutputPath != "" || item.Read != nil || item.Flagged != nil || item.Junk != nil ||
				item.Mailbox != "" || item.View != nil || item.Fields != nil || item.Links != nil {
				return 0, validationError(fmt.Sprintf("batch delete item %q contains unsupported fields", item.ID))
			}
		}
		if !changesMessages(request.Operation) {
			continue
		}
		target, err := batchTargetOf(request.Operation, item)
		if err != nil {
			return 0, err
		}
		if prior, exists := targets[target]; exists {
			if request.Operation == BatchOperationCopy {
				return 0, validationError(fmt.Sprintf(
					"batch copy items %q and %q repeat the same source and destination", prior, item.ID,
				))
			}
			return 0, validationError(fmt.Sprintf(
				"batch items %q and %q use the same source message ref", prior, item.ID,
			))
		}
		targets[target] = item.ID
	}
	return concurrency, nil
}

func changesMessages(operation BatchOperation) bool {
	return operation != BatchOperationRead && operation != BatchOperationAttachmentSave
}

// batchTarget is what two changes of one batch must not share: the message and,
// for copy, also the destination.
type batchTarget struct {
	message     mailref.MessageIdentity
	destination mailref.MailboxIdentity
}

func batchTargetOf(operation BatchOperation, item BatchItem) (batchTarget, error) {
	var target batchTarget
	var err error
	if target.message, err = mailref.MessageIdentityKey(item.Ref); err != nil {
		return target, &ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("batch item %q has an invalid message reference", item.ID)}
	}
	if operation != BatchOperationCopy {
		return target, nil
	}
	if target.destination, err = mailref.MailboxIdentityKey(item.Mailbox); err != nil {
		return target, &ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("batch item %q has an invalid mailbox reference", item.ID)}
	}
	return target, nil
}

// LocalCounterpartFinder is implemented by gateways whose local refs and server
// refs of one message share no identity. It returns the local ref of the
// message that a server ref names, or an empty string without a local copy; an
// error means that the message could not be read.
type LocalCounterpartFinder interface {
	LocalCounterpartRef(ctx context.Context, serverRef string) (string, error)
}

// rejectMixedRefDuplicates rejects a change that names one message by a local
// ref and by a server ref. Every lookup reads from the server, so it covers only
// the accounts that the batch names with both kinds of ref. A message that
// cannot be read is no duplicate: its item fails at the same read before it
// changes anything. After a failed connection or login the account is not asked
// again.
func (s *Service) rejectMixedRefDuplicates(ctx context.Context, request BatchRequest) error {
	finder, ok := s.reads.(LocalCounterpartFinder)
	if !ok || !changesMessages(request.Operation) {
		return nil
	}
	localItems := make(map[batchTarget]string)
	checkedAccounts := make(map[string]bool)
	for _, item := range request.Items {
		if mailref.IsServerRef(item.Ref) {
			continue
		}
		target, err := batchTargetOf(request.Operation, item)
		if err != nil {
			return err
		}
		localItems[target], checkedAccounts[target.message.AccountID] = item.ID, true
	}
	for _, item := range request.Items {
		if !mailref.IsServerRef(item.Ref) {
			continue
		}
		target, err := batchTargetOf(request.Operation, item)
		if err != nil {
			return err
		}
		accountID := target.message.AccountID
		if !checkedAccounts[accountID] {
			continue
		}
		localRef, err := finder.LocalCounterpartRef(ctx, item.Ref)
		if ctx.Err() != nil {
			// No item starts anymore, and the result says so for each of them.
			return nil
		}
		if err != nil {
			if transport.IsTransientReadFailure(err) || transport.IsConfigurationFailure(err) {
				checkedAccounts[accountID] = false
			}
			continue
		}
		if localRef == "" {
			continue
		}
		item.Ref = localRef
		if target, err = batchTargetOf(request.Operation, item); err != nil {
			return err
		}
		if localItem, exists := localItems[target]; exists {
			shared := "message"
			if request.Operation == BatchOperationCopy {
				shared = "message and destination"
			}
			return validationError(fmt.Sprintf(
				"batch items %q (local ref) and %q (server ref) name the same %s", localItem, item.ID, shared,
			))
		}
	}
	return nil
}

func (run *batchExecution) execute(item BatchItem) BatchItemResult {
	result := BatchItemResult{ID: item.ID}
	switch run.request.Operation {
	case BatchOperationRead:
		intent := item.ReadIntent
		if intent == "" {
			intent = MessageReadIntentFull
		}
		message, err := run.service.GetMessageWithIntent(run.ctx, item.Ref, intent)
		if err != nil {
			result.State = BatchItemFailed
			if hasBatchMessageEvidence(message) {
				run.admitReadMessage(&message, item)
				result.Message = &message
			}
			result.Error = run.itemError(err)
			return result
		}
		result.State = BatchItemCompleted
		run.admitReadMessage(&message, item)
		result.Message = &message
	case BatchOperationAttachmentSave:
		saved, err := run.service.SaveAttachment(run.ctx, SaveAttachmentRequest{
			MessageRef: item.Ref, AttachmentID: item.AttachmentID, OutputPath: item.OutputPath,
		})
		if err != nil {
			result.State = BatchItemFailed
			if saved.Path != "" {
				result.SavedAttachment = &saved
			}
			result.Error = run.itemError(err)
			return result
		}
		result.State = BatchItemCompleted
		result.SavedAttachment = &saved
	case BatchOperationMark:
		state, err := run.service.MarkMessage(run.ctx, MarkMessageRequest{
			Ref: item.Ref, Read: item.Read, Flagged: item.Flagged, Junk: item.Junk,
			AllowDraftMutation: item.AllowDraftMutation,
		})
		if err != nil {
			result.State = BatchItemFailed
			if state.Ref != "" || state.ServerTruth != nil {
				result.MessageState = &state
			}
			result.Error = run.itemError(err)
			if state.ServerTruth.OutcomeUnknown() ||
				(result.Error.Guidance.EffectCertainty != EffectNone &&
					(ContextErrorCode(err) != "" || (run.ctx.Err() != nil && transport.IsTimeout(err)) ||
						transport.IsMutationOutcomeUnknown(err))) {
				result.State = BatchItemUncertain
			}
			return result
		}
		result.State = BatchItemCompleted
		result.MessageState = &state
	case BatchOperationMove, BatchOperationCopy:
		state, err := run.service.TransferMessage(run.ctx, TransferMessageRequest{
			Ref: item.Ref, DestinationMailbox: item.Mailbox,
			Copy:               run.request.Operation == BatchOperationCopy,
			AllowDraftMutation: item.AllowDraftMutation,
		})
		if err != nil {
			result.State = BatchItemFailed
			if state.Ref != "" || state.ServerTruth != nil {
				result.MessageState = &state
			}
			result.Error = run.itemError(err)
			if state.ServerTruth.OutcomeUnknown() ||
				(result.Error.Guidance.EffectCertainty != EffectNone &&
					(ContextErrorCode(err) != "" || (run.ctx.Err() != nil && transport.IsTimeout(err)) ||
						transport.IsMutationOutcomeUnknown(err))) {
				result.State = BatchItemUncertain
			}
			return result
		}
		result.State = BatchItemCompleted
		result.MessageState = &state
	case BatchOperationDelete:
		deleted, err := run.service.DeleteMessage(run.ctx, DeleteMessageRequest{
			Ref: item.Ref, AllowDraftMutation: item.AllowDraftMutation,
		})
		if err != nil {
			result.State = BatchItemFailed
			if deleted.MessageRef != "" || deleted.ServerTruth != nil {
				result.DeleteResult = &deleted
			}
			result.Error = run.itemError(err)
			if deleted.ServerTruth.OutcomeUnknown() ||
				(result.Error.Guidance.EffectCertainty != EffectNone &&
					(ContextErrorCode(err) != "" || (run.ctx.Err() != nil && transport.IsTimeout(err)) ||
						transport.IsMutationOutcomeUnknown(err))) {
				result.State = BatchItemUncertain
			}
			return result
		}
		result.State = BatchItemCompleted
		result.DeleteResult = &deleted
	}
	return result
}

func (run *batchExecution) admitReadMessage(message *Message, item BatchItem) {
	if run.request.ReadContentAdmission == nil {
		return
	}
	if !item.RetainReadContent {
		message.Content = ""
	}
	if !item.RetainReadHeaders {
		message.Headers = ""
	}
	admission := run.request.ReadContentAdmission(
		message.Content, message.Headers, item.RetainReadContent, item.RetainReadHeaders,
	)
	if admission.BudgetExceeded {
		run.stopReadBudget()
	}
	if !admission.RetainContent {
		message.Content = ""
	}
	if !admission.RetainHeaders {
		message.Headers = ""
	}
}

func (run *batchExecution) itemError(err error) *BatchItemError {
	var coded interface{ ErrorCode() string }
	code := ""
	if errors.As(err, &coded) {
		code = coded.ErrorCode()
	}
	if code == "" {
		switch {
		case errors.Is(err, context.Canceled):
			code = "operation_canceled"
		case errors.Is(err, context.DeadlineExceeded):
			code = "operation_timeout"
		default:
			code = "operation_failed"
		}
	}
	guidance := GuidanceForError(string(run.request.Operation), err)
	return &BatchItemError{
		Code: code, Message: err.Error(), Retryable: guidance.ReplayAllowed, Guidance: &guidance, Cause: err,
	}
}

func hasBatchMessageEvidence(message Message) bool {
	return message.Summary.Ref != "" || message.Summary.MessageID != "" || message.Content != "" ||
		message.Headers != "" || message.ContentSource != "" || message.Hydration != nil ||
		len(message.To) > 0 || len(message.CC) > 0 || len(message.BCC) > 0 || len(message.Attachments) > 0
}
