package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"mailcli/internal/compose"
	"mailcli/internal/mail"
)

type draftPreview struct {
	Ref                string                   `json:"ref"`
	Revision           string                   `json:"revision"`
	AccountRef         string                   `json:"account_ref,omitempty"`
	From               string                   `json:"from"`
	To                 []mail.Recipient         `json:"to"`
	CC                 []mail.Recipient         `json:"cc"`
	BCC                []mail.Recipient         `json:"bcc"`
	Subject            string                   `json:"subject,omitempty"`
	BodyFormat         mail.DraftBodyFormat     `json:"body_format"`
	View               string                   `json:"view"`
	Body               string                   `json:"body"`
	ContentDiagnostics []mail.ContentDiagnostic `json:"content_diagnostics,omitempty"`
	Attachments        []mail.DraftAttachment   `json:"attachments"`
	SendBlockers       []string                 `json:"send_blockers"`
	// export is set after the selected view was written to a file; the
	// response then carries content_export instead of the body.
	export *mail.ContentExport
}

func (preview draftPreview) MarshalJSONTo(encoder *jsontext.Encoder) error {
	type fields draftPreview
	if preview.export == nil {
		return jsonv2.MarshalEncode(encoder, fields(preview))
	}
	return jsonv2.MarshalEncode(encoder, struct {
		fields
		Body *string `json:"body,omitempty"`
	}{fields: fields(preview)})
}

type draftHandoffOutcome string

const (
	draftHandoffHandedOff    draftHandoffOutcome = "handed_off"
	draftHandoffNotHandedOff draftHandoffOutcome = "not_handed_off"
	draftHandoffUnknown      draftHandoffOutcome = "unknown"
)

type draftHandoffResult struct {
	DraftRef          string              `json:"draft_ref"`
	AttemptID         string              `json:"attempt_id"`
	Opened            bool                `json:"opened"`
	MailApplication   string              `json:"mail_application"`
	Outcome           draftHandoffOutcome `json:"outcome"`
	DispatchStarted   bool                `json:"dispatch_started"`
	SnapshotsRetained bool                `json:"snapshots_retained"`
	DraftRetained     bool                `json:"draft_retained"`
}

type composeDispatchHandoffFunc func(context.Context, compose.Request, compose.DispatchObserver) (compose.Result, error)

func runDraftHandoff(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	return runDraftHandoffWithDispatch(ctx, service, args, stdout, stderr, compose.HandoffWithDispatch)
}

