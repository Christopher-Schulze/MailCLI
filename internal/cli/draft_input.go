package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	stdmail "net/mail"
	"strings"

	mailmodel "mailcli/internal/mail"
)

type trackedStringFlag struct {
	value string
	set   bool
}

func (value *trackedStringFlag) String() string {
	return value.value
}

func (value *trackedStringFlag) Set(input string) error {
	value.value = input
	value.set = true
	return nil
}

type repeatableStringFlag []string

func (values *repeatableStringFlag) String() string {
	return strings.Join(*values, ",")
}

func (values *repeatableStringFlag) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("value must not be empty")
	}
	*values = append(*values, value)
	return nil
}

type repeatableRecipientFlag struct {
	values []string
	set    bool
}

func (values *repeatableRecipientFlag) String() string {
	return strings.Join(values.values, ",")
}

func (values *repeatableRecipientFlag) Set(value string) error {
	values.set = true
	if strings.TrimSpace(value) == "" {
		return nil
	}
	values.values = append(values.values, value)
	return nil
}

type draftInputFlags struct {
	input       trackedStringFlag
	account     trackedStringFlag
	from        trackedStringFlag
	subject     trackedStringFlag
	body        trackedStringFlag
	bodyFile    trackedStringFlag
	bodyFormat  trackedStringFlag
	to          repeatableRecipientFlag
	cc          repeatableRecipientFlag
	bcc         repeatableRecipientFlag
	attachments repeatableStringFlag
}

func registerDraftInputFlags(flags *flag.FlagSet) *draftInputFlags {
	options := &draftInputFlags{}
	flags.Var(&options.input, "input", "JSON input file or - for standard input")
	flags.Var(&options.account, "account", "account ref for the sender identity")
	flags.Var(&options.from, "from", "sender address")
	flags.Var(&options.to, "to", "recipient address; repeat for multiple recipients")
	flags.Var(&options.cc, "cc", "CC recipient address; repeat for multiple recipients")
	flags.Var(&options.bcc, "bcc", "BCC recipient address; repeat for multiple recipients")
	flags.Var(&options.subject, "subject", "message subject")
	flags.Var(&options.body, "body", "message body")
	flags.Var(&options.bodyFile, "body-file", "body file or - for standard input")
	flags.Var(&options.bodyFormat, "format", "body format: plain, markdown, or html")
	flags.Var(&options.attachments, "attach", "absolute attachment path; repeat for multiple files")
	return options
}

type draftCreateJSONInput struct {
	mailmodel.DraftInput
	NoSignature bool `json:"no_signature,omitempty"`
}

type draftForwardJSONInput struct {
	mailmodel.DraftInput
	NoSignature        bool `json:"no_signature,omitempty"`
	IncludeOriginal    bool `json:"include_original,omitempty"`
	IncludeAttachments bool `json:"include_attachments,omitempty"`
	AsAttachment       bool `json:"as_attachment,omitempty"`
}

type forwardInputOptions struct {
	NoSignature           bool
	NoSignatureSet        bool
	IncludeOriginal       bool
	IncludeOriginalSet    bool
	IncludeAttachments    bool
	IncludeAttachmentsSet bool
	AsAttachment          bool
	AsAttachmentSet       bool
}

func (options *draftInputFlags) read(ctx context.Context) (mailmodel.DraftInput, error) {
	return options.readMode(ctx, true)
}

func (options *draftInputFlags) readCreate(ctx context.Context) (mailmodel.DraftInput, bool, error) {
	if err := ctx.Err(); err != nil {
		return mailmodel.DraftInput{}, false, err
	}
	if !options.nativeMode() {
		path := "-"
		if options.input.set {
			path = options.input.value
		}
		return readDraftCreateInput(ctx, path)
	}
	input, err := options.readMode(ctx, true)
	return input, false, err
}

func (options *draftInputFlags) readForwardCreate(ctx context.Context) (mailmodel.DraftInput, forwardInputOptions, error) {
	if err := ctx.Err(); err != nil {
		return mailmodel.DraftInput{}, forwardInputOptions{}, err
	}
	if !options.nativeMode() {
		path := "-"
		if options.input.set {
			path = options.input.value
		}
		return readDraftForwardCreateInput(ctx, path)
	}
	input, err := options.readMode(ctx, true)
	return input, forwardInputOptions{}, err
}

