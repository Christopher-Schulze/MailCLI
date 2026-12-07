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
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
)

const (
	outputViewMetadata = "metadata"
	outputViewPlain    = "plain"
	outputViewFull     = "full"

	defaultMessageOutputView = outputViewMetadata
	defaultDraftOutputView   = outputViewPlain
	defaultRawOutputView     = outputViewFull

	defaultJSONOutputBytes    = int64(1 << 20)
	maximumJSONOutputBytes    = mail.MaximumRawSourceBytes
	maximumContentExportBytes = mail.MaximumRawSourceBytes
)

type projectionTarget string

const (
	projectionTargetMessage    projectionTarget = "message"
	projectionTargetDraft      projectionTarget = "draft"
	projectionTargetAttachment projectionTarget = "attachment"
	projectionTargetRaw        projectionTarget = "raw"
	projectionTargetDraftList  projectionTarget = "draft list"
	projectionTargetListPage   projectionTarget = "list page"
	projectionTargetSearchPage projectionTarget = "search page"
	// projectionTargetThreadPage selects thread members, which never read
	// reply metadata or excerpts.
	projectionTargetThreadPage projectionTarget = "thread page"
	// projectionTargetSignatureList selects signature entries of
	// signatures show, set and remove.
	projectionTargetSignatureList projectionTarget = "signature list"
)

type outputFlagState struct {
	flags    *flag.FlagSet
	view     *string
	fields   *string
	export   *string
	maxBytes *int64
}

type outputOptions struct {
	target                     projectionTarget
	view                       string
	fields                     map[string]struct{}
	fieldsProvided             bool
	exportPath                 string
	maxBytes                   int64
	stderr                     io.Writer
	allowExport                bool
	draftMutationCompleted     bool
	omitUnselectedMessageState bool
	readRecoveryArgs           []string
	// links reduces the URLs of the plain body; empty means full.
	links         mail.LinkMode
	recoveryRoute string
}

type projectionInfo struct {
	View   string   `json:"view"`
	Fields []string `json:"fields"`
}

type serializedProjection struct {
	message     *messageProjection
	draft       *draftProjection
	attachments *[]attachmentProjection
	drafts      *[]draftListEntryProjection
	signature   *signatureProjection
	signatures  *[]signatureProjection
	batch       *batchResultProjection
	thread      *messageThreadProjection
	hideRaw     bool
}

type messageProjection struct {
	Summary         mail.MessageSummary       `json:"summary"`
	ReplyTo         *string                   `json:"reply_to,omitempty"`
	To              *[]mail.Recipient         `json:"to,omitempty"`
	CC              *[]mail.Recipient         `json:"cc,omitempty"`
	BCC             *[]mail.Recipient         `json:"bcc,omitempty"`
	Headers         *string                   `json:"headers,omitempty"`
	HeaderFields    *[]mail.HeaderField       `json:"header_fields,omitempty"`
	Excerpt         *string                   `json:"excerpt,omitempty"`
	ExcerptComplete *bool                     `json:"excerpt_complete,omitempty"`
	ExcerptSource   *mail.ExcerptSource       `json:"excerpt_source,omitempty"`
	Content         *string                   `json:"content,omitempty"`
	ContentSource   *string                   `json:"content_source,omitempty"`
	ContentComplete *bool                     `json:"content_complete,omitempty"`
	MissingParts    *[]string                 `json:"missing_parts,omitempty"`
	Hydration       *mail.HydrationDiagnostic `json:"hydration,omitempty"`
	Attachments     *[]mail.Attachment        `json:"attachments,omitempty"`
}

type batchResultProjection struct {
	Operation   mail.BatchOperation         `json:"operation"`
	Concurrency int                         `json:"concurrency"`
	Total       int                         `json:"total"`
	Completed   int                         `json:"completed"`
	Failed      int                         `json:"failed"`
	Skipped     int                         `json:"skipped"`
	Uncertain   int                         `json:"uncertain"`
	Items       []batchItemResultProjection `json:"items"`
}

type batchItemResultProjection struct {
	ID              string                `json:"id"`
	State           mail.BatchItemState   `json:"state"`
	Message         *messageProjection    `json:"message,omitempty"`
	Projection      *projectionInfo       `json:"projection,omitempty"`
	MessageState    *mail.MessageSummary  `json:"message_state,omitempty"`
	SavedAttachment *mail.SavedAttachment `json:"saved_attachment,omitempty"`
	DeleteResult    *mail.DeleteResult    `json:"delete_result,omitempty"`
	Error           *mail.BatchItemError  `json:"error,omitempty"`
}

type draftProjection struct {
	Ref                *string                          `json:"ref,omitempty"`
	Revision           *string                          `json:"revision,omitempty"`
	Kind               *mail.DraftKind                  `json:"kind,omitempty"`
	AccountRef         *string                          `json:"account_ref,omitempty"`
	SourceRef          *string                          `json:"source_ref,omitempty"`
	ReplyAll           *bool                            `json:"reply_all,omitempty"`
	SourceMessageID    *string                          `json:"source_message_id,omitempty"`
	SourceReferences   *string                          `json:"source_references,omitempty"`
	From               *string                          `json:"from,omitempty"`
	To                 *[]mail.Recipient                `json:"to,omitempty"`
	CC                 *[]mail.Recipient                `json:"cc,omitempty"`
	BCC                *[]mail.Recipient                `json:"bcc,omitempty"`
	Subject            *string                          `json:"subject,omitempty"`
	Body               *string                          `json:"body,omitempty"`
	BodyFormat         *mail.DraftBodyFormat            `json:"body_format,omitempty"`
	BodySource         *string                          `json:"body_source,omitempty"`
	BodyHTML           *string                          `json:"body_html,omitempty"`
	ContentDiagnostics *[]mail.ContentDiagnostic        `json:"content_diagnostics,omitempty"`
	Attachments        *[]mail.DraftAttachment          `json:"attachments,omitempty"`
	SendBlockers       *[]string                        `json:"send_blockers,omitempty"`
	AttachmentCount    int                              `json:"attachment_count"`
	CreatedAt          *time.Time                       `json:"created_at,omitempty"`
	UpdatedAt          *time.Time                       `json:"updated_at,omitempty"`
	SendAttempt        *mail.DraftSendAttemptSummary    `json:"send_attempt,omitempty"`
	SaveAttempt        *mail.DraftSaveAttemptSummary    `json:"save_attempt,omitempty"`
	HandoffAttempt     *mail.DraftHandoffAttemptSummary `json:"handoff_attempt,omitempty"`
}

type draftListEntryProjection struct {
	Ref             *string                          `json:"ref,omitempty"`
	Kind            *mail.DraftKind                  `json:"kind,omitempty"`
	AccountRef      *string                          `json:"account_ref,omitempty"`
	Subject         *string                          `json:"subject,omitempty"`
	From            *string                          `json:"from,omitempty"`
	To              *[]mail.Recipient                `json:"to,omitempty"`
	CC              *[]mail.Recipient                `json:"cc,omitempty"`
	CreatedAt       *time.Time                       `json:"created_at,omitempty"`
	UpdatedAt       *time.Time                       `json:"updated_at,omitempty"`
	BodyFormat      *mail.DraftBodyFormat            `json:"body_format,omitempty"`
	AttachmentCount *int                             `json:"attachment_count,omitempty"`
	EverSent        *bool                            `json:"ever_sent,omitempty"`
	SendAttempt     *mail.DraftSendAttemptSummary    `json:"send_attempt,omitempty"`
	SaveAttempt     *mail.DraftSaveAttemptSummary    `json:"save_attempt,omitempty"`
	HandoffAttempt  *mail.DraftHandoffAttemptSummary `json:"handoff_attempt,omitempty"`
	StateError      *string                          `json:"state_error,omitempty"`
	AgeDays         *int                             `json:"age_days,omitempty"`
}