func runDraftHandoffWithDispatch(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	handoff composeDispatchHandoffFunc,
) int {
	flags := newFlagSet("drafts handoff", stderr)
	ref := flags.String("ref", "", "local draft ref")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	// Staging gets its own size-aware budget inside BeginDraftHandoff;
	// the dispatch phase keeps a fixed short deadline.
	session, err := service.BeginDraftHandoff(ctx, *ref)
	if err != nil {
		return failCommand("drafts.handoff", *jsonOutput, err, stdout, stderr)
	}
	defer func() { _ = session.Close(ctx) }()
	preparation := session.Preparation()
	draft := preparation.Draft
	response := draftHandoffResult{DraftRef: draft.Ref, AttemptID: session.AttemptID(), DraftRetained: true}
	recipients := make([]string, 0, len(draft.To))
	for _, recipient := range draft.To {
		recipients = append(recipients, recipient.Address)
	}
	dispatchCtx, cancel := context.WithTimeout(ctx, draftHandoffDispatchTimeout)
	defer cancel()
	var dispatchErr error
	result, handoffErr := handoff(dispatchCtx, compose.Request{
		Recipients: recipients, Subject: draft.Subject, PlainBody: draft.Body,
		HTMLBody: draft.BodyHTML, Attachments: preparation.AttachmentPaths,
	}, func() error {
		dispatchErr = session.MarkDispatched(dispatchCtx)
		return dispatchErr
	})
	if dispatchErr != nil {
		cleanupErr := session.CancelBeforeDispatch(ctx)
		response.Outcome = draftHandoffNotHandedOff
		response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
		return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(dispatchErr, cleanupErr), stdout, stderr)
	}
	if handoffErr != nil {
		var composeErr *compose.Error
		if result.State == compose.StateConfirmedCompletion {
			finishErr := session.Finish(ctx, mail.HandoffOutcomeConfirmedOpened)
			response.Outcome, response.Opened, response.MailApplication = draftHandoffHandedOff, result.Opened, result.MailApplication
			response.DispatchStarted = session.Dispatched()
			response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
			return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(handoffErr, finishErr), stdout, stderr)
		}
		if errors.As(handoffErr, &composeErr) && !composeErr.DispatchedToNative() && !composeErr.OutcomeUnknown() {
			var cleanupErr error
			if session.Dispatched() {
				cleanupErr = session.Finish(ctx, mail.HandoffOutcomeConfirmedFailed)
			} else {
				cleanupErr = session.CancelBeforeDispatch(ctx)
			}
			response.Outcome = draftHandoffNotHandedOff
			response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
			return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(handoffErr, cleanupErr), stdout, stderr)
		}
		if !session.Dispatched() {
			cleanupErr := session.CancelBeforeDispatch(ctx)
			response.Outcome = draftHandoffNotHandedOff
			response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
			return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(handoffErr, cleanupErr), stdout, stderr)
		}
		if !errors.As(handoffErr, &composeErr) || composeErr.OutcomeUnknown() || composeErr.State != compose.StateConfirmedFailure {
			finishErr := session.Finish(ctx, mail.HandoffOutcomeUnknown)
			response.Outcome, response.DispatchStarted = draftHandoffUnknown, true
			response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
			return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(handoffErr, finishErr), stdout, stderr)
		}
		finishErr := session.Finish(ctx, mail.HandoffOutcomeConfirmedFailed)
		response.Outcome, response.DispatchStarted = draftHandoffNotHandedOff, session.Dispatched()
		response.SnapshotsRetained = session.Preparation().Attempt.SnapshotsRetained
		return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, errors.Join(handoffErr, finishErr), stdout, stderr)
	}
	finishErr := session.Finish(ctx, mail.HandoffOutcomeConfirmedOpened)
	response.Outcome, response.Opened, response.MailApplication = draftHandoffHandedOff, result.Opened, result.MailApplication
	response.DispatchStarted, response.SnapshotsRetained = session.Dispatched(), session.Preparation().Attempt.SnapshotsRetained
	if finishErr != nil {
		return failCommandWithData("drafts.handoff", *jsonOutput, responseData{DraftHandoff: &response}, finishErr, stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, "drafts.handoff", responseData{DraftHandoff: &response})
	}
	writeFormat(stdout, "Opened visible draft in Mail.app\nDraft: %s (retained locally)\n", draft.Ref)
	return 0
}

func runDraftPreview(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("drafts preview", stderr)
	ref := flags.String("ref", "", "draft ref")
	view := flags.String("preview-format", "plain", "preview format: plain, source, or html")
	export := flags.String("export", "", "exclusive absolute path for the complete selected preview")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	maxBytes := flags.Int64("max-bytes", defaultJSONOutputBytes, "maximum JSON response bytes")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if err := validateOutputByteLimit(*maxBytes); err != nil {
		return failCommand("drafts.preview", *jsonOutput, err, stdout, stderr)
	}
	exportPath, exportProvided := strings.TrimSpace(*export), false
	flags.Visit(func(option *flag.Flag) { exportProvided = exportProvided || option.Name == "export" })
	if exportProvided && exportPath == "" {
		return failCommand("drafts.preview", *jsonOutput, invalidFlagInput("--export", "--export requires an absolute path"), stdout, stderr)
	}
	if exportPath != "" {
		if err := validateContentExportPath(exportPath); err != nil {
			return failCommand("drafts.preview", *jsonOutput, err, stdout, stderr)
		}
	}
	draft, err := service.GetDraft(ctx, *ref)
	if err != nil {
		return failCommand("drafts.preview", *jsonOutput, err, stdout, stderr)
	}
	preview, err := makeDraftPreview(draft, strings.ToLower(strings.TrimSpace(*view)))
	if err != nil {
		return failCommand("drafts.preview", *jsonOutput, err, stdout, stderr)
	}
	if exportPath != "" {
		if int64(len(preview.Body)) > maximumContentExportBytes {
			return failCommand("drafts.preview", *jsonOutput,
				&commandError{code: "content_export_too_large", message: "draft preview exceeds the 64 MiB export limit"}, stdout, stderr)
		}
		value, err := mail.WriteExclusiveContent(ctx, exportPath, func(writer io.Writer) error {
			_, writeErr := io.WriteString(writer, preview.Body)
			return writeErr
		})
		if err != nil {
			if value.Path != "" {
				preview.export = &value
				return failCommandWithData("drafts.preview", *jsonOutput, responseData{DraftPreview: &preview, ContentExport: &value}, err, stdout, stderr)
			}
			return failCommand("drafts.preview", *jsonOutput, err, stdout, stderr)
		}
		preview.export = &value
	}
	if *jsonOutput {
		return writeBoundedDraftPreview(stdout, stderr, preview, *maxBytes)
	}
	writeHumanDraftPreview(stdout, preview)
	return 0
}