// readUpdate reads partial input for `drafts update`: fields the caller did
// not supply stay unset so the caller can merge them from the stored draft.
func (options *draftInputFlags) readUpdate(ctx context.Context) (mailmodel.DraftInput, error) {
	return options.readMode(ctx, false)
}

func (options *draftInputFlags) readMode(ctx context.Context, requireBody bool) (mailmodel.DraftInput, error) {
	if err := ctx.Err(); err != nil {
		return mailmodel.DraftInput{}, err
	}
	if !options.nativeMode() {
		path := "-"
		if options.input.set {
			path = options.input.value
		}
		return readDraftInputMode(ctx, path, requireBody)
	}
	if options.input.set {
		return mailmodel.DraftInput{}, invalidDraftInput("--input cannot be combined with terminal-native draft flags")
	}
	if options.body.set && options.bodyFile.set {
		return mailmodel.DraftInput{}, invalidDraftInput("terminal-native input requires exactly one of --body or --body-file")
	}
	if requireBody && !options.body.set && !options.bodyFile.set {
		return mailmodel.DraftInput{}, invalidDraftInput("terminal-native input requires exactly one of --body or --body-file")
	}
	body := options.body.value
	if options.bodyFile.set {
		var err error
		body, err = readDraftBody(ctx, options.bodyFile.value)
		if err != nil {
			return mailmodel.DraftInput{}, err
		}
	}
	to, err := parseRecipientFlags(options.to.values)
	if err != nil {
		return mailmodel.DraftInput{}, err
	}
	cc, err := parseRecipientFlags(options.cc.values)
	if err != nil {
		return mailmodel.DraftInput{}, err
	}
	bcc, err := parseRecipientFlags(options.bcc.values)
	if err != nil {
		return mailmodel.DraftInput{}, err
	}
	format := mailmodel.DraftBodyPlain
	if options.bodyFormat.set {
		format = mailmodel.DraftBodyFormat(strings.ToLower(strings.TrimSpace(options.bodyFormat.value)))
	}
	switch format {
	case mailmodel.DraftBodyPlain, mailmodel.DraftBodyMarkdown, mailmodel.DraftBodyHTML:
	default:
		return mailmodel.DraftInput{}, invalidDraftInput(
			fmt.Sprintf("invalid body format %q; use plain, markdown, or html", options.bodyFormat.value))
	}
	return mailmodel.DraftInput{
		AccountRef: options.account.value, From: options.from.value, To: to, CC: cc, BCC: bcc,
		Subject: options.subject.value, Body: body, BodyFormat: format,
		Attachments:    append([]string(nil), options.attachments...),
		AccountRefSet:  options.account.set,
		FromSet:        options.from.set,
		ToSet:          options.to.set,
		CCSet:          options.cc.set,
		BCCSet:         options.bcc.set,
		SubjectSet:     options.subject.set,
		BodySet:        options.body.set || options.bodyFile.set,
		BodyFormatSet:  options.bodyFormat.set,
		AttachmentsSet: len(options.attachments) > 0,
	}, nil
}

// mergeDraftUpdateInput applies patch semantics: fields the caller did not
// supply keep the stored draft's values. A body format change requires a new
// body because the stored source belongs to the old format.
func mergeDraftUpdateInput(current mailmodel.Draft, input mailmodel.DraftInput) (mailmodel.DraftInput, error) {
	if !input.AccountRefSet {
		input.AccountRef = current.AccountRef
	}
	if !input.FromSet {
		input.From = current.From
	}
	if !input.ToSet {
		input.To = current.To
	}
	if !input.CCSet {
		input.CC = current.CC
	}
	if !input.BCCSet {
		input.BCC = current.BCC
	}
	if !input.SubjectSet {
		input.Subject = current.Subject
	}
	if !input.AttachmentsSet {
		input.Attachments = make([]string, 0, len(current.Attachments))
		for _, attachment := range current.Attachments {
			input.Attachments = append(input.Attachments, attachment.Path)
		}
	}
	if !input.BodyFormatSet {
		input.BodyFormat = current.BodyFormat
	}
	if !input.BodySet {
		effectiveFormat := input.BodyFormat
		if effectiveFormat == "" {
			effectiveFormat = mailmodel.DraftBodyPlain
		}
		if effectiveFormat != current.BodyFormat {
			return mailmodel.DraftInput{}, invalidDraftInput(
				"changing body format requires a new body; supply --body/--body-file or a JSON body field")
		}
		input.Body = current.EditableBodySource()
	}
	return input, nil
}