type attachmentProjection struct {
	ID         *string `json:"id,omitempty"`
	Name       *string `json:"name,omitempty"`
	MIMEType   *string `json:"mime_type,omitempty"`
	Size       *int64  `json:"size,omitempty"`
	SizeKnown  *bool   `json:"size_known,omitempty"`
	Downloaded *bool   `json:"downloaded,omitempty"`
}

type messageListPageProjection struct {
	Messages          []messagePageItemProjection `json:"messages"`
	NextCursor        string                      `json:"next_cursor,omitempty"`
	LocalCoverage     *mail.MessageListCoverage   `json:"local_coverage,omitempty"`
	EnrichmentMissing int                         `json:"enrichment_missing,omitempty"`
}

type messageThreadProjection struct {
	Ref            string                      `json:"ref"`
	ConversationID int64                       `json:"conversation_id"`
	Messages       []messagePageItemProjection `json:"messages"`
	Truncated      bool                        `json:"truncated"`
	NextCursor     string                      `json:"next_cursor,omitempty"`
	PrevCursor     string                      `json:"prev_cursor,omitempty"`
}

type searchPageProjection struct {
	Messages          []searchPageMessageProjection `json:"messages"`
	NextCursor        string                        `json:"next_cursor,omitempty"`
	Coverage          mail.SearchCoverage           `json:"coverage"`
	EnrichmentMissing int                           `json:"enrichment_missing,omitempty"`
}

type searchPageMessageProjection struct {
	Summary messagePageItemProjection `json:"summary"`
	Snippet *string                   `json:"snippet,omitempty"`
}

type messagePageItemProjection struct {
	Ref                  string                       `json:"ref"`
	MailboxRef           string                       `json:"mailbox_ref,omitempty"`
	Account              string                       `json:"account,omitempty"`
	MessageID            *string                      `json:"message_id,omitempty"`
	Subject              *string                      `json:"subject,omitempty"`
	Sender               *string                      `json:"sender,omitempty"`
	DateReceived         *string                      `json:"date_received,omitempty"`
	DateSent             *string                      `json:"date_sent,omitempty"`
	Read                 *bool                        `json:"read,omitempty"`
	Flagged              *bool                        `json:"flagged,omitempty"`
	Junk                 *bool                        `json:"junk,omitempty"`
	Deleted              *bool                        `json:"deleted,omitempty"`
	FlagsState           *string                      `json:"flags_state,omitempty"`
	Size                 *int64                       `json:"size,omitempty"`
	AttachmentCount      *int                         `json:"attachment_count,omitempty"`
	AttachmentCountState string                       `json:"attachment_count_state,omitempty"`
	ConversationID       *int64                       `json:"conversation_id,omitempty"`
	ServerTruth          *mail.ServerMutationEvidence `json:"server_truth,omitempty"`
	StalenessNote        *string                      `json:"staleness_note,omitempty"`
	InReplyTo            *[]string                    `json:"in_reply_to,omitempty"`
	References           *[]string                    `json:"references,omitempty"`
	From                 *mail.Recipient              `json:"from,omitempty"`
	ThreadingComplete    *bool                        `json:"threading_complete,omitempty"`
	Excerpt              *string                      `json:"excerpt,omitempty"`
	ExcerptComplete      *bool                        `json:"excerpt_complete,omitempty"`
	ExcerptSource        *mail.ExcerptSource          `json:"excerpt_source,omitempty"`
	EnrichmentError      string                       `json:"enrichment_error,omitempty"`
}

type outputSizeMeasurement string

const (
	outputSizeExact      outputSizeMeasurement = "exact"
	outputSizeLowerBound outputSizeMeasurement = "lower_bound"
)

type outputSizeEvidence struct {
	requiredBytes int64
	limitBytes    int64
	measured      outputSizeMeasurement
}

type outputTooLargeError struct {
	actual            int
	requiredBytes     int64
	limit             int64
	measured          outputSizeMeasurement
	target            string
	allowExport       bool
	completedDraftRef string
	recoveryRoute     string
}

func newOutputTooLargeError(requiredBytes, limitBytes int64, measured outputSizeMeasurement, target string) *outputTooLargeError {
	return &outputTooLargeError{
		requiredBytes: requiredBytes, limit: limitBytes, measured: measured, target: target,
	}
}

func (e *outputTooLargeError) Error() string {
	requiredBytes := e.requiredBytes
	if requiredBytes == 0 {
		requiredBytes = int64(e.actual)
	}
	if e.measured == outputSizeLowerBound {
		message := fmt.Sprintf("%s requires at least %d encoded JSON bytes, above the --max-bytes limit of %d",
			e.target, requiredBytes, e.limit)
		if e.recoveryRoute != "" {
			return message + "; " + e.recoveryRoute
		}
		return message
	}
	message := fmt.Sprintf(
		"%s JSON output is %d bytes, above the %d-byte limit",
		e.target, requiredBytes, e.limit,
	)
	if e.completedDraftRef != "" {
		return fmt.Sprintf("%s; draft mutation already completed; inspect with 'mailcli drafts inspect --ref %s --view full --json' instead of repeating the mutation", message, e.completedDraftRef)
	}
	if e.target == string(projectionTargetDraftList) {
		return message
	}
	if e.recoveryRoute != "" {
		return message + "; " + e.recoveryRoute
	}
	if e.allowExport {
		return message + "; use --export PATH with a content-capable view for complete content or raise --max-bytes"
	}
	return message + "; narrow --fields or raise --max-bytes"
}

func (e *outputTooLargeError) sizeEvidence() outputSizeEvidence {
	requiredBytes := e.requiredBytes
	if requiredBytes == 0 {
		requiredBytes = int64(e.actual)
	}
	measured := e.measured
	if measured == "" {
		measured = outputSizeExact
	}
	return outputSizeEvidence{requiredBytes: requiredBytes, limitBytes: e.limit, measured: measured}
}

func (e *outputTooLargeError) ErrorCode() string {
	return "output_too_large"
}

func addOutputFlags(flags *flag.FlagSet, target projectionTarget, defaultView string, allowExport bool) outputFlagState {
	state := outputFlagState{flags: flags}
	viewDescription := "JSON view: metadata, plain, or full"
	switch target {
	case projectionTargetAttachment:
		viewDescription = "JSON view: metadata or full"
	case projectionTargetRaw:
		viewDescription = "JSON view: full"
	}
	state.view = flags.String("view", defaultView, viewDescription)
	state.fields = flags.String("fields", "", "comma-separated JSON fields; mutually exclusive with --view")
	if allowExport {
		state.export = flags.String("export", "", "exclusive absolute path for complete content export")
	}
	state.maxBytes = flags.Int64("max-bytes", defaultJSONOutputBytes, "maximum JSON response bytes")
	return state
}

func (s outputFlagState) options(target projectionTarget) (outputOptions, error) {
	options := outputOptions{target: target, view: strings.ToLower(strings.TrimSpace(*s.view)), maxBytes: *s.maxBytes}
	options.allowExport = s.export != nil
	viewProvided, fieldsProvided, exportProvided := false, false, false
	s.flags.Visit(func(option *flag.Flag) {
		switch option.Name {
		case "view":
			viewProvided = true
		case "fields":
			fieldsProvided = true
		case "export":
			exportProvided = true
		}
	})
	options.fieldsProvided = fieldsProvided
	if err := validateOutputByteLimit(options.maxBytes); err != nil {
		return outputOptions{}, err
	}
	if viewProvided && fieldsProvided {
		return outputOptions{}, &commandError{code: "invalid_argument", message: "--view and --fields cannot be combined"}
	}
	if fieldsProvided {
		fields, err := parseProjectionFields(target, *s.fields)
		if err != nil {
			return outputOptions{}, err
		}
		options.fields = fields
		options.view = "custom"
	} else if !validProjectionView(target, options.view) {
		return outputOptions{}, &commandError{code: "invalid_argument", message: projectionViewError(target, options.view)}
	}
	if s.export != nil {
		options.exportPath = strings.TrimSpace(*s.export)
		if exportProvided && options.exportPath == "" {
			return outputOptions{}, &commandError{code: "invalid_argument", message: "--export requires an absolute path"}
		}
		if options.exportPath != "" && target != projectionTargetRaw && !options.includes("content") && !options.includes("body") {
			return outputOptions{}, &commandError{code: "invalid_argument", message: "--export requires a content-capable view or field"}
		}
		if options.exportPath != "" && options.view == outputViewMetadata {
			return outputOptions{}, &commandError{code: "invalid_argument", message: "--export cannot be combined with the metadata view"}
		}
		if options.exportPath != "" {
			if err := validateContentExportPath(options.exportPath); err != nil {
				return outputOptions{}, err
			}
		}
	}
	return options, nil
}

