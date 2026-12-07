package mailstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"mailcli/internal/mail"

	"github.com/emersion/go-message"
	messageMail "github.com/emersion/go-message/mail"
)

type mimePart struct {
	ID       string
	Name     string
	MIMEType string
	Size     int64
	SHA256   string
	Complete bool
}

type mimeDocument struct {
	MessageID        string
	ReplyTo          string
	To               []mail.Recipient
	CC               []mail.Recipient
	BCC              []mail.Recipient
	Content          string
	DraftHTML        string
	DraftPlain       *string
	InlineContentIDs map[string]string
	Complete         bool
	MissingParts     []string
	Parts            map[string]mimePart
	// skipNonTextBodies avoids decoding non-text part bodies (no base64/QP
	// decode, no drain through the decoded stream). The walker still reads
	// and discards the raw bytes, so I/O is unchanged. Search-only: names
	// and counts stay exact, sizes stay unknown.
	skipNonTextBodies   bool
	retainBodyText      bool
	retainDraftHTML     bool
	bodyIncomplete      bool
	hasBodyPart         bool
	structureIncomplete bool
	// htmlConversions counts HTML parts rendered to text in this parse.
	htmlConversions int
	ctx             context.Context
	budget          *mimeParseBudget
	// attachmentStage, when set, receives the decoded body of its attachment
	// part during this parse (attachments save in one MIME pass).
	attachmentStage *attachmentStage
}

type mimeTextRepresentation struct {
	Text       string
	Rank       int
	DraftHTML  string
	DraftPlain *string
	// deferredHTML holds a cleanly read HTML part whose conversion to Text
	// waits until the text is needed; see resolveDeferredHTML.
	deferredHTML []byte
}

const (
	mimeTextNone = iota
	mimeTextHTML
	mimeTextPlain
)

func parseMIMEDocumentWithContext(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	hashAttachments bool,
	skipNonTextBodies bool,
) (mimeDocument, error) {
	return parseMIMEDocumentWithContextAndRetention(
		ctx, reader, partial, hashAttachments, skipNonTextBodies, true,
	)
}

func parseMIMEDocumentWithContextAndRetention(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	hashAttachments bool,
	skipNonTextBodies bool,
	retainBodyText bool,
) (mimeDocument, error) {
	return parseMIMEDocumentWithLimitsAndRetention(
		ctx, reader, partial, hashAttachments, skipNonTextBodies,
		defaultMIMEParseBudgetLimits(), retainBodyText, false,
	)
}

func parseMIMEDocumentWithLimitsAndRetention(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	hashAttachments bool,
	skipNonTextBodies bool,
	limits mimeParseBudgetLimits,
	retainBodyText bool,
	retainDraftHTML bool,
) (mimeDocument, error) {
	return parseMIMEDocumentWithStage(
		ctx, reader, partial, hashAttachments, skipNonTextBodies, limits, retainBodyText, retainDraftHTML, nil,
	)
}

