package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message"
	"mailcli/internal/mail"
)

func parseMIMEEntity(
	entity *message.Entity,
	path []int,
	partErr error,
	partial bool,
	hashAttachments bool,
	document *mimeDocument,
) (mimeTextRepresentation, error) {
	if err := document.contextErr(); err != nil {
		return mimeTextRepresentation{}, err
	}
	if budgetErr := document.budget.visit(int64(len(path))); budgetErr != nil {
		markMIMEBudgetExceeded(document, budgetErr)
		return mimeTextRepresentation{}, budgetErr
	}
	if partErr != nil {
		markMissingPart(document, mimePartID(path))
		if budgetErr := document.budget.error(); budgetErr != nil {
			markMIMEBudgetExceeded(document, budgetErr)
			return mimeTextRepresentation{}, budgetErr
		}
	}
	mediaType, parameters, contentTypeErr := entity.Header.ContentType()
	if contentTypeErr != nil {
		mediaType = "application/octet-stream"
		document.Complete = false
		document.bodyIncomplete = true
		document.structureIncomplete = true
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "multipart/") {
		return parseMIMEMultipart(entity, path, mediaType, partial, hashAttachments, document)
	}
	disposition, dispositionParameters, dispositionErr := entity.Header.ContentDisposition()
	if dispositionErr != nil && entity.Header.Get("Content-Disposition") != "" {
		document.Complete = false
		document.structureIncomplete = true
	}
	filename := dispositionParameters["filename"]
	if filename == "" {
		filename = parameters["name"]
	}
	partID := mimePartID(path)
	embedded := isEmbeddedMessageType(mediaType)
	if strings.EqualFold(disposition, "attachment") || filename != "" || embedded {
		if !document.retainMetadata(mimePartMetadataBytes(partID, filename, mediaType, hashAttachments)) {
			return mimeTextRepresentation{}, document.budget.error()
		}
		if document.skipNonTextBodies && !embedded {
			// Search path: skip the decode, not the I/O. The walker still
			// reads and discards raw bytes. Names and counts stay exact.
			if document.Parts == nil {
				document.Parts = make(map[string]mimePart)
			}
			document.Parts[partID] = mimePart{
				ID: partID, Name: filename, MIMEType: mediaType, Size: -1,
				Complete: !partial,
			}
			if partial {
				document.Complete = false
			}
			return mimeTextRepresentation{}, nil
		}
		var size int64
		var digest string
		var err error
		body := io.Reader(entity.Body)
		if document.attachmentStage != nil && document.attachmentStage.partID == partID {
			body = document.attachmentStage.capture(body)
		}
		if embedded {
			size, digest, err = consumeEmbeddedMessage(body, int64(len(path))+1, document, hashAttachments && !document.skipNonTextBodies)
		} else {
			size, digest, err = consumeMIMEAttachmentContext(document.ctx, body, hashAttachments)
		}
		complete := partErr == nil && err == nil && !missingAppleContent(
			entity.Header.Get("X-Apple-Content-Length"), size, true,
		)
		if embedded && partial {
			complete = false
		}
		if !complete {
			digest = ""
		}
		if document.Parts == nil {
			document.Parts = make(map[string]mimePart)
		}
		document.Parts[partID] = mimePart{
			ID: partID, Name: filename, MIMEType: mediaType, Size: size,
			SHA256: digest, Complete: complete,
		}
		if complete {
			if cid := entity.Header.Get("Content-ID"); cid != "" && filename != "" {
				document.recordInlineContentID(cid, filename)
			}
		} else {
			markMissingPart(document, partID)
		}
		if budgetErr := mimeBudgetError(document, err); budgetErr != nil {
			markMIMEBudgetExceeded(document, budgetErr)
			return mimeTextRepresentation{}, budgetErr
		}
		if contextErr := document.contextErr(); contextErr != nil {
			return mimeTextRepresentation{}, contextErr
		}
		return mimeTextRepresentation{}, nil
	}
	if mediaType != "text/plain" && mediaType != "text/html" {
		if document.skipNonTextBodies {
			if partial {
				document.Complete = false
			}
			return mimeTextRepresentation{}, nil
		}
		_, err := io.Copy(io.Discard, mimeContextReader{ctx: document.ctx, reader: entity.Body})
		if err != nil {
			document.Complete = false
			document.structureIncomplete = true
			if budgetErr := mimeBudgetError(document, err); budgetErr != nil {
				markMIMEBudgetExceeded(document, budgetErr)
				return mimeTextRepresentation{}, budgetErr
			}
			if contextErr := document.contextErr(); contextErr != nil {
				return mimeTextRepresentation{}, contextErr
			}
		}
		return mimeTextRepresentation{}, err
	}
	document.hasBodyPart = true
	if partErr != nil {
		document.bodyIncomplete = true
	}
	appleLength, hasAppleLength := parseAppleContentLength(entity.Header.Get("X-Apple-Content-Length"))
	remainingText := document.budget.remainingTextBytes()
	if remainingText <= 0 {
		budgetErr := document.budget.exhaust(mimeBudgetTextBytes, document.budget.textBytes+1, document.budget.limits.textBytes)
		markMIMEBudgetExceeded(document, budgetErr)
		return mimeTextRepresentation{}, budgetErr
	}
	partMaximum := int64(maximumTextPartBytes)
	aggregateLimited := remainingText <= partMaximum
	if remainingText < partMaximum {
		partMaximum = remainingText
	}
	body, truncated, err := readBoundedPartContext(
		document.ctx, entity.Body, partMaximum, appleLength, hasAppleLength, !aggregateLimited,
	)
	if len(body) > 0 && !document.budget.consumeText(int64(len(body))) {
		budgetErr := document.budget.error()
		markMIMEBudgetExceeded(document, budgetErr)
		return mimeTextRepresentation{}, budgetErr
	}
	if err != nil || truncated {
		document.Complete = false
		document.bodyIncomplete = true
	}
	if truncated && aggregateLimited {
		budgetErr := document.budget.exhaust(
			mimeBudgetTextBytes, document.budget.textBytes+1, document.budget.limits.textBytes,
		)
		markMIMEBudgetExceeded(document, budgetErr)
		err = budgetErr
	}
	if hasAppleLength && partial && appleLength > int64(len(body)) {
		document.bodyIncomplete = true
		markMissingPart(document, partID)
		if budgetErr := mimeBudgetError(document, err); budgetErr != nil {
			return mimeTextRepresentation{}, budgetErr
		}
		if contextErr := document.contextErr(); contextErr != nil {
			return mimeTextRepresentation{}, contextErr
		}
		return mimeTextRepresentation{}, nil
	}
	rank := mimeTextPlain
	var text string
	var draftHTML string
	var draftPlain *string
	if !utf8.Valid(body) {
		document.bodyIncomplete = true
		markMissingPart(document, "mime-decoding")
	}
	if mediaType == "text/html" {
		if document.retainDraftHTML && !truncated && err == nil && partErr == nil && utf8.Valid(body) {
			draftHTML = string(body)
		}
		// A cleanly read HTML part is converted only when its text is used:
		// the parent multipart resolves it, and a multipart/alternative skips
		// it when a plain-text alternative is selected.
		if document.retainBodyText && err == nil && mimeBudgetError(document, nil) == nil && document.contextErr() == nil {
			return mimeTextRepresentation{Rank: mimeTextHTML, DraftHTML: draftHTML, deferredHTML: body}, nil
		}
		var conversionErr error
		if text, conversionErr = document.convertHTMLPart(body); conversionErr != nil {
			return mimeTextRepresentation{}, conversionErr
		}
		rank = mimeTextHTML
	} else {
		if strings.EqualFold(parameters["format"], "flowed") {
			text = strings.TrimSpace(decodePlainText(body, parameters))
		} else {
			text = string(bytes.TrimSpace(body))
		}
		if document.retainDraftHTML && !truncated && err == nil && partErr == nil && utf8.Valid(body) {
			plain := text
			if !strings.EqualFold(parameters["format"], "flowed") {
				plain = string(body)
			}
			draftPlain = &plain
		}
	}
	if text == "" && draftHTML == "" && draftPlain == nil {
		return mimeTextRepresentation{}, err
	}
	if budgetErr := mimeBudgetError(document, err); budgetErr != nil {
		markMIMEBudgetExceeded(document, budgetErr)
		if document.retainBodyText {
			return mimeTextRepresentation{Text: text, Rank: rank}, budgetErr
		}
		return mimeTextRepresentation{}, budgetErr
	}
	if contextErr := document.contextErr(); contextErr != nil {
		if document.retainBodyText {
			return mimeTextRepresentation{Text: text, Rank: rank}, contextErr
		}
		return mimeTextRepresentation{}, contextErr
	}
	if !document.retainBodyText {
		return mimeTextRepresentation{}, err
	}
	return mimeTextRepresentation{Text: text, Rank: rank, DraftHTML: draftHTML, DraftPlain: draftPlain}, err
}