func validateOutputByteLimit(maxBytes int64) error {
	if maxBytes <= 0 || maxBytes > maximumJSONOutputBytes {
		return &commandError{code: "invalid_argument", message: fmt.Sprintf(
			"--max-bytes must be between 1 and %d", maximumJSONOutputBytes,
		)}
	}
	return nil
}

func validateContentExportPath(path string) error {
	if !filepath.IsAbs(path) {
		return &commandError{code: "invalid_argument", message: "content export path must be absolute"}
	}
	if _, err := os.Lstat(path); err == nil {
		return &commandError{code: "invalid_argument", message: "content export path already exists"}
	} else if !os.IsNotExist(err) {
		return &commandError{code: "invalid_argument", message: fmt.Sprintf("inspect content export path: %v", err)}
	}
	parent, err := os.Lstat(filepath.Dir(path))
	if err != nil {
		return &commandError{code: "invalid_argument", message: fmt.Sprintf("inspect content export directory: %v", err)}
	}
	if !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 {
		return &commandError{code: "invalid_argument", message: "content export parent is not a directory"}
	}
	return nil
}

func validProjectionView(target projectionTarget, view string) bool {
	switch target {
	case projectionTargetMessage, projectionTargetDraft:
		return view == outputViewMetadata || view == outputViewPlain || view == outputViewFull
	case projectionTargetAttachment:
		return view == outputViewMetadata || view == outputViewFull
	case projectionTargetRaw:
		return view == outputViewFull
	default:
		return false
	}
}

func projectionViewError(target projectionTarget, view string) string {
	switch target {
	case projectionTargetRaw:
		return fmt.Sprintf("unknown raw view %q; only full is supported", view)
	case projectionTargetAttachment:
		return fmt.Sprintf("unknown attachment view %q; choose metadata or full", view)
	default:
		return fmt.Sprintf("unknown %s view %q; choose metadata, plain, or full", target, view)
	}
}

type projectionInputKind uint8

const (
	projectionInputFlag projectionInputKind = iota
	projectionInputBatchItem
	projectionInputBatchDefaults
)

type projectionInputSource struct {
	kind      projectionInputKind
	itemIndex int
	itemID    string
}

func projectionValidationError(source projectionInputSource, field, detail string) error {
	name := "--" + field
	switch source.kind {
	case projectionInputBatchItem:
		name = fmt.Sprintf("batch read item %q at items[%d].%s", source.itemID, source.itemIndex, field)
	case projectionInputBatchDefaults:
		name = "batch defaults." + field
	}
	return &commandError{code: "invalid_argument", message: name + " " + detail}
}

func parseProjectionFields(target projectionTarget, value string) (map[string]struct{}, error) {
	return parseProjectionFieldsFrom(target, value, projectionInputSource{kind: projectionInputFlag})
}

func parseProjectionFieldsFrom(target projectionTarget, value string, source projectionInputSource) (map[string]struct{}, error) {
	if strings.TrimSpace(value) == "" {
		return nil, projectionValidationError(source, "fields", "must contain at least one field")
	}
	allowed := projectionFieldNames(target)
	fields := make(map[string]struct{})
	for raw := range strings.SplitSeq(value, ",") {
		field := strings.ToLower(strings.TrimSpace(raw))
		if field == "" {
			return nil, projectionValidationError(source, "fields", "contains an empty field")
		}
		if !slices.Contains(allowed, field) {
			return nil, projectionValidationError(source, "fields", fmt.Sprintf(
				"contains unknown %s field %q; allowed fields: %s", target, field, strings.Join(allowed, ", "),
			))
		}
		if _, duplicate := fields[field]; duplicate {
			return nil, projectionValidationError(source, "fields", fmt.Sprintf("contains duplicate %s field %q", target, field))
		}
		fields[field] = struct{}{}
	}
	if _, all := fields["all"]; all && len(fields) > 1 {
		return nil, projectionValidationError(source, "fields", "cannot combine all with other fields")
	}
	return fields, nil
}

func parsePageProjectionFields(target projectionTarget, value string) (map[string]struct{}, error) {
	return parseProjectionFields(target, value)
}

func parseBatchReadFields(fields []string, source projectionInputSource) (map[string]struct{}, error) {
	for _, field := range fields {
		if strings.Contains(field, ",") {
			return nil, projectionValidationError(source, "fields", "must contain one field name per array item")
		}
	}
	return parseProjectionFieldsFrom(projectionTargetMessage, strings.Join(fields, ","), source)
}

func pageProjectionOptions(
	flags *flag.FlagSet,
	target projectionTarget,
	value string,
) (map[string]struct{}, *projectionInfo, error) {
	provided := false
	flags.Visit(func(option *flag.Flag) {
		if option.Name == "fields" {
			provided = true
		}
	})
	if !provided {
		return nil, nil, nil
	}
	fields, err := parsePageProjectionFields(target, value)
	if err != nil {
		return nil, nil, err
	}
	selected := make([]string, 0, len(fields))
	for field := range fields {
		selected = append(selected, field)
	}
	sort.Strings(selected)
	return fields, &projectionInfo{View: "custom", Fields: selected}, nil
}

func batchReadOutputOptions(item mail.BatchItem, index int, maxBytes int64) (outputOptions, error) {
	source := projectionInputSource{kind: projectionInputBatchItem, itemIndex: index, itemID: item.ID}
	options := outputOptions{target: projectionTargetMessage, view: defaultMessageOutputView, maxBytes: maxBytes}
	if item.Links != nil {
		mode, err := mail.ParseLinkMode(*item.Links)
		if err != nil {
			return outputOptions{}, projectionValidationError(source, "links", err.Error())
		}
		options.links = mode
	}
	if item.View != nil {
		options.view = strings.ToLower(strings.TrimSpace(*item.View))
	}
	if item.Fields != nil {
		if item.View != nil {
			return outputOptions{}, projectionValidationError(source, "fields", "cannot be combined with view")
		}
		fields, err := parseBatchReadFields(*item.Fields, source)
		if err != nil {
			return outputOptions{}, err
		}
		options.fields, options.fieldsProvided, options.view = fields, true, "custom"
		return options, nil
	}
	if !validProjectionView(projectionTargetMessage, options.view) {
		return outputOptions{}, projectionValidationError(source, "view", projectionViewError(projectionTargetMessage, options.view))
	}
	options.omitUnselectedMessageState = options.view == outputViewMetadata
	return options, nil
}

func validateBatchReadDefaults(defaults *mail.BatchReadDefaults) error {
	if defaults == nil {
		return nil
	}
	source := projectionInputSource{kind: projectionInputBatchDefaults}
	if defaults.View != nil && defaults.Fields != nil {
		return projectionValidationError(source, "fields", "cannot be combined with view")
	}
	if defaults.Links != nil {
		if _, err := mail.ParseLinkMode(*defaults.Links); err != nil {
			return projectionValidationError(source, "links", err.Error())
		}
	}
	if defaults.View != nil {
		view := strings.ToLower(strings.TrimSpace(*defaults.View))
		if !validProjectionView(projectionTargetMessage, view) {
			return projectionValidationError(source, "view", projectionViewError(projectionTargetMessage, view))
		}
	}
	if defaults.Fields != nil {
		_, err := parseBatchReadFields(*defaults.Fields, source)
		return err
	}
	return nil
}