// parseMIMEDocumentWithStage parses like parseMIMEDocumentWithLimitsAndRetention
// and, with a stage, tees the decoded body of the stage's attachment part into it.
func parseMIMEDocumentWithStage(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	hashAttachments bool,
	skipNonTextBodies bool,
	limits mimeParseBudgetLimits,
	retainBodyText bool,
	retainDraftHTML bool,
	stage *attachmentStage,
) (mimeDocument, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	budget := newMIMEParseBudget(limits)
	document := mimeDocument{
		Complete:          false,
		skipNonTextBodies: skipNonTextBodies,
		retainBodyText:    retainBodyText,
		retainDraftHTML:   retainDraftHTML,
		ctx:               ctx,
		budget:            budget,
		attachmentStage:   stage,
	}
	if err := ctx.Err(); err != nil {
		markMIMECanceled(&document)
		return document, err
	}
	trackedReader := &mimeBudgetReader{ctx: ctx, reader: reader, budget: budget}
	stopCloseWatcher := closeMIMEReaderOnCancel(ctx, reader)
	defer stopCloseWatcher()
	entity, readErr := message.Read(trackedReader)
	if entity == nil {
		if err := ctx.Err(); err != nil {
			markMIMECanceled(&document)
			return document, err
		}
		if budgetErr := budget.error(); budgetErr != nil {
			markMIMEBudgetExceeded(&document, budgetErr)
			return document, nil
		}
	}
	if entity == nil || (readErr != nil && !mimeDecodingWarning(readErr)) {
		return mimeDocument{}, operationError("invalid_message_source", fmt.Sprintf("parse RFC message: %v", readErr))
	}
	document.Complete = readErr == nil && !partial
	if readErr != nil {
		document.bodyIncomplete = true
		document.structureIncomplete = true
		markMissingPart(&document, "mime-decoding")
	}
	header := messageMail.Header{Header: entity.Header}
	if messageID, err := header.MessageID(); err == nil {
		if document.retainMetadata(int64(len(messageID))) {
			document.MessageID = messageID
		}
	}
	var replyToComplete bool
	document.ReplyTo, replyToComplete = firstDisplayAddress(&header, "Reply-To")
	if document.ReplyTo != "" && !document.retainMetadata(int64(len(document.ReplyTo))) {
		document.ReplyTo = ""
	}
	if !replyToComplete {
		markMissingPart(&document, "header:reply-to")
	}
	document.To = documentRecipients(&document, &header, "To")
	document.CC = documentRecipients(&document, &header, "Cc")
	document.BCC = documentRecipients(&document, &header, "Bcc")
	if budgetErr := budget.error(); budgetErr != nil {
		markMIMEBudgetExceeded(&document, budgetErr)
		return document, nil
	}
	representation, walkErr := parseMIMEEntity(
		entity, nil, readErr, partial, hashAttachments, &document,
	)
	if walkErr == nil {
		walkErr = document.resolveDeferredHTML(&representation)
	}
	document.Content = representation.Text
	document.DraftHTML = representation.DraftHTML
	document.DraftPlain = representation.DraftPlain
	if walkErr != nil {
		if err := ctx.Err(); err != nil {
			markMIMECanceled(&document)
			return document, err
		}
		if budgetErr := mimeBudgetError(&document, walkErr); budgetErr != nil {
			markMIMEBudgetExceeded(&document, budgetErr)
			return document, nil
		}
		document.bodyIncomplete = true
		document.structureIncomplete = true
		markMissingPart(&document, "mime-structure")
	}
	if err := ctx.Err(); err != nil {
		markMIMECanceled(&document)
		return document, err
	}
	return document, nil
}

func mimeDecodingWarning(err error) bool {
	return message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)
}

func (document *mimeDocument) contextErr() error {
	if document.ctx == nil {
		return nil
	}
	return document.ctx.Err()
}

func (document *mimeDocument) retainMetadata(amount int64) bool {
	if document.budget == nil || document.budget.reserveMetadata(amount) {
		return true
	}
	markMIMEBudgetExceeded(document, document.budget.error())
	return false
}

func mimeBudgetError(document *mimeDocument, err error) *mimeResourceLimitError {
	if document != nil && document.budget != nil {
		if budgetErr := document.budget.error(); budgetErr != nil {
			return budgetErr
		}
	}
	if budgetErr, ok := errors.AsType[*mimeResourceLimitError](err); ok {
		return budgetErr
	}
	return nil
}

func appendMissingPart(document *mimeDocument, identifier string) {
	if slices.Contains(document.MissingParts, identifier) {
		return
	}
	document.MissingParts = append(document.MissingParts, identifier)
}

func markMIMEBudgetExceeded(document *mimeDocument, budgetErr *mimeResourceLimitError) {
	if budgetErr == nil {
		return
	}
	document.Complete = false
	document.bodyIncomplete = true
	document.structureIncomplete = true
	appendMissingPart(document, mimeBudgetDiagnosticID+string(budgetErr.resource))
}

func markMIMECanceled(document *mimeDocument) {
	document.Complete = false
	document.bodyIncomplete = true
	document.structureIncomplete = true
	appendMissingPart(document, mimeCanceledDiagnosticID)
}

func (document *mimeDocument) recordInlineContentID(rawHeader string, filename string) {
	if filename == "" {
		return
	}
	cid := strings.TrimSpace(rawHeader)
	cid = strings.TrimPrefix(cid, "<")
	cid = strings.TrimSuffix(cid, ">")
	cid = strings.TrimSpace(cid)
	if cid == "" {
		return
	}
	if !document.retainMetadata(int64(len(cid) + len(filename))) {
		return
	}
	if document.InlineContentIDs == nil {
		document.InlineContentIDs = make(map[string]string)
	}
	if _, exists := document.InlineContentIDs[cid]; !exists {
		document.InlineContentIDs[cid] = filename
	}
}

func (document mimeDocument) bodyComplete(partial bool) bool {
	if document.bodyIncomplete || document.structureIncomplete {
		return false
	}
	if partial && !document.hasBodyPart {
		return false
	}
	return true
}

func (document mimeDocument) structureComplete() bool {
	return !document.structureIncomplete
}

func cloneStringMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(source))
	maps.Copy(cloned, source)
	return cloned
}