func writeBoundedDraftPreview(stdout io.Writer, stderr io.Writer, preview draftPreview, maxBytes int64) int {
	// Without an export the encoded body alone is a lower bound of the
	// response, so a body above the limit fails before the full encoding.
	requiredBytes, measured := int64(0), outputSizeExact
	if preview.export == nil {
		requiredBytes, measured = jsonStringOutputBytes(preview.Body), outputSizeLowerBound
	}
	var payload []byte
	if requiredBytes <= maxBytes {
		var buffer bytes.Buffer
		if code := writeSuccess(&buffer, "drafts.preview", responseData{DraftPreview: &preview, ContentExport: preview.export}); code != 0 {
			return code
		}
		payload = buffer.Bytes()
		requiredBytes, measured = int64(len(payload)), outputSizeExact
	}
	if requiredBytes > maxBytes {
		limitErr := newOutputTooLargeError(requiredBytes, maxBytes, measured, "draft preview")
		if preview.export != nil {
			// The export already completed; report its evidence instead of a
			// route that repeats it.
			limitErr.recoveryRoute = "the export is complete; verify data.content_export instead of repeating --export"
			return failCommandWithData("drafts.preview", true, responseData{ContentExport: preview.export}, limitErr, stdout, stderr)
		}
		limitErr.recoveryRoute = fmt.Sprintf(
			"the complete preview was not returned; export the selected view with 'mailcli drafts preview --ref %s --preview-format %s --export /absolute/new/path --json'",
			preview.Ref, preview.View,
		)
		return failCommand("drafts.preview", true, limitErr, stdout, stderr)
	}
	return writeEnvelopeBytes(stdout, payload)
}

func makeDraftPreview(draft mail.Draft, view string) (draftPreview, error) {
	body := draft.Body
	switch view {
	case "plain":
	case "source":
		body = draft.EditableBodySource()
	case "html":
		body = draft.BodyHTML
		if draft.BodyFormat == mail.DraftBodyPlain {
			body = "<pre>" + html.EscapeString(draft.Body) + "</pre>"
		}
	default:
		return draftPreview{}, invalidDraftInput("preview format must be plain, source, or html")
	}
	return draftPreview{
		Ref: draft.Ref, AccountRef: draft.AccountRef, From: draft.From, To: draft.To, CC: draft.CC, BCC: draft.BCC,
		Revision: draft.Revision,
		Subject:  draft.Subject, BodyFormat: draft.BodyFormat, View: view, Body: body,
		ContentDiagnostics: draft.ContentDiagnostics,
		Attachments:        draft.Attachments,
		SendBlockers:       mail.SendBlockers(draft),
	}, nil
}

