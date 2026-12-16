package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

const (
	maximumDraftInputBytes       = 16 * 1024 * 1024
	draftUpdateTimeout           = 15 * time.Second
	draftDiscardTimeout          = 15 * time.Second
	draftPruneTimeout            = 2 * time.Minute
	draftReconcileTimeout        = draftSendTimeout
	draftHandoffDispatchTimeout  = 10 * time.Second
	draftHandoffReconcileTimeout = 15 * time.Second
	draftSendTimeout             = 15 * time.Minute
	pruneDayDuration             = 24 * time.Hour
	maxPruneAgeDays              = int64((1<<63 - 1) / int64(pruneDayDuration))
)

type commandError struct {
	code    string
	message string
	cause   error
	// flag has the meaning of mail.ValidationError.Flag.
	flag string
}

func (e *commandError) Error() string {
	return e.message
}

// FailingFlag reports the flag the caller has to change, or "".
func (e *commandError) FailingFlag() string {
	return e.flag
}

func (e *commandError) ErrorCode() string {
	return e.code
}

func (e *commandError) Unwrap() error {
	return e.cause
}

func runDrafts(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	return runCommandFamily(ctx, service, "drafts", args, stdout, stderr, nil)
}

func runDraftHandoffReconcile(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts handoff-reconcile", stderr)
	ref := flags.String("ref", "", "draft ref with an unresolved handoff")
	attempt := flags.String("attempt", "", "retained handoff attempt ID")
	outcome := flags.String("outcome", "", "observed outcome: opened or failed")
	confirm := flags.Bool("confirm", false, "confirm cleanup of the retained handoff evidence")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if strings.TrimSpace(*ref) == "" {
		return failCommand("drafts.handoff-reconcile", *jsonOutput, invalidFlagInput("--ref", "missing required --ref"), stdout, stderr)
	}
	if strings.TrimSpace(*attempt) == "" {
		return failCommand("drafts.handoff-reconcile", *jsonOutput, invalidFlagInput("--attempt", "missing required --attempt"), stdout, stderr)
	}
	if !*confirm {
		return failCommand("drafts.handoff-reconcile", *jsonOutput, confirmationRequired("handoff reconciliation"), stdout, stderr)
	}
	resolution := mail.HandoffResolution(strings.TrimSpace(*outcome))
	if resolution != mail.HandoffResolutionOpened && resolution != mail.HandoffResolutionFailed {
		return failCommand("drafts.handoff-reconcile", *jsonOutput, invalidFlagInput("--outcome", "--outcome must be opened or failed"), stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftHandoffReconcileTimeout)
	defer cancel()
	result, err := service.ReconcileDraftHandoff(operationCtx, *ref, *attempt, resolution)
	if err != nil {
		return failCommandWithData("drafts.handoff-reconcile", *jsonOutput, responseData{HandoffReconcile: &result}, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.handoff-reconcile", responseData{HandoffReconcile: &result})
	}
	writeFormat(stdout, "handoff reconciled\t%s\t%s\n", result.DraftRef, result.Outcome)
	return 0
}

func runDraftReconcile(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts reconcile", stderr)
	description := "draft ref with an existing send or historical native save attempt"
	if linuxMirrorAvailable {
		description = "draft ref with a recorded submission attempt"
	}
	ref := flags.String("ref", "", description)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	var observeOnly bool
	if linuxMirrorAvailable {
		flags.BoolVar(&observeOnly, "observe-only", false, "check the retained send evidence without dispatching or cleaning up")
	}
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftReconcileTimeout)
	defer cancel()
	draft, draftErr := service.GetDraft(operationCtx, *ref)
	if !linuxMirrorAvailable && draftErr == nil && draft.SaveAttempt != nil {
		saved, err := service.ReconcileSavedDraft(operationCtx, *ref)
		if err != nil {
			if saved.Message.Ref != "" {
				return failCommandWithData("drafts.reconcile", *jsonOutput, responseData{SavedDraft: &saved}, err, stdout, stderr)
			}
			return failCommand("drafts.reconcile", *jsonOutput, err, stdout, stderr)
		}
		if *jsonOutput {
			return writeSuccess(stdout, "drafts.reconcile", responseData{SavedDraft: &saved})
		}
		writeFormat(stdout, "%s\t%s\n", saved.Message.Ref, oneLine(saved.Message.Subject))
		return 0
	}
	var result mail.SendResult
	var err error
	if observeOnly {
		result, err = service.ObserveDraftSend(operationCtx, *ref)
	} else {
		result, err = service.ReconcileDraft(operationCtx, *ref)
	}
	if err != nil {
		if result.AttemptID != "" {
			return failCommandWithData(
				"drafts.reconcile", *jsonOutput, responseData{SendResult: &result, sendObservationOnly: observeOnly}, err, stdout, stderr,
			)
		}
		return failCommand("drafts.reconcile", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.reconcile", responseData{SendResult: &result, sendObservationOnly: observeOnly})
	}
	writeHumanSendResult(stdout, result)
	return 0
}

func runMailDraftOpen(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts open", stderr)
	description := "Mail.app draft message ref"
	if linuxMirrorAvailable {
		description = "synchronized Linux draft message ref"
	}
	ref := flags.String("ref", "", description)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetMessage, defaultMessageOutputView, false)
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetMessage)
	if err != nil {
		return failCommand("drafts.open", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	operationCtx, cancel := hydrationReadContext(ctx)
	output.readRecoveryArgs = append([]string(nil), args...)
	defer cancel()
	intent := mail.MessageReadIntentFull
	if *jsonOutput {
		output.omitUnselectedMessageState = output.fieldsProvided || output.view == outputViewMetadata
		intent = messageReadIntentForProjection(output)
	}
	message, err := service.OpenDraftWithIntent(operationCtx, *ref, intent)
	if err != nil {
		return failMessageRead("drafts.open", *jsonOutput, message, err, stdout, stderr, output)
	}
	if *jsonOutput {
		return writeProjectedSuccess(stdout, "drafts.open", responseData{Message: &message}, output)
	}
	if err := writeMessage(stdout, message); err != nil {
		return 1
	}
	return 0
}

func runDraftAdopt(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts adopt", stderr)
	description := "Mail.app draft message ref to adopt"
	if linuxMirrorAvailable {
		description = "synchronized Linux draft message ref to copy into a local draft"
	}
	ref := flags.String("ref", "", description)
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, defaultDraftOutputView, false)
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("drafts.adopt", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	draft, err := service.AdoptStoreDraft(ctx, *ref)
	if err != nil {
		return failProjectedEmpty("drafts.adopt", *jsonOutput, output, err, stdout, stderr)
	}
	output.draftMutationCompleted = true
	return writeDraftResponse(ctx, stdout, "drafts.adopt", draft, *jsonOutput, output)
}

func runDraftCreateContext(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts create", stderr)
	inputFlags := registerDraftInputFlags(flags)
	noSignature := flags.Bool("no-signature", false, "create an unsigned draft without automatic signature insertion")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, defaultDraftOutputView, false)
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("drafts.create", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	input, jsonNoSignature, err := inputFlags.readCreate(ctx)
	if err != nil {
		return failProjectedEmpty("drafts.create", *jsonOutput, output, err, stdout, stderr)
	}
	draft, err := service.CreateDraft(ctx, mail.CreateDraftRequest{
		Kind:        mail.DraftKindNew,
		Input:       input,
		NoSignature: *noSignature || jsonNoSignature,
	})
	if err != nil {
		return failProjectedEmpty("drafts.create", *jsonOutput, output, err, stdout, stderr)
	}
	output.draftMutationCompleted = true
	return writeDraftResponse(ctx, stdout, "drafts.create", draft, *jsonOutput, output)
}

type draftListEntry struct {
	mail.DraftSummary
	AgeDays int `json:"age_days"`
}

// MarshalJSON emits only the ref and state error for an unreadable record, so
// unknown kind, timestamps and age never appear as zero values.
func (entry draftListEntry) MarshalJSON() ([]byte, error) {
	if entry.StateError != "" {
		return marshalCLIJSON(struct {
			Ref        string `json:"ref"`
			StateError string `json:"state_error"`
		}{Ref: entry.Ref, StateError: entry.StateError})
	}
	type healthyEntry draftListEntry
	return marshalCLIJSON(healthyEntry(entry))
}

func runDraftList(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts list", stderr)
	limit := flags.Int("limit", mail.DefaultDraftListLimit, "maximum drafts per page (1-200)")
	cursor := flags.String("cursor", "", "continuation cursor from the same draft directory")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	fieldsValue := flags.String("fields", "", "comma-separated JSON fields; draft identity, review and attempt state remain present")
	maxBytes := flags.Int64("max-bytes", defaultJSONOutputBytes, "maximum JSON response bytes")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output := outputOptions{target: projectionTargetDraftList, maxBytes: *maxBytes}
	if err := validateOutputByteLimit(output.maxBytes); err != nil {
		return failCommand("drafts.list", *jsonOutput, err, stdout, stderr)
	}
	maxBytesProvided := false
	cursorProvided := false
	flags.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "fields":
			output.fieldsProvided = true
		case "cursor":
			cursorProvided = true
		case "max-bytes":
			maxBytesProvided = true
		}
	})
	if output.fieldsProvided {
		var err error
		output.fields, err = parseProjectionFields(projectionTargetDraftList, *fieldsValue)
		if err != nil {
			return failCommand("drafts.list", *jsonOutput, err, stdout, stderr)
		}
		output.view = "custom"
	}
	if err := validatePageLimit(*limit); err != nil {
		return failCommand("drafts.list", *jsonOutput, err, stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	page, err := service.ListDrafts(operationCtx, mail.ListDraftsRequest{Limit: *limit, Cursor: *cursor})
	if err != nil {
		return failCommand("drafts.list", *jsonOutput, err, stdout, stderr)
	}
	entries := make([]draftListEntry, 0, len(page.Drafts))
	for _, draft := range page.Drafts {
		entries = append(entries, draftListEntry{
			DraftSummary: draft,
			AgeDays:      int(time.Since(draft.UpdatedAt).Hours() / 24),
		})
	}
	if *jsonOutput {
		recovery := mail.RecoveryGuidance{Action: mail.RecoveryCorrect}
		if *limit > 1 {
			recovery.Command = "drafts.list"
			recovery.Args = []string{"--limit", strconv.Itoa(*limit / 2)}
			if cursorProvided {
				recovery.Args = append(recovery.Args, "--cursor", *cursor)
			}
			if output.fieldsProvided {
				recovery.Args = append(recovery.Args, "--fields", *fieldsValue)
			}
			if maxBytesProvided {
				recovery.Args = append(recovery.Args, "--max-bytes", strconv.FormatInt(*maxBytes, 10))
			}
			recovery.Args = append(recovery.Args, "--json")
		} else {
			recovery.Instruction = "The minimum page size is already selected; review optional fields or choose an explicit --max-bytes budget based on data.required_bytes and data.limit_bytes."
		}
		data := responseData{
			Drafts: &entries, Page: page.Pagination, draftListRecovery: &recovery,
		}
		if data.StoreProfile == nil {
			data.StoreProfile = invocationStoreProfile()
		}
		return writeProjectedSuccess(stdout, "drafts.list", data, output)
	}
	rows := make([][]string, 0, len(entries))
	for _, entry := range entries {
		rows = append(rows, draftListHumanRow(entry))
	}
	if writeTerminalTable(stdout, []string{"REF", "TYPE", "UPDATED", "AGE", "SEND ATTEMPT", "SUBJECT", "STATE ERROR"}, rows) {
		if page.Pagination.NextCursor != "" {
			writeFormat(stdout, "\nNext cursor: %s\n", page.Pagination.NextCursor)
		}
		return 0
	}
	for _, entry := range entries {
		writeFormat(stdout, "%s\n", strings.Join(draftListHumanRow(entry), "\t"))
	}
	if page.Pagination.NextCursor != "" {
		writeFormat(stdout, "next_cursor\t%s\n", page.Pagination.NextCursor)
	}
	return 0
}

// draftListHumanRow leaves type, update time, age and send marker empty for an
// unreadable record instead of printing zero values.
func draftListHumanRow(entry draftListEntry) []string {
	if entry.StateError != "" {
		return []string{oneLine(entry.Ref), "", "", "", "", "", oneLine(entry.StateError)}
	}
	sendMarker := "none"
	if entry.EverSent {
		sendMarker = "attempt"
	}
	return []string{
		oneLine(entry.Ref), string(entry.Kind), entry.UpdatedAt.Format(time.RFC3339),
		fmt.Sprintf("%dd", entry.AgeDays), sendMarker, oneLine(entry.Subject), oneLine(entry.StateError),
	}
}

func runDraftPrune(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts prune", stderr)
	olderThan := flags.Int("older-than", 30, "age threshold in days for never-sent drafts (minimum 1)")
	confirm := flags.Bool("confirm", false, "delete the listed stale drafts")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if *olderThan < 1 {
		return failCommand("drafts.prune", *jsonOutput, &commandError{
			code: "invalid_argument",
			message: fmt.Sprintf(
				"--older-than must be at least 1 day (got %d); every never-sent draft would be pruned at lower values",
				*olderThan,
			),
			flag: "--older-than",
		}, stdout, stderr)
	}
	if int64(*olderThan) > maxPruneAgeDays {
		return failCommand("drafts.prune", *jsonOutput, &commandError{
			code: "invalid_argument",
			message: fmt.Sprintf(
				"--older-than must be at most %d days to fit the supported duration (got %d)",
				maxPruneAgeDays, *olderThan,
			),
			flag: "--older-than",
		}, stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftPruneTimeout)
	defer cancel()
	result, err := service.PruneDrafts(operationCtx, mail.PruneDraftsRequest{
		OlderThan: time.Duration(*olderThan) * pruneDayDuration,
		Confirm:   *confirm,
	})
	if !*jsonOutput {
		writeDraftPruneResult(stdout, result, err == nil)
	}
	if err != nil {
		return failCommandWithData(
			"drafts.prune", *jsonOutput, responseData{PruneResult: &result}, err, stdout, stderr,
		)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.prune", responseData{PruneResult: &result})
	}
	return 0
}

func writeDraftPruneResult(stdout io.Writer, result mail.PruneDraftsResult, complete bool) {
	if complete && len(result.Candidates)+len(result.ExpiredReceipts)+len(result.OrphanArtifacts)+
		len(result.Removed)+len(result.SweptLocks)+len(result.SweptArtifacts)+len(result.Failed)+len(result.TemporaryArtifacts)+result.PreservedTemporaryCount == 0 {
		writeLine(stdout, "no stale never-sent drafts")
		return
	}
	if result.DryRun {
		for _, candidate := range result.Candidates {
			writeFormat(stdout, "would remove\t%s\t%d days\t%s\n", candidate.Ref, candidate.AgeDays, oneLine(candidate.Subject))
		}
		for _, ref := range result.ExpiredReceipts {
			writeFormat(stdout, "would remove receipt\t%s\n", ref)
		}
		for _, ref := range result.OrphanArtifacts {
			writeFormat(stdout, "would sweep artifacts\t%s\n", ref)
		}
		for _, artifact := range result.TemporaryArtifacts {
			writeFormat(stdout, "would remove temporary\t%s\t%d bytes\n", oneLine(artifact.Name), artifact.Size)
		}
	}
	for _, ref := range result.Removed {
		writeFormat(stdout, "removed\t%s\n", ref)
	}
	for _, ref := range result.SweptLocks {
		writeFormat(stdout, "swept_lock\t%s\n", ref)
	}
	if !result.DryRun {
		for _, ref := range result.ExpiredReceipts {
			writeFormat(stdout, "removed receipt\t%s\n", ref)
		}
	}
	for _, ref := range result.SweptArtifacts {
		writeFormat(stdout, "swept_artifacts\t%s\n", ref)
	}
	for _, failure := range result.Failed {
		writeFormat(stdout, "failed\t%s\t%s\n", failure.Ref, oneLine(failure.Error))
	}
	for _, name := range result.PreservedTemporaries {
		writeFormat(stdout, "preserved unknown temporary\t%s\n", oneLine(name))
	}
	if omitted := result.PreservedTemporaryCount - len(result.PreservedTemporaries); omitted > 0 {
		writeFormat(stdout, "preserved unknown temporaries omitted\t%d\n", omitted)
	}
}

func runDraftInspect(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts inspect", stderr)
	ref := flags.String("ref", "", "draft ref")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, outputViewMetadata, true)
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("drafts.inspect", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	if *ref == "" {
		return failProjectedEmpty("drafts.inspect", *jsonOutput, output,
			invalidFlagInput("--ref", "missing required --ref"), stdout, stderr)
	}
	draft, err := service.GetDraft(ctx, *ref)
	if err != nil {
		var operation interface{ ErrorCode() string }
		if errors.As(err, &operation) && operation.ErrorCode() == "not_found" {
			receipt, receiptErr := service.GetSendReceipt(ctx, *ref)
			if receiptErr == nil {
				if output.exportPath != "" {
					return failProjectedEmpty("drafts.inspect", *jsonOutput, output,
						&commandError{code: "content_unavailable", message: "consumed send receipt has no draft body to export"}, stdout, stderr)
				}
				if *jsonOutput {
					data := responseData{SendReceipt: &receipt, Projection: &projectionInfo{View: output.view, Fields: []string{}}}
					return writeProjectedSuccess(stdout, "drafts.inspect", data, output)
				}
				return writeSendReceiptResponse(stdout, "drafts.inspect", receipt, false)
			}
			var receiptOperation interface{ ErrorCode() string }
			if !errors.As(receiptErr, &receiptOperation) || receiptOperation.ErrorCode() != "not_found" {
				return failProjectedEmpty("drafts.inspect", *jsonOutput, output, receiptErr, stdout, stderr)
			}
		}
		return failProjectedEmpty("drafts.inspect", *jsonOutput, output, err, stdout, stderr)
	}
	return writeDraftResponse(ctx, stdout, "drafts.inspect", draft, *jsonOutput, output)
}

func writeSendReceiptResponse(stdout io.Writer, command string, receipt mail.SendReceipt, jsonOutput bool) int {
	if jsonOutput {
		return writeSuccess(stdout, command, responseData{SendReceipt: &receipt})
	}
	writeFormat(stdout, "Draft: %s\nOutcome: %s\nAttempt: %s\nSMTP submission accepted: %t\nSent copy observed: %t\nStarted: %s\nCompleted: %s\nExpires: %s\n",
		receipt.DraftRef, receipt.Outcome, receipt.AttemptID, receipt.SubmissionAccepted, receipt.SentCopyObserved,
		receipt.StartedAt.Format(time.RFC3339), receipt.CompletedAt.Format(time.RFC3339),
		receipt.ExpiresAt.Format(time.RFC3339))
	if receipt.DraftRevision != "" {
		writeFormat(stdout, "Reviewed revision: %s\n", oneLine(receipt.DraftRevision))
	}
	if receipt.MessageID != "" {
		writeFormat(stdout, "Message-ID: %s\n", oneLine(receipt.MessageID))
	}
	if receipt.ServerResponse != "" {
		writeFormat(stdout, "SMTP response: %s\n", oneLine(receipt.ServerResponse))
	}
	if receipt.SentMailbox != "" {
		writeFormat(stdout, "Sent mailbox: %s\n", oneLine(receipt.SentMailbox))
	}
	if receipt.UIDValidity != 0 || receipt.UID != 0 {
		writeFormat(stdout, "Sent UIDVALIDITY/UID: %d/%d\n", receipt.UIDValidity, receipt.UID)
	}
	if receipt.SentRef != "" {
		writeFormat(stdout, "Sent ref: %s\n", oneLine(receipt.SentRef))
	}
	return 0
}

func runDraftUpdate(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts update", stderr)
	ref := flags.String("ref", "", "draft ref")
	expectedRevision := flags.String("expected-revision", "", "required revision from the inspected draft; rejects concurrent changes")
	inputFlags := registerDraftInputFlags(flags)
	applySignature := flags.Bool("apply-signature", false, "resolve and apply the configured signature for the candidate account and sender")
	removeSignature := flags.Bool("remove-signature", false, "remove any stored signature snapshot from the draft")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, defaultDraftOutputView, false)
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("drafts.update", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	if *ref == "" {
		return failProjectedEmpty("drafts.update", *jsonOutput, output,
			invalidFlagInput("--ref", "missing required --ref"), stdout, stderr)
	}
	if *expectedRevision == "" {
		return failProjectedEmpty("drafts.update", *jsonOutput, output,
			invalidFlagInput("--expected-revision", "missing required --expected-revision; inspect the draft before updating"), stdout, stderr)
	}
	if *applySignature && *removeSignature {
		return failProjectedEmpty("drafts.update", *jsonOutput, output,
			invalidDraftInput("--apply-signature and --remove-signature cannot be combined"), stdout, stderr)
	}
	signatureAction := mail.DraftSignatureActionKeep
	if *applySignature {
		signatureAction = mail.DraftSignatureActionApply
	} else if *removeSignature {
		signatureAction = mail.DraftSignatureActionRemove
	}
	var input mail.DraftInput
	if signatureAction == mail.DraftSignatureActionKeep || inputFlags.nativeMode() || inputFlags.input.set {
		input, err = inputFlags.readUpdate(ctx)
		if err != nil {
			return failProjectedEmpty("drafts.update", *jsonOutput, output, err, stdout, stderr)
		}
	}
	current, err := service.GetDraft(ctx, *ref)
	if err != nil {
		return failProjectedEmpty("drafts.update", *jsonOutput, output, err, stdout, stderr)
	}
	input, err = mergeDraftUpdateInput(current, input)
	if err != nil {
		return failProjectedEmpty("drafts.update", *jsonOutput, output, err, stdout, stderr)
	}
	draft, err := service.UpdateDraft(ctx, mail.UpdateDraftRequest{
		Ref: *ref, ExpectedRevision: *expectedRevision, Input: input, SignatureAction: signatureAction,
	})
	if err != nil {
		return failProjectedEmpty("drafts.update", *jsonOutput, output, err, stdout, stderr)
	}
	output.draftMutationCompleted = true
	return writeDraftResponse(ctx, stdout, "drafts.update", draft, *jsonOutput, output)
}

func runDraftSend(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts send", stderr)
	ref := flags.String("ref", "", "draft ref")
	expectedRevision := flags.String("expected-revision", "", "required revision of the reviewed content; rejects concurrent changes")
	confirm := flags.Bool("confirm", false, "confirm sending the draft via direct SMTP")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	if !*confirm {
		return failCommand("drafts.send", *jsonOutput, confirmationRequired("draft send"), stdout, stderr)
	}
	if *expectedRevision == "" {
		return failCommand("drafts.send", *jsonOutput, invalidFlagInput("--expected-revision", "missing required --expected-revision; review the draft before sending"), stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftSendTimeout)
	defer cancel()
	result, err := service.SendDraft(operationCtx, mail.SendDraftRequest{Ref: *ref, ExpectedRevision: *expectedRevision})
	if err != nil {
		if result.AttemptID != "" {
			return failCommandWithData(
				"drafts.send", *jsonOutput, responseData{SendResult: &result}, err, stdout, stderr,
			)
		}
		if transport.IsSMTPSourceInvalid(err) {
			return failCommandWithData("drafts.send", *jsonOutput, responseData{draftRef: *ref}, err, stdout, stderr)
		}
		return failCommand("drafts.send", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.send", responseData{SendResult: &result})
	}
	writeHumanSendResult(stdout, result)
	return 0
}

func writeHumanSendResult(stdout io.Writer, result mail.SendResult) {
	writeFormat(stdout, "%s\t%s\tsubmission_accepted=%t\tsent_copy_observed=%t",
		result.Outcome, result.DraftRef, result.SubmissionAccepted, result.SentCopyObserved)
	if result.SentRef != "" {
		writeFormat(stdout, "\tsent_ref=%s", oneLine(result.SentRef))
	}
	writeLine(stdout, "")
}

func runDraftDiscard(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts discard", stderr)
	ref := flags.String("ref", "", "draft ref")
	confirm := flags.Bool("confirm", false, "confirm local draft removal")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if !*confirm {
		return failCommand("drafts.discard", *jsonOutput, confirmationRequired("draft discard"), stdout, stderr)
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftDiscardTimeout)
	defer cancel()
	if err := service.DiscardDraft(operationCtx, *ref); err != nil {
		return failCommand("drafts.discard", *jsonOutput, err, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.discard", responseData{})
	}
	writeLine(stdout, "draft discarded")
	return 0
}

func runMessageReply(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	return runDerivedDraft(ctx, service, mail.DraftKindReply, args, stdout, stderr)
}

func runMessageForward(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	return runDerivedDraft(ctx, service, mail.DraftKindForward, args, stdout, stderr)
}

// runDerivedDraft resolves the source message's thread headers from the Mail
// store or, for a server ref, over IMAP, derives subject/recipients/thread
// chain (explicit input wins), and creates the local review draft.
func runDerivedDraft(ctx context.Context, service *mail.Service, kind mail.DraftKind, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("messages "+string(kind), stderr)
	ref := flags.String("ref", "", "source message ref")
	inputFlags := registerDraftInputFlags(flags)
	replyAll := false
	includeOriginal := false
	includeAttachments := false
	asAttachment := false
	if kind == mail.DraftKindReply {
		flags.BoolVar(&replyAll, "all", false, "promote other source recipients to CC; exclude own identities")
	}
	if kind == mail.DraftKindForward {
		flags.BoolVar(&includeOriginal, "include-original", false, "append a formatted quote of the source message")
		flags.BoolVar(&includeAttachments, "include-attachments", false, "include verified attachments from the source message")
		flags.BoolVar(&asAttachment, "as-attachment", false, "attach the verified original RFC message as an .eml file")
	}
	noSignature := flags.Bool("no-signature", false, "create an unsigned draft without automatic signature insertion")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, defaultDraftOutputView, false)
	ctx, code := parseReadFlags(ctx, flags, args, jsonOutput, stdout, stderr)
	if code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("messages."+string(kind), *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	if kind == mail.DraftKindForward {
		noSignatureSet := false
		includeOriginalSet := false
		includeAttachmentsSet := false
		asAttachmentSet := false
		flags.Visit(func(option *flag.Flag) {
			switch option.Name {
			case "no-signature":
				noSignatureSet = true
			case "include-original":
				includeOriginalSet = true
			case "include-attachments":
				includeAttachmentsSet = true
			case "as-attachment":
				asAttachmentSet = true
			}
		})
		input, jsonOptions, err := inputFlags.readForwardCreate(ctx)
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		effectiveNoSignature, err := resolveForwardBoolOption("no_signature", *noSignature, noSignatureSet, jsonOptions.NoSignature, jsonOptions.NoSignatureSet)
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		effectiveIncludeOriginal, err := resolveForwardBoolOption("include_original", includeOriginal, includeOriginalSet, jsonOptions.IncludeOriginal, jsonOptions.IncludeOriginalSet)
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		effectiveIncludeAttachments, err := resolveForwardBoolOption("include_attachments", includeAttachments, includeAttachmentsSet, jsonOptions.IncludeAttachments, jsonOptions.IncludeAttachmentsSet)
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		effectiveAsAttachment, err := resolveForwardBoolOption("as_attachment", asAttachment, asAttachmentSet, jsonOptions.AsAttachment, jsonOptions.AsAttachmentSet)
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		if effectiveAsAttachment && (effectiveIncludeOriginal || effectiveIncludeAttachments) {
			return failProjectedEmpty(
				"messages.forward", *jsonOutput, output,
				invalidDraftInput("--as-attachment cannot be combined with --include-original or --include-attachments"),
				stdout, stderr,
			)
		}
		draft, err := service.CreateForwardDraft(ctx, mail.CreateForwardDraftRequest{
			SourceRef:          *ref,
			Input:              input,
			NoSignature:        effectiveNoSignature,
			IncludeOriginal:    effectiveIncludeOriginal,
			IncludeAttachments: effectiveIncludeAttachments,
			AsAttachment:       effectiveAsAttachment,
		})
		if err != nil {
			return failProjectedEmpty("messages.forward", *jsonOutput, output, err, stdout, stderr)
		}
		output.draftMutationCompleted = true
		return writeDraftResponse(ctx, stdout, "messages.forward", draft, *jsonOutput, output)
	}
	input, jsonNoSignature, err := inputFlags.readCreate(ctx)
	if err != nil {
		return failProjectedEmpty("messages."+string(kind), *jsonOutput, output, err, stdout, stderr)
	}
	source, err := service.ThreadSource(ctx, *ref)
	if err != nil {
		return failProjectedEmpty("messages."+string(kind), *jsonOutput, output, err, stdout, stderr)
	}
	var from, account string
	var ownIdentities []string
	inferFrom := input.From == "" && (input.AccountRef == "" || !input.FromSet)
	if inferFrom || replyAll && !input.CCSet && len(input.CC) == 0 {
		from, account, ownIdentities = service.InferDerivedSender(ctx, *ref, source)
	}
	derived, sourceMessageID, references, err := mail.DeriveReplyInput(source, kind, replyAll, input, ownIdentities)
	if err != nil {
		return failProjectedEmpty("messages."+string(kind), *jsonOutput, output, err, stdout, stderr)
	}
	if derived.From == "" && derived.AccountRef == "" {
		// The account that holds the source message sends the answer; without a
		// unique choice the draft stays open and reports from_missing. An
		// explicitly empty From is deliberate input and stays empty, but the
		// verified source account binding applies independently of the sender.
		if !derived.FromSet {
			derived.From = from
		}
		derived.AccountRef = account
	} else if derived.From == "" && !derived.FromSet && from != "" {
		selected, selectedErr := mailref.DecodeAccount(derived.AccountRef)
		verified, verifiedErr := mailref.DecodeAccount(account)
		if selectedErr == nil && verifiedErr == nil && selected.AccountID == verified.AccountID {
			derived.From = from
		}
	}
	draft, err := service.CreateDraft(ctx, mail.CreateDraftRequest{
		Kind: kind, SourceRef: *ref, ReplyAll: replyAll, Input: derived,
		NoSignature:     *noSignature || jsonNoSignature,
		SourceMessageID: sourceMessageID, SourceReferences: references,
	})
	if err != nil {
		return failProjectedEmpty("messages."+string(kind), *jsonOutput, output, err, stdout, stderr)
	}
	output.draftMutationCompleted = true
	return writeDraftResponse(ctx, stdout, "messages."+string(kind), draft, *jsonOutput, output)
}

func writeDraftResponse(ctx context.Context, stdout io.Writer, command string, draft mail.Draft, jsonOutput bool, options ...outputOptions) int {
	output := outputOptions{target: projectionTargetDraft, view: defaultDraftOutputView, maxBytes: defaultJSONOutputBytes}
	if len(options) > 0 {
		output = options[0]
	}
	if output.stderr == nil {
		output.stderr = io.Discard
	}
	var exported *mail.ContentExport
	if output.exportPath != "" {
		if int64(len(draft.Body)) > maximumContentExportBytes {
			return failProjectedDraft(command, jsonOutput, draft, output,
				&commandError{code: "content_export_too_large", message: "draft body exceeds the 64 MiB export limit"}, stdout, output.stderr)
		}
		value, err := mail.WriteExclusiveContent(ctx, output.exportPath, func(writer io.Writer) error {
			_, writeErr := io.WriteString(writer, draft.Body)
			return writeErr
		})
		if err != nil {
			if jsonOutput && value.Path != "" {
				return writeProjectedFailure(stdout, command, responseData{Draft: &draft, ContentExport: &value, draftMutationCompleted: output.draftMutationCompleted}, output, err, true)
			}
			return failProjectedDraft(command, jsonOutput, draft, output, err, stdout, output.stderr)
		}
		exported = &value
	}
	if jsonOutput {
		return writeProjectedSuccess(stdout, command, responseData{
			Draft: &draft, ContentExport: exported, draftMutationCompleted: output.draftMutationCompleted,
		}, output)
	}
	if output.exportPath != "" {
		writeFormat(stdout, "%s\t%d\t%s\n", oneLine(exported.Path), exported.Size, exported.SHA256)
		return 0
	}
	writeFormat(stdout, "%s\t%s\t%s\n", draft.Ref, draft.Kind, oneLine(draft.Subject))
	writeFormat(stdout, "Revision: %s\n", draft.Revision)
	return 0
}

func confirmationRequired(action string) error {
	return &commandError{code: "confirmation_required", message: action + " requires --confirm"}
}