func projectBatchResult(
	result mail.BatchResult,
	items []mail.BatchItem,
	maxBytes int64,
	includeReadMessages bool,
	includeProjection bool,
	includeMutationEvidence bool,
	includeItemErrors bool,
) (*batchResultProjection, error) {
	if result.Operation == mail.BatchOperationRead && (includeReadMessages || includeProjection) && len(items) != len(result.Items) {
		return nil, fmt.Errorf("batch read result has %d items for %d requests", len(result.Items), len(items))
	}
	projection := &batchResultProjection{
		Operation: result.Operation, Concurrency: result.Concurrency, Total: result.Total,
		Completed: result.Completed, Failed: result.Failed, Skipped: result.Skipped,
		Uncertain: result.Uncertain, Items: make([]batchItemResultProjection, len(result.Items)),
	}
	for index, item := range result.Items {
		projected, err := projectBatchItem(
			item, index, result.Operation, items, maxBytes, includeReadMessages,
			includeProjection, includeMutationEvidence, includeItemErrors,
		)
		if err != nil {
			return nil, err
		}
		projection.Items[index] = projected
	}
	return projection, nil
}

func projectBatchItem(
	item mail.BatchItemResult,
	index int,
	operation mail.BatchOperation,
	items []mail.BatchItem,
	maxBytes int64,
	includeReadMessages bool,
	includeProjection bool,
	includeMutationEvidence bool,
	includeItemErrors bool,
) (batchItemResultProjection, error) {
	projected := batchItemResultProjection{ID: item.ID, State: item.State}
	if includeMutationEvidence {
		projected.MessageState = item.MessageState
		projected.SavedAttachment = item.SavedAttachment
		projected.DeleteResult = item.DeleteResult
	}
	if includeItemErrors {
		projected.Error = item.Error
	}
	if operation != mail.BatchOperationRead || (!includeReadMessages && !includeProjection) {
		return projected, nil
	}
	options, err := batchReadOutputOptions(items[index], index, maxBytes)
	if err != nil {
		return batchItemResultProjection{}, err
	}
	if includeProjection {
		projected.Projection = &projectionInfo{
			View: options.view, Fields: projectionFields(projectionTargetMessage, options, false),
		}
	}
	if includeReadMessages && item.Message != nil {
		projected.Message = messageProjectionFor(*item.Message, options, false)
	}
	return projected, nil
}

type projectionFieldRegistry struct {
	core     []string
	optional []string
}

func projectionRegistry(target projectionTarget) projectionFieldRegistry {
	switch target {
	case projectionTargetMessage:
		return projectionFieldRegistry{core: []string{"summary", "content_source", "content_complete", "missing_parts", "hydration"},
			optional: []string{"reply_to", "to", "cc", "bcc", "headers", "content", "attachments", "header_fields", "excerpt", "excerpt_complete", "excerpt_source"}}
	case projectionTargetDraft:
		return projectionFieldRegistry{core: []string{"ref", "revision", "kind", "account_ref", "subject", "body_format", "attachment_count", "created_at", "updated_at", "send_attempt", "save_attempt", "handoff_attempt"},
			optional: []string{"source_ref", "reply_all", "source_message_id", "source_references", "from", "to", "cc", "bcc", "body", "body_source", "body_html", "content_diagnostics", "attachments", "send_blockers"}}
	case projectionTargetAttachment:
		return projectionFieldRegistry{optional: []string{"id", "name", "mime_type", "size", "size_known", "downloaded"}}
	case projectionTargetRaw:
		return projectionFieldRegistry{optional: []string{"raw_source"}}
	case projectionTargetDraftList:
		return projectionFieldRegistry{core: []string{"ref", "kind", "account_ref", "subject", "from", "to", "cc", "body_format", "attachment_count", "ever_sent", "send_attempt", "save_attempt", "handoff_attempt", "state_error"},
			optional: []string{"age_days", "created_at", "updated_at"}}
	case projectionTargetListPage:
		return projectionFieldRegistry{core: []string{"ref"},
			optional: []string{"account", "attachment_count", "conversation_id", "date_received", "date_sent", "deleted", "excerpt", "excerpt_complete", "excerpt_source", "flagged", "flags_state", "from", "in_reply_to", "junk", "mailbox_ref", "message_id", "read", "references", "sender", "server_truth", "size", "staleness_note", "subject", "threading_complete"}}
	case projectionTargetThreadPage:
		return projectionFieldRegistry{core: []string{"ref"},
			optional: []string{"account", "attachment_count", "conversation_id", "date_received", "date_sent", "deleted", "flagged", "flags_state", "junk", "mailbox_ref", "message_id", "read", "sender", "server_truth", "size", "staleness_note", "subject"}}
	case projectionTargetSignatureList:
		return projectionFieldRegistry{core: []string{"account_id", "format", "from"}, optional: []string{"body"}}
	case projectionTargetSearchPage:
		return projectionFieldRegistry{core: []string{"ref"},
			optional: []string{"account", "attachment_count", "conversation_id", "date_received", "date_sent", "deleted", "excerpt", "excerpt_complete", "excerpt_source", "flagged", "flags_state", "from", "in_reply_to", "junk", "mailbox_ref", "message_id", "read", "references", "sender", "server_truth", "size", "snippet", "staleness_note", "subject", "threading_complete"}}
	default:
		return projectionFieldRegistry{}
	}
}

// projectionFieldNames lists the accepted values for each target's --fields selector.
func projectionFieldNames(target projectionTarget) []string {
	if target == projectionTargetDraftList {
		return append(slices.Clone(projectionRegistry(target).optional), "all")
	}
	return projectionOutputFieldNames(target)
}

func projectionOutputFieldNames(target projectionTarget) []string {
	registry := projectionRegistry(target)
	if len(registry.core)+len(registry.optional) == 0 {
		return nil
	}
	fields := append(slices.Clone(registry.core), registry.optional...)
	return append(fields, "all")
}

func projectionCoreFieldNames(target projectionTarget) []string {
	return slices.Clone(projectionRegistry(target).core)
}

func projectionOptionalFieldNames(target projectionTarget) []string {
	return slices.Clone(projectionRegistry(target).optional)
}

func projectMessageListPage(page mail.MessagePage, fields map[string]struct{}) any {
	if _, all := fields["all"]; all {
		return &page
	}
	var messages []messagePageItemProjection
	if page.Messages != nil {
		messages = make([]messagePageItemProjection, len(page.Messages))
		for index, message := range page.Messages {
			messages[index] = projectMessageSummary(message, fields)
		}
	}
	return messageListPageProjection{
		Messages: messages, NextCursor: page.NextCursor, LocalCoverage: page.LocalCoverage, EnrichmentMissing: page.EnrichmentMissing,
	}
}

func projectSearchPage(page mail.SearchPage, fields map[string]struct{}) any {
	if _, all := fields["all"]; all {
		return &page
	}
	var messages []searchPageMessageProjection
	if page.Messages != nil {
		messages = make([]searchPageMessageProjection, len(page.Messages))
		for index, message := range page.Messages {
			projected := searchPageMessageProjection{Summary: projectMessageSummary(message.Summary, fields)}
			if _, include := fields["snippet"]; include {
				snippet := message.Snippet
				projected.Snippet = &snippet
			}
			messages[index] = projected
		}
	}
	return searchPageProjection{
		Messages: messages, NextCursor: page.NextCursor, Coverage: page.Coverage, EnrichmentMissing: page.EnrichmentMissing,
	}
}