func (options *draftInputFlags) nativeMode() bool {
	return options.account.set || options.from.set || options.subject.set || options.body.set || options.bodyFile.set ||
		options.bodyFormat.set || options.to.set || options.cc.set || options.bcc.set || len(options.attachments) > 0
}

func parseRecipientFlags(values []string) ([]mailmodel.Recipient, error) {
	recipients := make([]mailmodel.Recipient, 0, len(values))
	for _, value := range values {
		parsed, err := stdmail.ParseAddress(value)
		if err != nil {
			return nil, invalidDraftInput("invalid recipient address: " + value)
		}
		recipients = append(recipients, mailmodel.Recipient{Name: parsed.Name, Address: mailmodel.MailboxAddrSpec(parsed.Address)})
	}
	return recipients, nil
}

func readDraftBody(ctx context.Context, path string) (string, error) {
	if path == "" {
		return "", invalidDraftInput("body file path is required")
	}
	payload, err := readInvocationInput(ctx, path, mailmodel.MaximumDraftBodyBytes)
	if err != nil {
		return "", fmt.Errorf("read draft body: %w", err)
	}
	if len(payload) > mailmodel.MaximumDraftBodyBytes {
		return "", invalidDraftInput("draft body exceeds 4 MiB")
	}
	return string(payload), nil
}

func readBoundedDraftBody(reader io.Reader) (string, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, mailmodel.MaximumDraftBodyBytes+1))
	if err != nil {
		return "", fmt.Errorf("read draft body: %w", err)
	}
	if len(payload) > mailmodel.MaximumDraftBodyBytes {
		return "", invalidDraftInput("draft body exceeds 4 MiB")
	}
	return string(payload), nil
}

func readDraftInput(ctx context.Context, path string) (mailmodel.DraftInput, error) {
	return readDraftInputMode(ctx, path, true)
}

func readDraftInputMode(ctx context.Context, path string, requireBody bool) (mailmodel.DraftInput, error) {
	if path == "" {
		return mailmodel.DraftInput{}, &commandError{code: "invalid_argument", message: "input path is required"}
	}
	payload, err := readInvocationInput(ctx, path, maximumDraftInputBytes)
	if err != nil {
		return mailmodel.DraftInput{}, fmt.Errorf("read draft input: %w", err)
	}
	return decodeDraftInputPayload(payload, requireBody)
}

func decodeDraftInput(reader io.Reader) (mailmodel.DraftInput, error) {
	return decodeDraftInputMode(reader, true)
}

func decodeDraftInputMode(reader io.Reader, requireBody bool) (mailmodel.DraftInput, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, maximumDraftInputBytes+1))
	if err != nil {
		return mailmodel.DraftInput{}, fmt.Errorf("read draft input: %w", err)
	}
	return decodeDraftInputPayload(payload, requireBody)
}