// writeHumanDraftPreview applies the terminal filter to every value: the
// preview shows imported content (adopt, reply, forward). JSON and exports
// keep the original bytes.
func writeHumanDraftPreview(writer io.Writer, preview draftPreview) {
	writeFormat(writer, "Revision: %s\n", oneLine(preview.Revision))
	if preview.AccountRef != "" {
		writeFormat(writer, "Account: %s\n", oneLine(preview.AccountRef))
	}
	writeFormat(writer, "From: %s\n", oneLine(preview.From))
	if len(preview.SendBlockers) > 0 {
		writeFormat(writer, "Send blockers: %s\n", oneLine(strings.Join(preview.SendBlockers, ", ")))
	}
	writeFormat(writer, "To: %s\n", oneLine(formatRecipients(preview.To)))
	if len(preview.CC) > 0 {
		writeFormat(writer, "CC: %s\n", oneLine(formatRecipients(preview.CC)))
	}
	if len(preview.BCC) > 0 {
		writeFormat(writer, "BCC: %s\n", oneLine(formatRecipients(preview.BCC)))
	}
	writeFormat(writer, "Subject: %s\n", oneLine(preview.Subject))
	writeFormat(writer, "Format: %s (%s preview)\n\n", oneLine(string(preview.BodyFormat)), oneLine(preview.View))
	if preview.export != nil {
		writeFormat(writer, "Exported: %s (%d bytes)\n", oneLine(preview.export.Path), preview.export.Size)
	} else {
		body := terminalText(preview.Body, true)
		writeRaw(writer, body)
		if body != "" && !strings.HasSuffix(body, "\n") {
			writeLine(writer)
		}
	}
	if len(preview.ContentDiagnostics) > 0 {
		writeLine(writer, "\nContent transformations:")
		for _, diagnostic := range preview.ContentDiagnostics {
			writeFormat(writer, "  %s", oneLine(string(diagnostic.Code)))
			if diagnostic.Element != "" {
				writeFormat(writer, " element=%s", oneLine(diagnostic.Element))
			}
			if diagnostic.Attribute != "" {
				writeFormat(writer, " attribute=%s", oneLine(diagnostic.Attribute))
			}
			writeLine(writer)
		}
	}
	if len(preview.Attachments) > 0 {
		writeLine(writer, "\nAttachments:")
		for _, attachment := range preview.Attachments {
			if attachment.Filename != "" && attachment.Filename != filepath.Base(attachment.Path) {
				writeFormat(writer, "  %s (%s, %d bytes)\n", oneLine(attachment.Filename), oneLine(attachment.Path), attachment.Size)
			} else {
				writeFormat(writer, "  %s (%d bytes)\n", oneLine(attachment.Path), attachment.Size)
			}
		}
	}
}

type draftInteractiveRequiredError struct {
	commandError
	ref      string
	revision string
}

func runDraftEdit(
	ctx context.Context,
	service *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	flags := newFlagSet("drafts edit", stderr)
	ref := flags.String("ref", "", "draft ref")
	editor := flags.String("editor", "", "editor executable; defaults to VISUAL, EDITOR, or vi")
	var editorArgs repeatableStringFlag
	flags.Var(&editorArgs, "editor-arg", "editor argument; repeat for multiple arguments")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	outputFlags := addOutputFlags(flags, projectionTargetDraft, defaultDraftOutputView, false)
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	output, err := outputFlags.options(projectionTargetDraft)
	if err != nil {
		return failCommand("drafts.edit", *jsonOutput, err, stdout, stderr)
	}
	output.stderr = stderr
	draft, err := service.GetDraftForEdit(ctx, *ref)
	if err != nil {
		return failProjectedEmpty("drafts.edit", *jsonOutput, output, err, stdout, stderr)
	}
	input := draftInputFromStored(draft)
	if !writerIsTerminal(os.Stdin) {
		return failProjectedEmpty("drafts.edit", *jsonOutput, output, &draftInteractiveRequiredError{
			code: "interactive_required", message: "drafts edit requires an interactive terminal; agents must use drafts update with reviewed revision and JSON input",
			ref: draft.Ref, revision: draft.Revision,
		}, stdout, stderr)
	}
	streams := draftEditorStreams{stdin: os.Stdin, stdout: stdout, stderr: stderr, jsonOutput: *jsonOutput}
	updated, err := editDraftInput(ctx, service, draft.Ref, draft.Revision, input, *editor, editorArgs, streams)
	if err != nil {
		return failProjectedEmpty("drafts.edit", *jsonOutput, output, err, stdout, stderr)
	}
	output.draftMutationCompleted = true
	return writeDraftResponse(ctx, stdout, "drafts.edit", updated, *jsonOutput, output)
}