func projectMessageSummary(message mail.MessageSummary, fields map[string]struct{}) messagePageItemProjection {
	selected := func(name string) bool {
		_, include := fields[name]
		return include
	}
	projected := messagePageItemProjection{Ref: message.Ref, EnrichmentError: message.EnrichmentError}
	if message.FlagsState != "" && (selected("flags_state") || selected("read") || selected("flagged") || selected("junk") || selected("deleted")) {
		projected.FlagsState = &message.FlagsState
	}
	if selected("mailbox_ref") {
		projected.MailboxRef = message.MailboxRef
	}
	if selected("account") {
		projected.Account = message.Account
	}
	// Reply metadata and excerpts appear when the page requested them or the
	// field is named; an unrequested value would only be an empty placeholder.
	if message.ThreadingRequested || selected("in_reply_to") {
		inReplyTo := message.InReplyTo
		if inReplyTo == nil {
			inReplyTo = []string{}
		}
		projected.InReplyTo = &inReplyTo
	}
	if message.ThreadingRequested || selected("references") {
		references := message.References
		if references == nil {
			references = []string{}
		}
		projected.References = &references
	}
	if message.ThreadingRequested || selected("from") {
		projected.From = &message.From
	}
	if message.ThreadingRequested || selected("threading_complete") {
		projected.ThreadingComplete = &message.ThreadingComplete
	}
	if message.ExcerptRequested || selected("excerpt") {
		projected.Excerpt = &message.Excerpt
	}
	if message.ExcerptRequested || selected("excerpt_complete") {
		projected.ExcerptComplete = &message.ExcerptComplete
	}
	if message.ExcerptRequested || selected("excerpt_source") {
		source := message.ExcerptSource
		if source == "" {
			source = mail.ExcerptSourceUnavailable
		}
		projected.ExcerptSource = &source
	}
	if _, include := fields["message_id"]; include {
		projected.MessageID = &message.MessageID
	}
	if _, include := fields["subject"]; include {
		projected.Subject = &message.Subject
	}
	if _, include := fields["sender"]; include {
		projected.Sender = &message.Sender
	}
	if _, include := fields["date_received"]; include {
		projected.DateReceived = &message.DateReceived
	}
	if _, include := fields["date_sent"]; include {
		projected.DateSent = &message.DateSent
	}
	if _, include := fields["read"]; include {
		projected.Read = &message.Read
	}
	if _, include := fields["flagged"]; include {
		projected.Flagged = &message.Flagged
	}
	if _, include := fields["junk"]; include {
		projected.Junk = &message.Junk
	}
	if _, include := fields["deleted"]; include {
		projected.Deleted = &message.Deleted
	}
	if _, include := fields["size"]; include {
		projected.Size = &message.Size
	}
	if _, include := fields["attachment_count"]; include {
		projected.AttachmentCount = &message.AttachmentCount
		projected.AttachmentCountState = message.AttachmentCountState
	}
	if _, include := fields["conversation_id"]; include {
		projected.ConversationID = &message.ConversationID
	}
	if _, include := fields["server_truth"]; include {
		projected.ServerTruth = message.ServerTruth
	}
	if _, include := fields["staleness_note"]; include {
		projected.StalenessNote = &message.StalenessNote
	}
	return projected
}

func messageReadIntentForProjection(options outputOptions) mail.MessageReadIntent {
	if options.exportPath != "" || options.includes("content") {
		return mail.MessageReadIntentFull
	}
	if !options.fieldsProvided && options.view == outputViewMetadata {
		// The metadata view is headers only: attachments and completeness
		// need the whole MIME tree, which costs a full IMAP fetch when the
		// message is not downloaded.
		return mail.MessageReadIntentHeaders
	}
	if slices.ContainsFunc([]string{"content_source", "content_complete", "missing_parts", "hydration", "attachments"}, options.includes) {
		return mail.MessageReadIntentAttachments
	}
	if slices.ContainsFunc([]string{"summary", "reply_to", "to", "cc", "bcc", "headers", "header_fields", "excerpt", "excerpt_complete", "excerpt_source"}, options.includes) {
		return mail.MessageReadIntentHeaders
	}
	return mail.MessageReadIntentIndex
}

func messageStateProjectionRequired(options outputOptions, retainContent bool) bool {
	if !options.omitUnselectedMessageState || retainContent {
		return true
	}
	if !options.fieldsProvided {
		return options.view != outputViewMetadata
	}
	return slices.ContainsFunc([]string{"content", "content_source", "content_complete", "missing_parts", "hydration"}, options.includes)
}

func messageStateProjectionField(field string) bool {
	switch field {
	case "content_source", "content_complete", "missing_parts", "hydration":
		return true
	default:
		return false
	}
}

//go:noinline
func (o outputOptions) includes(field string) bool {
	if o.fieldsProvided {
		if (o.target == projectionTargetListPage || o.target == projectionTargetSearchPage || o.target == projectionTargetThreadPage) && field == "flags_state" {
			for _, peer := range []string{"read", "flagged", "junk", "deleted"} {
				if _, selected := o.fields[peer]; selected {
					return true
				}
			}
		}
		if o.target == projectionTargetMessage && (field == "excerpt" || field == "excerpt_complete" || field == "excerpt_source") {
			for _, peer := range []string{"excerpt", "excerpt_complete", "excerpt_source"} {
				if _, selected := o.fields[peer]; selected {
					return true
				}
			}
		}
		if _, all := o.fields["all"]; all {
			return true
		}
		_, ok := o.fields[field]
		return ok
	}
	switch o.view {
	case outputViewFull:
		// header_fields repeats the headers block field by field; it is
		// returned only when selected explicitly.
		return o.target != projectionTargetMessage || field != "header_fields"
	case outputViewPlain:
		return field != "headers" && field != "body_source" && field != "body_html" && !newMessageMetadataField(field)
	case outputViewMetadata:
		if o.target == projectionTargetMessage && field == "attachments" {
			return false
		}
		return field != "headers" && field != "content" && field != "body" && field != "body_source" && field != "body_html" && !newMessageMetadataField(field)
	default:
		return false
	}
}

func projectionFields(target projectionTarget, options outputOptions, contentRetained bool) []string {
	names := projectionOutputFieldNames(target)
	fields := make([]string, 0, len(names))
	for _, field := range names {
		if field == "all" {
			continue
		}
		if messageStateProjectionField(field) && !messageStateProjectionRequired(options, contentRetained) {
			continue
		}
		if options.exportPath != "" && (field == "content" || field == "body" || field == "body_source" || field == "body_html") {
			continue
		}
		if options.includes(field) || requiredProjectionField(target, field, contentRetained) {
			fields = append(fields, field)
		}
	}
	sort.Strings(fields)
	return fields
}

//go:noinline
func requiredProjectionField(target projectionTarget, field string, contentRetained bool) bool {
	return slices.Contains(projectionRegistry(target).core, field) ||
		target == projectionTargetMessage && contentRetained && field == "content"
}

func messageProjectionFor(message mail.Message, options outputOptions, retainContent bool) *messageProjection {
	projection := &messageProjection{Summary: message.Summary}
	if messageStateProjectionRequired(options, retainContent) {
		projection.ContentSource = &message.ContentSource
		projection.ContentComplete = &message.ContentComplete
		missing := nonNilSlice(message.MissingParts)
		projection.MissingParts = &missing
		projection.Hydration = message.Hydration
	}
	if options.includes("reply_to") {
		projection.ReplyTo = &message.ReplyTo
	}
	if options.includes("to") {
		projection.To = &message.To
	}
	if options.includes("cc") {
		projection.CC = &message.CC
	}
	if options.includes("bcc") {
		projection.BCC = &message.BCC
	}
	if options.includes("headers") {
		projection.Headers = &message.Headers
	}
	if options.includes("header_fields") {
		fields, _ := mail.ParseHeaderFields(message.Headers)
		projection.HeaderFields = &fields
	}
	if options.includes("excerpt") || options.includes("excerpt_complete") || options.includes("excerpt_source") {
		projection.Excerpt = &message.Summary.Excerpt
		projection.ExcerptComplete = &message.Summary.ExcerptComplete
		source := message.Summary.ExcerptSource
		if source == "" {
			source = mail.ExcerptSourceUnavailable
		}
		projection.ExcerptSource = &source
	}
	if (options.includes("content") || retainContent) && options.exportPath == "" {
		content := mail.ShortenLinks(message.Content, options.links)
		projection.Content = &content
	}
	if options.includes("attachments") {
		projection.Attachments = &message.Attachments
	}
	return projection
}

