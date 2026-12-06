package mailstore

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

func (s *Store) GetMessage(ctx context.Context, ref string) (result mail.Message, resultErr error) {
	resolved, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		return mail.Message{}, err
	}
	defer joinCloseError(&resultErr, source, "message source")
	// Read the header block once and hand it with the buffered rest of the
	// source to the MIME parse, instead of reading the block a second time.
	limited := &io.LimitedReader{R: s.measuredSourceReader(source), N: int64(maximumHeaderBytes) + 1}
	buffered := bufio.NewReaderSize(limited, mimeHeaderReaderBuffer)
	headers, err := readRawHeaderBlock(buffered)
	if err != nil {
		return mail.Message{}, err
	}
	limited.N = maximumInt64
	document, err := parseMIMEDocumentWithContext(
		ctx, io.MultiReader(strings.NewReader(headers), buffered), source.partial, false, false,
	)
	if err != nil {
		return mail.Message{}, err
	}
	attachments, err := s.messageAttachments(ctx, resolved, source, document.Parts)
	if err != nil {
		return mail.Message{}, err
	}
	mailboxRef, err := mailref.EncodeMailbox(
		resolved.Reference.AccountID, resolved.Reference.MailboxPath,
	)
	if err != nil {
		return mail.Message{}, err
	}
	summary, err := mapMessageSummary(
		resolved.Record, mailboxRef, resolved.Reference.AccountID, resolved.Reference.MailboxPath,
		s.storeUUID,
	)
	if err != nil {
		return mail.Message{}, err
	}
	summary.MessageID = document.MessageID
	summary.AttachmentCount = len(attachments)
	return mail.Message{
		Summary: summary, ReplyTo: document.ReplyTo,
		To: document.To, CC: document.CC, BCC: document.BCC,
		Headers: headers, Content: document.Content,
		ContentSource: sourceKind(source.partial), ContentComplete: document.Complete,
		MissingParts: document.MissingParts, Attachments: attachments,
	}, nil
}

func (s *Store) GetRawSource(ctx context.Context, ref string) (result string, resultErr error) {
	source, err := s.openRawSource(ctx, ref)
	if err != nil {
		return "", err
	}
	var output strings.Builder
	output.Grow(int(source.length))
	if err := writeRawMessageSource(ctx, &output, source); err != nil {
		return "", err
	}
	return output.String(), nil
}

func (s *Store) openRawSource(ctx context.Context, ref string) (*emlxSource, error) {
	_, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		return nil, err
	}
	if source.partial {
		err = operationError(
			"raw_source_partial",
			"the local EMLX source is partial; exact raw source requires a complete message source",
		)
	} else if source.length < 0 || source.length > mail.MaximumRawSourceBytes {
		err = operationError("raw_source_too_large", "raw RFC message source exceeds 64 MiB")
	}
	if err != nil {
		joinCloseError(&err, source, "raw message source")
		return nil, err
	}
	return source, nil
}

func (s *Store) WriteRawSource(ctx context.Context, ref string, writer io.Writer) error {
	source, err := s.openRawSource(ctx, ref)
	if err != nil {
		return err
	}
	return writeRawMessageSource(ctx, writer, source)
}

func writeRawMessageSource(ctx context.Context, writer io.Writer, source *emlxSource) (resultErr error) {
	defer joinCloseError(&resultErr, source, "raw message source")
	if _, err := io.CopyN(writer, mimeContextReader{ctx: ctx, reader: source.Reader()}, source.length); err != nil {
		return fmt.Errorf("stream RFC message source: %w", err)
	}
	return ctx.Err()
}

func sourceKind(partial bool) string {
	if partial {
		return "emlx_partial"
	}
	return "emlx_full"
}

type localForwardMessage struct {
	resolved            resolvedMessage
	thread              mail.ThreadSource
	message             mail.Message
	bodyComplete        bool
	attachmentsComplete bool
}

func (s *Store) readLocalForwardMessage(
	ctx context.Context,
	ref string,
	includeOriginal bool,
	includeAttachments bool,
) (result localForwardMessage, resultErr error) {
	resolved, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		return localForwardMessage{}, err
	}
	defer joinCloseError(&resultErr, source, "message source")

	headers, err := sourceHeadersFromReader(mimeContextReader{ctx: ctx, reader: source.Reader()})
	if err != nil {
		return localForwardMessage{}, err
	}
	thread, err := threadSourceFromHeaders(headers)
	if err != nil {
		return localForwardMessage{}, err
	}
	document, err := parseMIMEDocumentWithLimitsAndRetention(
		ctx, mimeContextReader{ctx: ctx, reader: source.Reader()}, source.partial, false, false,
		defaultMIMEParseBudgetLimits(), includeOriginal, includeOriginal,
	)
	if err != nil {
		return localForwardMessage{}, err
	}
	var attachments []mail.Attachment
	if includeAttachments {
		attachments, err = s.messageAttachments(ctx, resolved, source, document.Parts)
		if err != nil {
			return localForwardMessage{}, err
		}
	}
	summary, err := s.messageSummary(resolved)
	if err != nil {
		return localForwardMessage{}, err
	}
	summary.MessageID = document.MessageID
	if summary.MessageID == "" {
		summary.MessageID = headers.MessageID
	}
	summary.AttachmentCount = len(attachments)

	bodyComplete := !includeOriginal || document.bodyComplete(source.partial)
	attachmentsComplete := true
	if includeAttachments {
		if !document.structureComplete() {
			attachmentsComplete = false
		} else if len(attachments) == 0 {
			attachmentsComplete = !source.partial
		} else {
			for _, attachment := range attachments {
				if !attachment.Downloaded {
					attachmentsComplete = false
					break
				}
			}
		}
	}

	return localForwardMessage{
		resolved: resolved,
		thread:   thread,
		message: mail.Message{
			Summary:          summary,
			ReplyTo:          document.ReplyTo,
			To:               document.To,
			CC:               document.CC,
			BCC:              document.BCC,
			Headers:          headers.Raw,
			Content:          document.Content,
			DraftHTML:        document.DraftHTML,
			DraftPlain:       document.DraftPlain,
			InlineContentIDs: cloneStringMap(document.InlineContentIDs),
			ContentSource:    sourceKind(source.partial),
			ContentComplete:  document.Complete,
			MissingParts:     append([]string(nil), document.MissingParts...),
			Attachments:      attachments,
		},
		bodyComplete:        bodyComplete,
		attachmentsComplete: attachmentsComplete,
	}, nil
}