func parseMIMEMultipart(
	entity *message.Entity,
	path []int,
	mediaType string,
	partial bool,
	hashAttachments bool,
	document *mimeDocument,
) (result mimeTextRepresentation, resultErr error) {
	reader := entity.MultipartReader()
	if reader == nil {
		return mimeTextRepresentation{}, fmt.Errorf("multipart entity has no reader")
	}
	defer joinCloseError(&resultErr, reader, "MIME multipart reader")
	var children []mimeTextRepresentation
	for index := 0; ; index++ {
		if contextErr := document.contextErr(); contextErr != nil {
			return document.combineChildren(mediaType, children, contextErr)
		}
		if budgetErr := document.budget.error(); budgetErr != nil {
			return document.combineChildren(mediaType, children, budgetErr)
		}
		child, err := reader.NextPart()
		if contextErr := document.contextErr(); contextErr != nil {
			return document.combineChildren(mediaType, children, contextErr)
		}
		if budgetErr := document.budget.error(); budgetErr != nil {
			return document.combineChildren(mediaType, children, budgetErr)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if child == nil {
			return document.combineChildren(mediaType, children, err)
		}
		if err != nil && !mimeDecodingWarning(err) {
			return document.combineChildren(mediaType, children, err)
		}
		childDepth := int64(len(path)) + 1
		if budgetErr := document.budget.checkDepth(childDepth); budgetErr != nil {
			markMIMEBudgetExceeded(document, budgetErr)
			return document.combineChildren(mediaType, children, budgetErr)
		}
		childPath := make([]int, len(path)+1)
		copy(childPath, path)
		childPath[len(path)] = index
		if mediaType == "multipart/digest" && !child.Header.Has("Content-Type") {
			child.Header.Set("Content-Type", "message/rfc822")
		}
		representation, childErr := parseMIMEEntity(
			child, childPath, err, partial, hashAttachments, document,
		)
		// Outside an alternative every text part is used: convert now, in
		// part order, so budget accounting matches an eager conversion.
		if mediaType != "multipart/alternative" && childErr == nil {
			childErr = document.resolveDeferredHTML(&representation)
		}
		children = append(children, representation)
		if childErr != nil {
			return document.combineChildren(mediaType, children, childErr)
		}
	}
	if document.retainDraftHTML && mediaType != "multipart/alternative" {
		bodyParts, htmlParts := 0, 0
		for _, child := range children {
			if child.Text != "" || child.DraftHTML != "" || child.DraftPlain != nil {
				bodyParts++
			}
			if child.DraftHTML != "" {
				htmlParts++
			}
		}
		if bodyParts > 1 && htmlParts > 0 {
			document.bodyIncomplete = true
			markMissingPart(document, "ambiguous-draft-alternatives")
		}
	}
	return document.combineChildren(mediaType, children, nil)
}

func combineMIMEText(mediaType string, children []mimeTextRepresentation) mimeTextRepresentation {
	if mediaType == "multipart/alternative" {
		var selected mimeTextRepresentation
		var draftHTML string
		var draftPlain *string
		for _, child := range children {
			if child.Text != "" && child.Rank >= selected.Rank {
				selected = child
			}
			if child.DraftHTML != "" {
				draftHTML = child.DraftHTML
			}
			if child.DraftPlain != nil {
				draftPlain = child.DraftPlain
			}
		}
		selected.DraftHTML = draftHTML
		selected.DraftPlain = draftPlain
		return selected
	}
	var builder strings.Builder
	var draftHTML string
	var draftPlain *string
	rank := mimeTextNone
	// A single non-empty text part is the result as is; the builder joins
	// only from the second part on.
	var singleText string
	textParts := 0
	for _, child := range children {
		if child.DraftHTML != "" {
			draftHTML = child.DraftHTML
		}
		if child.DraftPlain != nil {
			draftPlain = child.DraftPlain
		}
		if child.Text != "" {
			switch textParts {
			case 0:
				singleText = child.Text
			case 1:
				builder.WriteString(singleText)
				fallthrough
			default:
				builder.WriteString("\n\n")
				builder.WriteString(child.Text)
			}
			textParts++
		}
		if child.Rank > rank {
			rank = child.Rank
		}
	}
	text := singleText
	if textParts > 1 {
		text = builder.String()
	}
	return mimeTextRepresentation{Text: text, Rank: rank, DraftHTML: draftHTML, DraftPlain: draftPlain}
}

// convertHTMLPart renders an HTML part as text. A conversion failure marks the
// body incomplete and keeps the text produced so far; a context or text budget
// error is returned.
func (document *mimeDocument) convertHTMLPart(body []byte) (string, error) {
	document.htmlConversions++
	maximumOutput := int64(len(body)) + document.budget.remainingTextBytes()
	text, conversionErr := mail.HTMLToPlainTextContext(document.ctx, body, int(maximumOutput))
	if conversionErr != nil {
		if contextErr := document.contextErr(); contextErr != nil {
			return "", contextErr
		}
		document.bodyIncomplete = true
		stage := "parse"
		if htmlErr, ok := errors.AsType[*mail.HTMLConversionError](conversionErr); ok {
			stage = htmlErr.Stage
		}
		markMissingPart(document, "mime:html:"+stage)
	}
	if extra := len(text) - len(body); extra > 0 && !document.budget.consumeText(int64(extra)) {
		return "", document.budget.error()
	}
	return text, nil
}

// resolveDeferredHTML converts a deferred HTML part with the same results an
// eager conversion in parseMIMEEntity produces.
func (document *mimeDocument) resolveDeferredHTML(representation *mimeTextRepresentation) error {
	if representation.deferredHTML == nil {
		return nil
	}
	body := representation.deferredHTML
	representation.deferredHTML = nil
	text, err := document.convertHTMLPart(body)
	if err != nil {
		*representation = mimeTextRepresentation{}
		return err
	}
	if text == "" && representation.DraftHTML == "" && representation.DraftPlain == nil {
		*representation = mimeTextRepresentation{}
		return nil
	}
	representation.Text = text
	if budgetErr := mimeBudgetError(document, nil); budgetErr != nil {
		markMIMEBudgetExceeded(document, budgetErr)
		*representation = mimeTextRepresentation{Text: text, Rank: representation.Rank}
		return budgetErr
	}
	if contextErr := document.contextErr(); contextErr != nil {
		*representation = mimeTextRepresentation{Text: text, Rank: representation.Rank}
		return contextErr
	}
	return nil
}

// combineChildren resolves the deferred HTML children a multipart needs and
// combines them. A multipart/alternative with a nonempty plain-text child
// selects that child, so its deferred HTML alternatives are never converted.
func (document *mimeDocument) combineChildren(
	mediaType string, children []mimeTextRepresentation, err error,
) (mimeTextRepresentation, error) {
	if mediaType != "multipart/alternative" || !hasSelectedPlainText(children) {
		for index := range children {
			if resolveErr := document.resolveDeferredHTML(&children[index]); resolveErr != nil && err == nil {
				err = resolveErr
			}
		}
	}
	return combineMIMEText(mediaType, children), err
}

// hasSelectedPlainText reports whether combineMIMEText selects a plain-text
// child: plain text has the highest rank, so any nonempty plain child wins
// over every HTML alternative.
func hasSelectedPlainText(children []mimeTextRepresentation) bool {
	for _, child := range children {
		if child.deferredHTML == nil && child.Text != "" && child.Rank >= mimeTextPlain {
			return true
		}
	}
	return false
}

func consumeMIMEAttachmentContext(ctx context.Context, reader io.Reader, withHash bool) (int64, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	contextReader := mimeContextReader{ctx: ctx, reader: reader}
	if !withHash {
		size, err := io.Copy(io.Discard, contextReader)
		return size, "", err
	}
	hash := sha256.New()
	size, err := io.Copy(hash, contextReader)
	return size, hex.EncodeToString(hash.Sum(nil)), err
}

func readBoundedPartContext(
	ctx context.Context,
	reader io.Reader,
	maximum int64,
	sizeHint int64,
	hasSizeHint bool,
	drain bool,
) ([]byte, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maximum < 0 {
		return nil, false, fmt.Errorf("MIME part limit must not be negative")
	}
	limit := maximum
	if limit < maximumInt64 {
		limit++
	}
	limited := io.LimitReader(mimeContextReader{ctx: ctx, reader: reader}, limit)
	// Pre-size from the decoded-length hint instead of pre-allocating
	// maximum+1 bytes (which can be 16 MiB per text part), but only once the
	// part yields bytes: a partial source announces the full size for an
	// empty placeholder. MinRead spare room lets the final EOF read finish
	// without doubling the buffer.
	var buf bytes.Buffer
	complete := false
	if hasSizeHint && sizeHint > 0 && maximum > 0 {
		// One first read: an error ends the part unread, an EOF completes a
		// short part without the hint-sized buffer, and only a part that
		// continues gets it.
		var first [bytes.MinRead]byte
		n, err := limited.Read(first[:])
		switch {
		case err != nil && !errors.Is(err, io.EOF):
			buf.Write(first[:n])
			return buf.Bytes(), false, err
		case err != nil:
			buf.Write(first[:n])
			complete = true
		case n > 0:
			buf.Grow(int(min(sizeHint, maximum)) + bytes.MinRead)
			buf.Write(first[:n])
		}
	}
	body := buf.Bytes()
	switch {
	case complete:
	case buf.Cap() > 0:
		if _, err := io.Copy(&buf, limited); err != nil {
			return buf.Bytes(), false, err
		}
		body = buf.Bytes()
	default:
		var err error
		if body, err = readChunked(limited); err != nil {
			return body, false, err
		}
	}
	truncated := int64(len(body)) > maximum
	if truncated {
		body = body[:maximum]
	}
	if !drain {
		return body, truncated, nil
	}
	_, drainErr := io.Copy(io.Discard, mimeContextReader{ctx: ctx, reader: reader})
	if drainErr != nil {
		return body, truncated, drainErr
	}
	return body, truncated, nil
}

const (
	mimeTextFirstChunkBytes   = 2 * 1024
	mimeTextMaximumChunkBytes = 1 << 20
)

// readChunked reads a part of unknown size into doubling chunks and joins them
// once. A growing buffer copies its content on every growth step; this costs
// about twice the part size in total. On a read error it returns the bytes
// read so far with the error.
func readChunked(reader io.Reader) ([]byte, error) {
	var chunks [][]byte
	total, size := 0, mimeTextFirstChunkBytes
	for {
		chunk := make([]byte, size)
		filled := 0
		var err error
		for filled < len(chunk) && err == nil {
			var read int
			read, err = reader.Read(chunk[filled:])
			filled += read
		}
		if filled > 0 {
			chunks = append(chunks, chunk[:filled])
			total += filled
		}
		if err != nil {
			joined := joinChunks(chunks, total)
			if errors.Is(err, io.EOF) {
				return joined, nil
			}
			return joined, err
		}
		size = min(size*2, mimeTextMaximumChunkBytes)
	}
}

func joinChunks(chunks [][]byte, total int) []byte {
	if len(chunks) == 1 {
		return chunks[0]
	}
	joined := make([]byte, 0, total)
	for _, chunk := range chunks {
		joined = append(joined, chunk...)
	}
	return joined
}

func mimePartMetadataBytes(partID, name, mediaType string, withHash bool) int64 {
	amount := mimePartMetadataOverhead
	for _, value := range []string{partID, name, mediaType} {
		length := int64(len(value))
		if length > maximumInt64-amount {
			return maximumInt64
		}
		amount += length
	}
	if withHash {
		if 64 > maximumInt64-amount {
			return maximumInt64
		}
		amount += 64
	}
	return amount
}