// nonNilSlice keeps an empty list a JSON array instead of null.
func nonNilSlice[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func draftProjectionFor(draft mail.Draft, options outputOptions) *draftProjection {
	projection := &draftProjection{AttachmentCount: len(draft.Attachments)}
	for _, field := range projectionFieldNames(projectionTargetDraft) {
		if options.exportPath != "" && (field == "body" || field == "body_source" || field == "body_html") {
			continue
		}
		if !options.includes(field) && !requiredProjectionField(projectionTargetDraft, field, false) {
			continue
		}
		switch field {
		case "ref":
			projection.Ref = &draft.Ref
		case "revision":
			projection.Revision = &draft.Revision
		case "kind":
			projection.Kind = &draft.Kind
		case "account_ref":
			projection.AccountRef = &draft.AccountRef
		case "source_ref":
			projection.SourceRef = &draft.SourceRef
		case "reply_all":
			projection.ReplyAll = &draft.ReplyAll
		case "source_message_id":
			projection.SourceMessageID = &draft.SourceMessageID
		case "source_references":
			projection.SourceReferences = &draft.SourceReferences
		case "from":
			projection.From = &draft.From
		case "to":
			recipients := nonNilSlice(draft.To)
			projection.To = &recipients
		case "cc":
			recipients := nonNilSlice(draft.CC)
			projection.CC = &recipients
		case "bcc":
			recipients := nonNilSlice(draft.BCC)
			projection.BCC = &recipients
		case "subject":
			projection.Subject = &draft.Subject
		case "body":
			projection.Body = &draft.Body
		case "body_format":
			projection.BodyFormat = &draft.BodyFormat
		case "body_source":
			projection.BodySource = &draft.BodySource
		case "body_html":
			projection.BodyHTML = &draft.BodyHTML
		case "content_diagnostics":
			diagnostics := nonNilSlice(draft.ContentDiagnostics)
			projection.ContentDiagnostics = &diagnostics
		case "attachments":
			attachments := nonNilSlice(draft.Attachments)
			projection.Attachments = &attachments
		case "attachment_count":
			projection.AttachmentCount = len(draft.Attachments)
		case "send_blockers":
			blockers := mail.SendBlockers(draft)
			projection.SendBlockers = &blockers
		case "created_at":
			projection.CreatedAt = &draft.CreatedAt
		case "updated_at":
			projection.UpdatedAt = &draft.UpdatedAt
		case "send_attempt":
			projection.SendAttempt = draftSendAttemptProjection(draft.SendAttempt)
		case "save_attempt":
			projection.SaveAttempt = draftSaveAttemptProjection(draft.SaveAttempt)
		case "handoff_attempt":
			projection.HandoffAttempt = mail.DraftHandoffAttemptSummaryFrom(draft.HandoffAttempt)
		}
	}
	return projection
}

func draftSendAttemptProjection(attempt *mail.SendAttempt) *mail.DraftSendAttemptSummary {
	if attempt == nil {
		return nil
	}
	summary := &mail.DraftSendAttemptSummary{
		ID: attempt.ID, StartedAt: attempt.StartedAt, UpdatedAt: attempt.UpdatedAt,
		DraftRevision: attempt.DraftRevision,
		MessageID:     attempt.MessageID, EnvelopeFingerprint: attempt.EnvelopeFingerprint,
		MIMEFingerprint: attempt.MIMEFingerprint, Outcome: attempt.Outcome,
		InvocationStarted: attempt.InvocationStarted, AcceptedByMail: attempt.AcceptedByMail,
		SentStoreObserved: attempt.SentStoreObserved,
		SentCopyObserved:  attempt.SentStoreObserved, ObservedMessageRef: attempt.ObservedMessageRef,
	}
	if attempt.RecoveryIdentity != nil {
		identity := *attempt.RecoveryIdentity
		summary.RecoveryIdentity = &identity
	}
	if attempt.Transport != nil {
		transport := *attempt.Transport
		summary.Transport = &transport
		summary.SubmissionAccepted = transport.SubmissionAccepted || strings.TrimSpace(transport.ServerResponse) != ""
	}
	if attempt.ObservationBaseline != nil {
		baseline := *attempt.ObservationBaseline
		baseline.SentMailboxIDs = append([]int64(nil), attempt.ObservationBaseline.SentMailboxIDs...)
		summary.ObservationBaseline = &baseline
	}
	return summary
}

func draftSaveAttemptProjection(attempt *mail.DraftSaveAttempt) *mail.DraftSaveAttemptSummary {
	if attempt == nil {
		return nil
	}
	return &mail.DraftSaveAttemptSummary{
		ID: attempt.ID, StartedAt: attempt.StartedAt, UpdatedAt: attempt.UpdatedAt,
		InvocationStarted: attempt.InvocationStarted, AcceptedByMail: attempt.AcceptedByMail,
		ObservedMessageRef: attempt.ObservedMessageRef, ObservationBaseline: attempt.ObservationBaseline,
	}
}

func attachmentProjections(values []mail.Attachment, options outputOptions) []attachmentProjection {
	result := make([]attachmentProjection, 0, len(values))
	allFields := !options.fieldsProvided
	for index := range values {
		value := &values[index]
		projection := attachmentProjection{}
		if allFields || options.includes("id") {
			projection.ID = &value.ID
		}
		if allFields || options.includes("name") {
			projection.Name = &value.Name
		}
		if allFields || options.includes("mime_type") {
			projection.MIMEType = value.MIMEType
		}
		if allFields || options.includes("size") {
			projection.Size = &value.Size
		}
		if allFields || options.includes("size_known") {
			projection.SizeKnown = &value.SizeKnown
		}
		if allFields || options.includes("downloaded") {
			projection.Downloaded = &value.Downloaded
		}
		result = append(result, projection)
	}
	return result
}

func projectedMessageData(data responseData, message mail.Message, options outputOptions, failed bool) responseData {
	retainContent := failed && options.exportPath == "" && message.Hydration != nil && !message.ContentComplete && message.Content != ""
	data.Projection = &projectionInfo{View: options.view, Fields: projectionFields(projectionTargetMessage, options, retainContent)}
	data.serialization = &serializedProjection{message: messageProjectionFor(message, options, retainContent)}
	return data
}

func projectedDraftData(data responseData, draft mail.Draft, options outputOptions) responseData {
	data.Projection = &projectionInfo{View: options.view, Fields: projectionFields(projectionTargetDraft, options, false)}
	data.serialization = &serializedProjection{draft: draftProjectionFor(draft, options)}
	return data
}

func projectedMessageThreadData(data responseData, thread mail.MessageThread, fields map[string]struct{}) responseData {
	if _, all := fields["all"]; all {
		return data
	}
	var messages []messagePageItemProjection
	if thread.Messages != nil {
		messages = make([]messagePageItemProjection, len(thread.Messages))
		for index, message := range thread.Messages {
			messages[index] = projectMessageSummary(message, fields)
		}
	}
	data.serialization = &serializedProjection{thread: &messageThreadProjection{
		Ref: thread.Ref, ConversationID: thread.ConversationID, Messages: messages,
		Truncated: thread.Truncated, NextCursor: thread.NextCursor, PrevCursor: thread.PrevCursor,
	}}
	return data
}

// signatureProjection keeps the signature identity; the body appears only
// when named or with all.
type signatureProjection struct {
	AccountID string               `json:"account_id"`
	From      string               `json:"from"`
	Format    mail.DraftBodyFormat `json:"format"`
	Body      *string              `json:"body,omitempty"`
}

func projectedSignatureData(data responseData, options outputOptions) responseData {
	if !options.fieldsProvided {
		return data
	}
	data.Projection = &projectionInfo{View: "custom", Fields: projectionFields(projectionTargetSignatureList, options, false)}
	project := func(entry mail.Signature) signatureProjection {
		projected := signatureProjection{AccountID: entry.AccountID, From: entry.From, Format: entry.Format}
		if options.includes("body") {
			projected.Body = &entry.Body
		}
		return projected
	}
	serialization := &serializedProjection{}
	if data.Signature != nil {
		projected := project(*data.Signature)
		serialization.signature = &projected
	}
	if data.Signatures != nil {
		values := make([]signatureProjection, len(*data.Signatures))
		for index, entry := range *data.Signatures {
			values[index] = project(entry)
		}
		serialization.signatures = &values
	}
	data.serialization = serialization
	return data
}

func projectedDraftListData(data responseData, entries []draftListEntry, options outputOptions) responseData {
	if !options.fieldsProvided {
		return data
	}
	data.Projection = &projectionInfo{View: "custom", Fields: projectionFields(projectionTargetDraftList, options, false)}
	values := make([]draftListEntryProjection, len(entries))
	for index, entry := range entries {
		values[index] = draftListEntryProjectionFor(entry, options)
	}
	data.serialization = &serializedProjection{drafts: &values}
	return data
}

func draftListEntryProjectionFor(entry draftListEntry, options outputOptions) draftListEntryProjection {
	projection := draftListEntryProjection{Ref: &entry.Ref}
	if entry.StateError != "" {
		projection.StateError = &entry.StateError
		return projection
	}
	projection.Kind = &entry.Kind
	projection.AccountRef = &entry.AccountRef
	projection.Subject = &entry.Subject
	projection.From = &entry.From
	projection.To = &entry.To
	projection.CC = &entry.CC
	projection.BodyFormat = &entry.BodyFormat
	projection.AttachmentCount = &entry.AttachmentCount
	projection.EverSent = &entry.EverSent
	projection.SendAttempt = entry.SendAttempt
	projection.SaveAttempt = entry.SaveAttempt
	projection.HandoffAttempt = entry.HandoffAttempt
	if options.includes("created_at") {
		projection.CreatedAt = &entry.CreatedAt
	}
	if options.includes("updated_at") {
		projection.UpdatedAt = &entry.UpdatedAt
	}
	if options.includes("age_days") {
		projection.AgeDays = &entry.AgeDays
	}
	return projection
}

func projectedAttachmentData(data responseData, attachments []mail.Attachment, options outputOptions) responseData {
	data.Projection = &projectionInfo{View: options.view, Fields: projectionFields(projectionTargetAttachment, options, false)}
	values := attachmentProjections(attachments, options)
	data.serialization = &serializedProjection{attachments: &values}
	return data
}

func projectedRawData(data responseData, options outputOptions, hideRaw bool) responseData {
	fields := []string{}
	if data.RawSource != nil && !hideRaw {
		fields = projectionFields(projectionTargetRaw, options, false)
	}
	data.Projection = &projectionInfo{View: options.view, Fields: fields}
	data.serialization = &serializedProjection{hideRaw: hideRaw || !options.includes("raw_source")}
	return data
}

func failProjectedMessage(
	command string,
	jsonOutput bool,
	message mail.Message,
	options outputOptions,
	err error,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if !jsonOutput {
		return failCommand(command, false, err, stdout, stderr)
	}
	return writeProjectedFailure(stdout, command, responseData{Message: &message}, options, err, true)
}

func failProjectedDraft(
	command string,
	jsonOutput bool,
	draft mail.Draft,
	options outputOptions,
	err error,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if !jsonOutput {
		writeLine(stderr, err)
		return commandExitCodeFor(command, err, options.draftMutationCompleted)
	}
	return writeProjectedFailure(stdout, command, responseData{
		Draft: &draft, draftMutationCompleted: options.draftMutationCompleted,
	}, options, err, false)
}

func failProjectedEmpty(
	command string,
	jsonOutput bool,
	options outputOptions,
	err error,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if !jsonOutput {
		return failCommand(command, false, err, stdout, stderr)
	}
	return writeProjectedFailure(stdout, command, responseData{}, options, err, false)
}

func exportMessageBody(ctx context.Context, message mail.Message, path string) (mail.ContentExport, error) {
	if !message.ContentComplete {
		return mail.ContentExport{}, &commandError{
			code: "content_incomplete", message: "message content is incomplete; export requires content_complete:true",
		}
	}
	if int64(len(message.Content)) > maximumContentExportBytes {
		return mail.ContentExport{}, &commandError{
			code: "content_export_too_large", message: "message content exceeds the 64 MiB export limit",
		}
	}
	return mail.WriteExclusiveContent(ctx, path, func(writer io.Writer) error {
		_, err := io.WriteString(writer, message.Content)
		return err
	})
}

func writeProjectedSuccess(stdout io.Writer, command string, data responseData, options outputOptions) int {
	data = dataForProjection(data, options, false)
	if options.target == projectionTargetRaw && data.RawSource != nil && !data.serialization.hideRaw && len(*data.RawSource) >= 64<<10 {
		return writeLargeRawSuccess(stdout, command, data, options)
	}
	payload, err := marshalEnvelope(envelope{SchemaVersion: schemaVersion, OK: true, Command: command, Data: data})
	if err != nil {
		return 1
	}
	if int64(len(payload)) > options.maxBytes {
		limitErr := newOutputTooLargeError(int64(len(payload)), options.maxBytes, outputSizeExact, string(options.target))
		limitErr.actual = len(payload)
		limitErr.allowExport, limitErr.recoveryRoute = options.allowExport, options.recoveryRoute
		if data.draftMutationCompleted && data.Draft != nil {
			limitErr.completedDraftRef = data.Draft.Ref
		}
		return writeProjectedFailure(stdout, command, data, options, limitErr, false)
	}
	return writeEnvelopeBytes(stdout, payload)
}

// Encode the small envelope first. A large raw source can then be admitted at
// its exact escaped size without materializing a rejected response.
func writeLargeRawSuccess(stdout io.Writer, command string, data responseData, options outputOptions) int {
	raw := *data.RawSource
	empty := ""
	data.RawSource = &empty
	frame, err := marshalEnvelope(envelope{SchemaVersion: schemaVersion, OK: true, Command: command, Data: data})
	if err != nil {
		return 1
	}
	const marker = `"raw_source":""`
	start := bytes.Index(frame, []byte(marker))
	if start < 0 {
		return 1
	}
	start += len(marker) - 2
	encodedBytes := jsonStringOutputBytes(raw)
	required := int64(len(frame)) + encodedBytes - 2
	if required > options.maxBytes {
		limitErr := newOutputTooLargeError(required, options.maxBytes, outputSizeExact, string(options.target))
		limitErr.actual = int(required)
		limitErr.allowExport, limitErr.recoveryRoute = options.allowExport, options.recoveryRoute
		return writeProjectedFailure(stdout, command, data, options, limitErr, false)
	}
	if encodedBytes == int64(len(raw))+2 {
		if writeEnvelopeBytes(stdout, frame[:start+1]) != 0 {
			return 1
		}
		if n, err := io.WriteString(stdout, raw); err != nil || n != len(raw) {
			return 1
		}
		return writeEnvelopeBytes(stdout, frame[start+1:])
	}
	body, err := marshalCLIJSON(raw)
	if err != nil || writeEnvelopeBytes(stdout, frame[:start]) != 0 || writeEnvelopeBytes(stdout, body) != 0 {
		return 1
	}
	return writeEnvelopeBytes(stdout, frame[start+2:])
}

func writeProjectedFailure(stdout io.Writer, command string, data responseData, options outputOptions, err error, failed bool) int {
	data = dataForProjection(data, options, failed)
	var payload []byte
	var marshalErr error
	if _, ok := errors.AsType[*outputTooLargeError](err); !ok {
		payload, marshalErr = marshalEnvelope(envelope{
			SchemaVersion: schemaVersion, OK: false, Command: command, Data: data,
			Error: newErrorData(command, data, err),
		})
	}
	if payload == nil || marshalErr != nil || int64(len(payload)) > options.maxBytes {
		// An error envelope must remain parseable even when the requested view is
		// too large. Keep the identity and recovery evidence that fits without
		// replaying the omitted body or headers.
		if data.listRecovery != nil {
			fallback := responseData{
				ContentSource: data.ContentSource, ContentComplete: data.ContentComplete,
				MissingParts: data.MissingParts,
				Projection:   &projectionInfo{View: options.view, Fields: []string{}},
				listRecovery: data.listRecovery,
			}
			payload, marshalErr = marshalEnvelope(envelope{
				SchemaVersion: schemaVersion, OK: false, Command: command, Data: fallback,
				Error: newErrorData(command, fallback, err),
			})
		} else if options.target == projectionTargetDraftList {
			fallback := responseData{draftListRecovery: data.draftListRecovery}
			payload, marshalErr = marshalEnvelope(envelope{
				SchemaVersion: schemaVersion, OK: false, Command: command, Data: fallback,
				Error: newErrorData(command, fallback, err),
			})
		} else {
			fallbackOptions := options
			fallbackOptions.fields = map[string]struct{}{}
			fallbackOptions.fieldsProvided = true
			fallback := dataForProjection(data, fallbackOptions, false)
			fallback.Projection = &projectionInfo{View: options.view, Fields: fallback.Projection.Fields}
			payload, marshalErr = marshalEnvelope(envelope{
				SchemaVersion: schemaVersion, OK: false, Command: command, Data: fallback,
				Error: newErrorData(command, fallback, err),
			})
		}
	}
	if marshalErr != nil {
		return 1
	}
	if code := writeEnvelopeBytes(stdout, payload); code != 0 {
		return code
	}
	return commandExitCodeFor(command, err, len(data.PartialEffects) > 0 || data.draftMutationCompleted || data.ContentExport != nil)
}

func errorCode(err error) string {
	var typed codedError
	if errors.As(err, &typed) && typed.ErrorCode() != "" {
		if typed.ErrorCode() == "account_configuration_failed" {
			if _, ok := errors.AsType[*privatefile.UnsafeDirectoryAncestor](err); ok {
				return linuxPrivatePathUnsafeCode
			}
		}
		return typed.ErrorCode()
	}
	if code := mail.ContextErrorCode(err); code != "" {
		return code
	}
	return "operation_failed"
}

func dataForProjection(data responseData, options outputOptions, failed bool) responseData {
	data.readRecoveryArgs = options.readRecoveryArgs
	switch options.target {
	case projectionTargetMessage:
		if data.Message != nil {
			return projectedMessageData(data, *data.Message, options, failed)
		}
		data.Projection = &projectionInfo{View: options.view, Fields: []string{}}
	case projectionTargetDraft:
		if data.Draft != nil {
			return projectedDraftData(data, *data.Draft, options)
		}
		data.Projection = &projectionInfo{View: options.view, Fields: []string{}}
	case projectionTargetDraftList:
		if data.Drafts != nil {
			return projectedDraftListData(data, *data.Drafts, options)
		}
	case projectionTargetAttachment:
		if data.Attachments != nil {
			return projectedAttachmentData(data, *data.Attachments, options)
		}
		data.Projection = &projectionInfo{View: options.view, Fields: []string{}}
	case projectionTargetRaw:
		return projectedRawData(data, options, options.exportPath != "")
	}
	return data
}

func marshalEnvelope(value envelope) ([]byte, error) {
	validationFailure := value.Error != nil && value.Error.Guidance != nil &&
		value.Error.Guidance.Phase == mail.OperationPhaseValidation
	if value.Data.StoreProfile == nil && invocationStoreProfile != nil && !validationFailure {
		value.Data.StoreProfile = invocationStoreProfile
	}
	value.Next = envelopeNextAction(value)
	if value.Error != nil && value.Error.outputSize != nil {
		requiredBytes := value.Error.outputSize.requiredBytes
		limitBytes := value.Error.outputSize.limitBytes
		value.Data.RequiredBytes = &requiredBytes
		value.Data.LimitBytes = &limitBytes
		value.Data.Measured = string(value.Error.outputSize.measured)
	}
	payload, err := marshalCLIJSON(value)
	if err != nil {
		return nil, err
	}
	return append(payload, '\n'), nil
}

func marshalCLIJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	payload := buffer.Bytes()
	if len(payload) == 0 || payload[len(payload)-1] != '\n' {
		return nil, errors.New("JSON encoder omitted its terminating newline")
	}
	return payload[:len(payload)-1], nil
}