func decodeDraftInputPayload(payload []byte, requireBody bool) (mailmodel.DraftInput, error) {
	if len(payload) == 0 {
		return mailmodel.DraftInput{}, invalidDraftInput(
			"no input received on stdin; pipe JSON or use --input <path>")
	}
	if len(payload) > maximumDraftInputBytes {
		return mailmodel.DraftInput{}, invalidDraftInput("draft input exceeds 16 MiB")
	}
	fields, err := validateInputJSON(payload, inputJSONDraft)
	if err != nil {
		return mailmodel.DraftInput{}, err
	}
	if requireBody && !fields["body"] {
		return mailmodel.DraftInput{}, invalidDraftInput("draft input requires an explicit body field")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var input mailmodel.DraftInput
	if err := decoder.Decode(&input); err != nil {
		return mailmodel.DraftInput{}, inputJSONDecodeError(err)
	}
	input.AccountRefSet = fields["account_ref"]
	input.FromSet = fields["from"]
	input.ToSet = fields["to"]
	input.CCSet = fields["cc"]
	input.BCCSet = fields["bcc"]
	input.SubjectSet = fields["subject"]
	input.BodySet = fields["body"]
	input.BodyFormatSet = fields["body_format"]
	input.AttachmentsSet = fields["attachments"]
	return input, nil
}

func readDraftCreateInput(ctx context.Context, path string) (mailmodel.DraftInput, bool, error) {
	if path == "" {
		return mailmodel.DraftInput{}, false, &commandError{code: "invalid_argument", message: "input path is required"}
	}
	payload, err := readInvocationInput(ctx, path, maximumDraftInputBytes)
	if err != nil {
		return mailmodel.DraftInput{}, false, fmt.Errorf("read draft input: %w", err)
	}
	return decodeDraftCreateInputPayload(payload)
}

func decodeDraftCreateInputPayload(payload []byte) (mailmodel.DraftInput, bool, error) {
	if len(payload) == 0 {
		return mailmodel.DraftInput{}, false, invalidDraftInput(
			"no input received on stdin; pipe JSON or use --input <path>")
	}
	if len(payload) > maximumDraftInputBytes {
		return mailmodel.DraftInput{}, false, invalidDraftInput("draft input exceeds 16 MiB")
	}
	fields, err := validateInputJSON(payload, inputJSONDraftCreate)
	if err != nil {
		return mailmodel.DraftInput{}, false, err
	}
	if !fields["body"] {
		return mailmodel.DraftInput{}, false, invalidDraftInput("draft input requires an explicit body field")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var input draftCreateJSONInput
	if err := decoder.Decode(&input); err != nil {
		return mailmodel.DraftInput{}, false, inputJSONDecodeError(err)
	}
	input.AccountRefSet = fields["account_ref"]
	input.FromSet = fields["from"]
	input.ToSet = fields["to"]
	input.CCSet = fields["cc"]
	input.BCCSet = fields["bcc"]
	input.SubjectSet = fields["subject"]
	input.BodySet = fields["body"]
	input.BodyFormatSet = fields["body_format"]
	input.AttachmentsSet = fields["attachments"]
	return input.DraftInput, input.NoSignature, nil
}

func readDraftForwardCreateInput(ctx context.Context, path string) (mailmodel.DraftInput, forwardInputOptions, error) {
	if path == "" {
		return mailmodel.DraftInput{}, forwardInputOptions{}, &commandError{code: "invalid_argument", message: "input path is required"}
	}
	payload, err := readInvocationInput(ctx, path, maximumDraftInputBytes)
	if err != nil {
		return mailmodel.DraftInput{}, forwardInputOptions{}, fmt.Errorf("read draft input: %w", err)
	}
	return decodeDraftForwardCreateInputPayload(payload)
}

func decodeDraftForwardCreateInputPayload(payload []byte) (mailmodel.DraftInput, forwardInputOptions, error) {
	if len(payload) == 0 {
		return mailmodel.DraftInput{}, forwardInputOptions{}, invalidDraftInput(
			"no input received on stdin; pipe JSON or use --input <path>")
	}
	if len(payload) > maximumDraftInputBytes {
		return mailmodel.DraftInput{}, forwardInputOptions{}, invalidDraftInput("draft input exceeds 16 MiB")
	}
	fields, err := validateInputJSON(payload, inputJSONForwardCreate)
	if err != nil {
		return mailmodel.DraftInput{}, forwardInputOptions{}, err
	}
	if !fields["body"] {
		return mailmodel.DraftInput{}, forwardInputOptions{}, invalidDraftInput("draft input requires an explicit body field")
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var input draftForwardJSONInput
	if err := decoder.Decode(&input); err != nil {
		return mailmodel.DraftInput{}, forwardInputOptions{}, inputJSONDecodeError(err)
	}
	input.AccountRefSet = fields["account_ref"]
	input.FromSet = fields["from"]
	input.ToSet = fields["to"]
	input.CCSet = fields["cc"]
	input.BCCSet = fields["bcc"]
	input.SubjectSet = fields["subject"]
	input.BodySet = fields["body"]
	input.BodyFormatSet = fields["body_format"]
	input.AttachmentsSet = fields["attachments"]
	return input.DraftInput, forwardInputOptions{
		NoSignature:           input.NoSignature,
		NoSignatureSet:        fields["no_signature"],
		IncludeOriginal:       input.IncludeOriginal,
		IncludeOriginalSet:    fields["include_original"],
		IncludeAttachments:    input.IncludeAttachments,
		IncludeAttachmentsSet: fields["include_attachments"],
		AsAttachment:          input.AsAttachment,
		AsAttachmentSet:       fields["as_attachment"],
	}, nil
}

func resolveForwardBoolOption(name string, flagValue, flagSet, jsonValue, jsonSet bool) (bool, error) {
	if flagSet && jsonSet && flagValue != jsonValue {
		return false, invalidDraftInput(fmt.Sprintf("conflicting %s values between command flag and JSON input", name))
	}
	if flagSet {
		return flagValue, nil
	}
	return jsonValue, nil
}

func invalidDraftInput(message string) error {
	return &commandError{code: "invalid_input", message: message}
}