func editDraftInput(
	ctx context.Context,
	service *mail.Service,
	ref string,
	expectedRevision string,
	input mail.DraftInput,
	editor string,
	editorArgs []string,
	streams draftEditorStreams,
) (updated mail.Draft, resultErr error) {
	directory, err := os.MkdirTemp("", "mailcli-draft-edit-")
	if err != nil {
		return mail.Draft{}, fmt.Errorf("create secure draft editor directory: %w", err)
	}
	retainCandidate := false
	defer func() {
		if !retainCandidate {
			_ = os.RemoveAll(directory)
		}
	}()
	path := filepath.Join(directory, "draft.json")
	if err := writeDraftEditorFile(path, input); err != nil {
		return mail.Draft{}, err
	}
	command, arguments, err := resolveEditor(editor, editorArgs)
	if err != nil {
		return mail.Draft{}, err
	}
	arguments = append(arguments, path)
	process := exec.CommandContext(ctx, command, arguments...)
	updateAttempted := false
	defer func() {
		if resultErr == nil {
			return
		}
		retainCandidate = true
		if conflict, ok := errors.AsType[*mail.DraftRevisionConflict](resultErr); ok {
			conflict.CandidatePath = path
			return
		}
		resultErr = newDraftEditorError(resultErr, ref, expectedRevision, path, process.ProcessState, updateAttempted)
	}()
	if err := runDraftEditor(ctx, process, streams); err != nil {
		return mail.Draft{}, err
	}
	edited, err := readDraftInput(ctx, path)
	if err != nil {
		return mail.Draft{}, fmt.Errorf("validate edited draft: %w", err)
	}
	operationCtx, cancel := context.WithTimeout(ctx, draftUpdateTimeout)
	defer cancel()
	updateAttempted = true
	return service.UpdateDraft(operationCtx, mail.UpdateDraftRequest{
		Ref: ref, ExpectedRevision: expectedRevision, Input: edited,
	})
}

func writeDraftEditorFile(path string, input mail.DraftInput) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create draft editor file: %w", err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(input); err != nil {
		return errors.Join(fmt.Errorf("write draft editor file: %w", err), file.Close())
	}
	if err := file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync draft editor file: %w", err), file.Close())
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close draft editor file: %w", err)
	}
	return nil
}

func resolveEditor(explicit string, arguments []string) (string, []string, error) {
	if explicit != "" {
		return explicit, append([]string(nil), arguments...), nil
	}
	for _, variable := range []string{"VISUAL", "EDITOR"} {
		fields, err := splitEditorCommand(os.Getenv(variable))
		if err != nil {
			return "", nil, err
		}
		if len(fields) > 0 {
			return fields[0], append(fields[1:], arguments...), nil
		}
	}
	if _, err := os.Stat("/usr/bin/vi"); err != nil {
		return "", nil, &commandError{code: "editor_unavailable", message: "no editor configured; use --editor", flag: "--editor"}
	}
	return "/usr/bin/vi", append([]string(nil), arguments...), nil
}

func splitEditorCommand(value string) ([]string, error) {
	var fields []string
	var current strings.Builder
	var quote rune
	started := false
	escaped := false
	for _, char := range value {
		if escaped {
			current.WriteRune(char)
			started = true
			escaped = false
			continue
		}
		if char == '\\' {
			escaped = true
			started = true
			continue
		}
		if quote != 0 {
			if char == quote {
				quote = 0
				continue
			}
			current.WriteRune(char)
			started = true
			continue
		}
		switch char {
		case '\'', '"':
			quote = char
			started = true
		case ' ', '\t', '\n', '\r':
			if started {
				fields = append(fields, current.String())
				current.Reset()
				started = false
			}
		default:
			current.WriteRune(char)
			started = true
		}
	}
	if escaped || quote != 0 {
		return nil, &commandError{code: "invalid_editor", message: fmt.Sprintf("editor command has an unterminated quote or escape: %q", value)}
	}
	if started {
		fields = append(fields, current.String())
	}
	return fields, nil
}

func draftInputFromStored(draft mail.Draft) mail.DraftInput {
	body := draft.EditableBodySource()
	attachments := make([]string, 0, len(draft.Attachments))
	for _, attachment := range draft.Attachments {
		attachments = append(attachments, attachment.Path)
	}
	return mail.DraftInput{
		AccountRef: draft.AccountRef, From: draft.From, To: draft.To, CC: draft.CC, BCC: draft.BCC,
		Subject: draft.Subject, Body: body, BodyFormat: draft.BodyFormat,
		Attachments: attachments,
	}
}