// jsonStringOutputBytes matches marshalCLIJSON's JSON string encoding without
// allocating the encoded copy needed only for batch admission.
func jsonStringOutputBytes(value string) int64 {
	encodedBytes := int64(2)
	for index := 0; index < len(value); {
		current := value[index]
		if current < utf8.RuneSelf {
			switch current {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				encodedBytes += 2
			case 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x0b, 0x0e, 0x0f,
				0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19,
				0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f:
				encodedBytes += 6
			default:
				encodedBytes++
			}
			index++
			continue
		}
		rune, width := utf8.DecodeRuneInString(value[index:])
		if rune == utf8.RuneError && width == 1 {
			encodedBytes += 3
		} else if rune == 0x2028 || rune == 0x2029 {
			encodedBytes += 6
		} else {
			encodedBytes += int64(width)
		}
		index += width
	}
	return encodedBytes
}

func writeEnvelopeBytes(writer io.Writer, payload []byte) int {
	written, err := writer.Write(payload)
	if err != nil || written != len(payload) {
		return 1
	}
	return 0
}

// MarshalJSONTo encodes the data object straight into the envelope encoder
// with its options, so the envelope does not copy and re-validate a separately
// encoded data object.
func (data responseData) MarshalJSONTo(encoder *jsontext.Encoder) error {
	type responseDataAlias responseData
	copy := responseDataAlias(data)
	projection := data.serialization
	if projection == nil {
		return jsonv2.MarshalEncode(encoder, copy)
	}
	if projection.hideRaw {
		copy.RawSource = nil
	}
	// Projection constructors select one target. Shadow its field with the
	// typed view so encoding visits body strings once, without RawMessage copies.
	switch {
	case data.Message != nil && projection.message != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Message *messageProjection `json:"message,omitempty"`
		}{&copy, projection.message})
	case data.Draft != nil && projection.draft != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Draft *draftProjection `json:"draft,omitempty"`
		}{&copy, projection.draft})
	case data.Attachments != nil && projection.attachments != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Attachments *[]attachmentProjection `json:"attachments,omitempty"`
		}{&copy, projection.attachments})
	case data.Drafts != nil && projection.drafts != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Drafts *[]draftListEntryProjection `json:"drafts,omitempty"`
		}{&copy, projection.drafts})
	case data.Signature != nil && projection.signature != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Signature *signatureProjection `json:"signature,omitempty"`
		}{&copy, projection.signature})
	case data.Signatures != nil && projection.signatures != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Signatures *[]signatureProjection `json:"signatures,omitempty"`
		}{&copy, projection.signatures})
	case data.BatchResult != nil && projection.batch != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			BatchResult *batchResultProjection `json:"batch_result,omitempty"`
		}{&copy, projection.batch})
	case data.Thread != nil && projection.thread != nil:
		return jsonv2.MarshalEncode(encoder, struct {
			*responseDataAlias
			Thread *messageThreadProjection `json:"thread,omitempty"`
		}{&copy, projection.thread})
	default:
		return jsonv2.MarshalEncode(encoder, copy)
	}
}
