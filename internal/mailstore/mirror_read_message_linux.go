//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/transport"
)

const mirrorLocalContent = "linux_raw"

func (gateway *LinuxReadGateway) GetMessage(ctx context.Context, ref string) (mail.Message, error) {
	return gateway.GetMessageWithIntent(ctx, ref, mail.MessageReadIntentFull)
}

func (gateway *LinuxReadGateway) GetMessageWithIntent(ctx context.Context, ref string, intent mail.MessageReadIntent) (mail.Message, error) {
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return mail.Message{}, err
	}
	return gateway.readMessage(ctx, target, intent)
}

func (gateway *LinuxReadGateway) OpenDraft(ctx context.Context, ref string) (mail.Message, error) {
	return gateway.OpenDraftWithIntent(ctx, ref, mail.MessageReadIntentFull)
}

func (gateway *LinuxReadGateway) OpenDraftWithIntent(ctx context.Context, ref string, intent mail.MessageReadIntent) (mail.Message, error) {
	if mailref.IsServerRef(ref) {
		return mail.Message{}, mirrorInvalidReference("opening a stored draft requires a local Linux message reference")
	}
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return mail.Message{}, err
	}
	catalog, err := gateway.store.cachedMirrorCatalog(ctx, target.profile.ID)
	if err != nil {
		return mail.Message{}, err
	}
	role, override := mirrorRecentRole(target.profile.MailboxPolicy.Roles, "drafts")
	var selected string
	for _, entry := range catalog {
		if !entry.Selectable || !entry.Selected {
			continue
		}
		matches := hasServerFlag(entry.Roles, role)
		if override != "" {
			matches = matchesMirrorMailbox(entry, override)
		}
		if !matches {
			continue
		}
		if selected != "" {
			return mail.Message{}, mirrorInvalidReference("the Linux Drafts role matches multiple mailboxes; configure one exact path")
		}
		selected = entry.ServerName
	}
	if selected == "" || selected != target.wire {
		return mail.Message{}, mirrorInvalidReference("the local message does not belong to the account's Drafts mailbox")
	}
	if err := verifyMirrorProfile(ctx, gateway.paths, &gateway.catalog, target.profile); err != nil {
		return mail.Message{}, mirrorProfileError(err)
	}
	return gateway.readMessage(ctx, target, intent)
}

func (gateway *LinuxReadGateway) readMessage(ctx context.Context, target mirrorReadTarget, intent mail.MessageReadIntent) (mail.Message, error) {
	summary, err := gateway.targetSummary(target)
	if err != nil {
		return mail.Message{}, err
	}
	if intent == mail.MessageReadIntentIndex {
		if target.memberKnown {
			return mail.Message{Summary: summary, Attachments: []mail.Attachment{}}, nil
		}
		headers, _, err := gateway.readTargetHeaders(ctx, target)
		if err != nil {
			return mail.Message{}, err
		}
		summary.MessageID = headers.MessageID
		completeMirrorServerSummary(&summary, headers.Raw)
		return mail.Message{Summary: summary, Attachments: []mail.Attachment{}}, nil
	}
	if intent == mail.MessageReadIntentHeaders {
		headers, remote, err := gateway.readTargetHeaders(ctx, target)
		if err != nil {
			return mirrorPartialMessage(summary, target, "headers"), err
		}
		message := messageFromHeaders(mail.Message{}, summary, headers)
		if remote {
			completeMirrorServerSummary(&message.Summary, message.Headers)
		} else {
			message.ContentSource = "linux_headers"
		}
		return message, nil
	}
	if intent != mail.MessageReadIntentFull && intent != mail.MessageReadIntentAttachments && intent != mail.MessageReadIntentAdoption {
		return mail.Message{}, &mail.ValidationError{Message: "invalid message read intent"}
	}
	return gateway.readMIME(ctx, target, summary, intent)
}

func (gateway *LinuxReadGateway) readMIME(ctx context.Context, target mirrorReadTarget,
	summary mail.MessageSummary, intent mail.MessageReadIntent) (message mail.Message, resultErr error) {
	source, size, remote, err := gateway.openReadSource(ctx, target)
	if err != nil {
		if !target.memberKnown || isMirrorStaleRead(err) {
			return mail.Message{}, err
		}
		return mirrorPartialMessage(summary, target, "source"), err
	}
	defer joinCloseError(&resultErr, source, "Linux RFC source")
	message, err = messageFromRawReaderWithIntent(ctx, mail.Message{}, summary, source, intent)
	if err != nil {
		if target.memberKnown {
			return mirrorPartialMessage(summary, target, "mime-structure"), err
		}
		return mail.Message{}, err
	}
	message.Summary.Size = size
	if message.ContentComplete {
		message.Summary.AttachmentCountState = mail.AttachmentCountVerified
	} else {
		message.Summary.AttachmentCountState = mail.AttachmentCountUnknown
	}
	if !remote {
		message.ContentSource = mirrorLocalContent
	} else if target.server && !target.memberKnown {
		if intent == mail.MessageReadIntentAttachments {
			if _, err := source.Seek(0, io.SeekStart); err != nil {
				return mail.Message{}, err
			}
			headers, err := readRawHeaders(mimeContextReader{ctx: ctx, reader: source})
			if err != nil {
				return mail.Message{}, err
			}
			completeMirrorServerSummary(&message.Summary, headers)
		} else {
			completeMirrorServerSummary(&message.Summary, message.Headers)
		}
	}
	if err := gateway.confirmReadTarget(ctx, target, remote); err != nil {
		return mail.Message{}, err
	}
	return message, nil
}

func mirrorPartialMessage(summary mail.MessageSummary, target mirrorReadTarget, part string) mail.Message {
	summary.AttachmentCountState = mail.AttachmentCountUnknown
	message := mail.Message{Summary: summary, MissingParts: []string{part}, Attachments: []mail.Attachment{}}
	if target.memberKnown && len(target.member.Header.Headers) != 0 {
		message.Headers = string(target.member.Header.Headers)
		message.ContentSource = "linux_headers"
	}
	return message
}

func (gateway *LinuxReadGateway) targetSummary(target mirrorReadTarget) (mail.MessageSummary, error) {
	summary := mirrorMessageSummary(target.ref, target.member.Header)
	summary.Account = target.profile.DisplayName
	summary.AttachmentCountState = mail.AttachmentCountUnknown
	if count := target.member.AttachmentCount; count != nil {
		summary.AttachmentCount = *count
		summary.AttachmentCountState = mail.AttachmentCountVerified
	}
	var err error
	summary.MailboxRef, err = mailref.EncodeMailbox(target.profile.ID, target.path)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	if target.server {
		summary.FlagsState, summary.StalenessNote = mail.MessageServerStateUnverified, "live server flags are unverified; use messages state"
		if target.memberKnown {
			summary.LocalRef, err = gateway.localRef(target.mailbox, target.member)
		}
	}
	return summary, err
}

func completeMirrorServerSummary(summary *mail.MessageSummary, headers string) {
	metadata := mail.NewMessageFromHeader(summary.Ref, []byte(headers), summary.Read)
	summary.Subject, summary.Sender, summary.DateSent = metadata.Subject, metadata.Sender, metadata.DateSent
}

func (gateway *LinuxReadGateway) readTargetHeaders(ctx context.Context, target mirrorReadTarget) (sourceHeaders, bool, error) {
	if target.memberKnown && !target.member.Header.HeaderPartial && len(target.member.Header.Headers) != 0 {
		headers, err := sourceHeadersFromReader(bytes.NewReader(target.member.Header.Headers))
		return headers, false, err
	}
	if target.memberKnown && target.member.RawState == LinuxMirrorRawComplete {
		raw, err := gateway.readLocalPrefix(ctx, target.member, maximumHeaderBytes)
		if err == nil {
			headers, err := sourceHeadersFromReader(bytes.NewReader(raw))
			return headers, false, err
		}
		if !errors.Is(err, os.ErrNotExist) {
			return sourceHeaders{}, false, mirrorReadSourceError(err)
		}
	}
	config, err := gateway.remoteReadConfig(ctx, target)
	if err != nil {
		return sourceHeaders{}, false, err
	}
	data, err := gateway.client.FetchMessageHeaders(ctx, config, target.wire, target.uid, target.validity, LinuxMirrorMaximumHeaders)
	if err != nil {
		return sourceHeaders{}, true, err
	}
	if err := gateway.confirmReadTarget(ctx, target, true); err != nil {
		return sourceHeaders{}, true, err
	}
	headers, err := sourceHeadersFromReader(bytes.NewReader(data))
	return headers, true, err
}

func (gateway *LinuxReadGateway) readLocalPrefix(ctx context.Context, member LinuxMirrorMembership, limit int64) ([]byte, error) {
	if err := gateway.store.verifyFiles(ctx); err != nil {
		return nil, err
	}
	// A whole original is verified by its hash, so only a partial read can
	// use the recorded file stamp.
	var stamp string
	if member.SourceLength > limit {
		err := gateway.store.database.QueryRowContext(ctx, `SELECT file_stamp FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
			member.Key.AccountID, member.SourceHash).Scan(&stamp)
		if err != nil {
			return nil, classifyMirrorError(err)
		}
	}
	raw, _, err := privatefile.ReadVerifiedBlobPrefix(ctx, gateway.store.root, member.Key.AccountID, member.SourceHash, member.SourceLength, limit, stamp)
	if err != nil && ctx.Err() == nil {
		return nil, errors.Join(ErrLinuxMirrorSourceCorrupt, err)
	}
	return raw, err
}

func (gateway *LinuxReadGateway) MessageThreadSource(ctx context.Context, ref string) (mail.ThreadSource, error) {
	if mailref.IsServerRef(ref) {
		return mail.ThreadSource{}, mirrorInvalidReference("reply and forward derivation requires a local Linux reference")
	}
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return mail.ThreadSource{}, err
	}
	headers, remote, err := gateway.readTargetHeaders(ctx, target)
	if err != nil {
		return mail.ThreadSource{}, err
	}
	if err := gateway.confirmReadTarget(ctx, target, remote); err != nil {
		return mail.ThreadSource{}, err
	}
	return threadSourceFromHeaders(headers)
}

// OpenForwardSource opens one source-bound Linux forwarding session reusing a
// single verified local or online RFC source for headers, quote body, and all
// attachment extractions. Offline reads never dial or touch credentials.
func (gateway *LinuxReadGateway) OpenForwardSource(
	ctx context.Context,
	ref string,
	includeOriginal bool,
	includeAttachments bool,
) (mail.ForwardSource, error) {
	if mailref.IsServerRef(ref) {
		return nil, mirrorInvalidReference("reply and forward derivation requires a local Linux reference")
	}
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return nil, err
	}
	summary, err := gateway.targetSummary(target)
	if err != nil {
		return nil, err
	}
	source, size, remote, err := gateway.openReadSource(ctx, target)
	if err != nil {
		return nil, err
	}
	closeOnErr := func(cause error) (mail.ForwardSource, error) {
		return nil, errors.Join(cause, source.Close())
	}

	headers, err := sourceHeadersFromReader(mimeContextReader{ctx: ctx, reader: source})
	if err != nil {
		return closeOnErr(err)
	}
	thread, err := threadSourceFromHeaders(headers)
	if err != nil {
		return closeOnErr(err)
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return closeOnErr(err)
	}
	document, err := parseMIMEDocumentWithLimitsAndRetention(
		ctx, mimeContextReader{ctx: ctx, reader: source}, false, false, false,
		defaultMIMEParseBudgetLimits(), includeOriginal, includeOriginal,
	)
	if err != nil {
		return closeOnErr(err)
	}
	if err := gateway.confirmReadTarget(ctx, target, remote); err != nil {
		return closeOnErr(err)
	}

	attachments := attachmentsFromMIMEParts(document.Parts)
	summary.Size = size
	summary.MessageID = document.MessageID
	if summary.MessageID == "" {
		summary.MessageID = headers.MessageID
	}
	summary.AttachmentCount = len(attachments)
	summary.AttachmentCountState = mail.AttachmentCountUnknown
	if document.structureComplete() {
		summary.AttachmentCountState = mail.AttachmentCountVerified
	}
	contentSource := "imap_raw"
	if !remote {
		contentSource = mirrorLocalContent
	}
	message := mail.Message{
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
		ContentSource:    contentSource,
		ContentComplete:  document.Complete,
		MissingParts:     append([]string(nil), document.MissingParts...),
		Attachments:      attachments,
	}
	bodyComplete := !includeOriginal || document.bodyComplete(false)
	attachmentsComplete := !includeAttachments || (document.structureComplete() && allAttachmentsDownloaded(attachments))
	return &linuxForwardSource{
		gateway:             gateway,
		target:              target,
		remote:              remote,
		source:              source,
		parts:               document.Parts,
		thread:              thread,
		message:             message,
		bodyComplete:        bodyComplete,
		attachmentsComplete: attachmentsComplete,
	}, nil
}

type linuxForwardSource struct {
	gateway             *LinuxReadGateway
	target              mirrorReadTarget
	remote              bool
	source              io.ReadSeekCloser
	parts               map[string]mimePart
	thread              mail.ThreadSource
	message             mail.Message
	bodyComplete        bool
	attachmentsComplete bool
}

func (s *linuxForwardSource) ThreadSource() mail.ThreadSource { return s.thread }
func (s *linuxForwardSource) Message() mail.Message           { return s.message }
func (s *linuxForwardSource) BodyComplete() bool              { return s.bodyComplete }
func (s *linuxForwardSource) AttachmentsComplete() bool       { return s.attachmentsComplete }

func (s *linuxForwardSource) StageMIMEAttachments(ctx context.Context, stage mail.ForwardAttachmentStage) (bool, error) {
	for _, attachment := range s.message.Attachments {
		part, ok := s.parts[attachment.ID]
		if !ok || !part.Complete {
			return true, operationError("attachment_not_downloaded", "the selected MIME attachment is incomplete")
		}
	}
	if err := s.gateway.confirmReadTarget(ctx, s.target, s.remote); err != nil {
		return true, err
	}
	return true, mirrorReadSourceError(stageForwardMIMEParts(ctx, s.source, s.message.Attachments, stage))
}

func (s *linuxForwardSource) SaveAttachmentTo(ctx context.Context, attachmentID string, outputPath string) error {
	part, found := s.parts[attachmentID]
	if !found {
		return operationError("not_found", "the requested MIME attachment was not identified")
	}
	if !part.Complete {
		return operationError("attachment_not_downloaded", "the requested MIME attachment is incomplete")
	}
	if _, err := s.source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := s.gateway.confirmReadTarget(ctx, s.target, s.remote); err != nil {
		return err
	}
	_, err := extractMIMEAttachmentWithEvidence(ctx, s.source, attachmentID, outputPath)
	return mirrorReadSourceError(err)
}

func (s *linuxForwardSource) VerifyIdentity(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.gateway.confirmReadTarget(ctx, s.target, s.remote)
}

func (s *linuxForwardSource) Close() error {
	if s.source == nil {
		return nil
	}
	err := s.source.Close()
	s.source = nil
	return err
}

func (gateway *LinuxReadGateway) EnrichMessages(ctx context.Context, refs []string, request mail.MessageEnrichmentRequest) ([]mail.MessageSummary, error) {
	rows := make([]mail.MessageSummary, len(refs))
	remaining := request.ExcerptSourceBudget
	var pending []mirrorExcerptRead
	var bound int64
	flush := func() {
		if len(pending) == 0 {
			return
		}
		remaining -= gateway.fetchMirrorExcerpts(ctx, pending, bound, rows, request.ExcerptLength)
		pending = pending[:0]
	}
	for index, ref := range refs {
		rows[index].Ref = ref
	}
	for index, ref := range refs {
		if err := ctx.Err(); err != nil {
			return rows, err
		}
		target, err := gateway.readTarget(ctx, ref)
		if err != nil {
			noteEnrichmentFailure(&rows[index], err)
			continue
		}
		if request.Threading {
			headers, _, err := gateway.readTargetHeaders(ctx, target)
			if err != nil {
				noteEnrichmentFailure(&rows[index], err)
			} else {
				rows[index].MessageID = headers.MessageID
				mail.ApplyThreadingHeaders(&rows[index], headers.Raw)
			}
		}
		if !request.Excerpt {
			continue
		}
		local := target.memberKnown && target.member.RawState == LinuxMirrorRawComplete
		if len(pending) != 0 && (local || len(pending) == 16 ||
			!compatibleMirrorExcerpts(pending[0].target, target) ||
			request.ExcerptSourceBudget > 0 && int64(len(pending)+1)*bound*2 > remaining) {
			flush()
		}
		limit := mail.MaximumExcerptSourceBytes
		if request.ExcerptSourceBudget > 0 {
			limit = min(limit, remaining)
		}
		if limit <= 0 {
			rows[index].ExcerptSource = mail.ExcerptSourceUnavailable
			if rows[index].EnrichmentError == "" {
				rows[index].EnrichmentError = mail.EnrichmentBudgetExhausted
			}
			continue
		}
		if local {
			data, err := gateway.readLocalPrefix(ctx, target.member, limit)
			input := excerptInput{data: data, complete: int64(len(data)) == target.member.SourceLength, source: mail.ExcerptSourceLocal}
			remaining -= int64(len(data))
			if err != nil {
				input = excerptInput{source: mail.ExcerptSourceUnavailable, err: mirrorReadSourceError(err)}
				remaining -= min(limit, target.member.SourceLength)
			}
			applyMirrorExcerpt(ctx, &rows[index], input, request.ExcerptLength)
			continue
		}
		if len(pending) == 0 {
			bound = min(mail.IMAPExcerptTextBytes, limit/2)
		}
		if bound < 1 {
			applyMirrorExcerpt(ctx, &rows[index], excerptInput{source: mail.ExcerptSourceUnavailable,
				err: operationError(mail.EnrichmentBudgetExhausted, "the excerpt source budget is exhausted")}, request.ExcerptLength)
			continue
		}
		pending = append(pending, mirrorExcerptRead{index: index, target: target})
	}
	flush()
	return rows, ctx.Err()
}

type mirrorExcerptRead struct {
	index  int
	target mirrorReadTarget
}

func compatibleMirrorExcerpts(a, b mirrorReadTarget) bool {
	return a.profile.ID == b.profile.ID && a.profile.Revision == b.profile.Revision &&
		a.wire == b.wire && a.validity == b.validity && a.server == b.server
}

func (gateway *LinuxReadGateway) fetchMirrorExcerpts(ctx context.Context, pending []mirrorExcerptRead, bound int64,
	rows []mail.MessageSummary, length int) int64 {
	first := pending[0].target
	config, configErr := gateway.remoteReadConfig(ctx, first)
	var fetched map[uint32]transport.MessageExcerptSource
	var err error
	if configErr == nil {
		uids := make([]uint32, len(pending))
		for index, read := range pending {
			uids[index] = read.target.uid
		}
		fetched, err = gateway.client.FetchMessageExcerpts(ctx, config, first.wire, first.validity, uids, bound)
	}
	var charged int64
	for _, read := range pending {
		input := excerptInput{source: mail.ExcerptSourceUnavailable, err: configErr}
		if configErr == nil {
			charged += bound * 2
			input.err = err
			if input.err == nil {
				input.err = gateway.confirmReadTarget(ctx, read.target, true)
			}
			if input.err == nil {
				if row, ok := fetched[read.target.uid]; ok {
					input = excerptInput{data: row.Source, complete: row.Complete, source: mail.ExcerptSourceIMAPPartial}
					charged += int64(len(row.Source)) - bound*2
				} else {
					input.err = operationError("not_found", "no IMAP excerpt was returned for this UID")
				}
			}
		}
		applyMirrorExcerpt(ctx, &rows[read.index], input, length)
	}
	return charged
}

func applyMirrorExcerpt(ctx context.Context, row *mail.MessageSummary, input excerptInput, length int) {
	row.ExcerptSource = input.source
	noteEnrichmentFailure(row, input.err)
	if input.err == nil {
		text, complete, parseErr := excerptText(ctx, input.data)
		row.Excerpt = mail.BuildExcerpt(text, length)
		row.ExcerptComplete = complete && input.complete
		noteEnrichmentFailure(row, parseErr)
	}
}

func (gateway *LinuxReadGateway) openReadSource(ctx context.Context, target mirrorReadTarget) (io.ReadSeekCloser, int64, bool, error) {
	if target.memberKnown && target.member.RawState == LinuxMirrorRawComplete {
		source, size, err := gateway.store.openRawSource(ctx, target.member.Key)
		if err == nil {
			return source, size, false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, 0, false, mirrorReadSourceError(err)
		}
	}
	config, err := gateway.remoteReadConfig(ctx, target)
	if err != nil {
		return nil, 0, false, err
	}
	ctx, cancel := hydrationFetchContext(ctx, mail.MaximumRawSourceBytes)
	defer cancel()
	source, size, err := gateway.client.FetchMessageReader(ctx, config, target.wire, target.uid, target.validity, mail.MaximumRawSourceBytes)
	if err != nil {
		return nil, 0, true, err
	}
	if target.member.SourceHash != "" {
		digest := sha256.New()
		if err := copyHydratedSource(ctx, digest, source, size); err != nil {
			return nil, 0, true, errors.Join(err, source.Close())
		}
		if size != target.member.SourceLength || hex.EncodeToString(digest.Sum(nil)) != target.member.SourceHash {
			return nil, 0, true, errors.Join(mirrorStaleReference(), source.Close())
		}
		if _, err := source.Seek(0, io.SeekStart); err != nil {
			return nil, 0, true, errors.Join(err, source.Close())
		}
	}
	if err := gateway.confirmReadTarget(ctx, target, true); err != nil {
		return nil, 0, true, errors.Join(err, source.Close())
	}
	return source, size, true, nil
}

func (gateway *LinuxReadGateway) confirmReadTarget(ctx context.Context, target mirrorReadTarget, remote bool) error {
	if remote {
		if err := verifyMirrorProfile(ctx, gateway.paths, &gateway.catalog, target.profile); err != nil {
			return mirrorProfileError(err)
		}
	}
	if gateway.store != nil {
		identity, err := gateway.store.Identity(ctx)
		if err != nil {
			return err
		}
		if identity.ReferenceEpoch != gateway.identity.ReferenceEpoch {
			return mirrorStaleReference()
		}
	}
	_, err := gateway.readTarget(ctx, target.ref)
	return err
}

func mirrorReadSourceError(err error) error {
	switch {
	case errors.Is(err, ErrLinuxMirrorNotFound):
		return mirrorStaleReference()
	case errors.Is(err, os.ErrNotExist), errors.Is(err, ErrLinuxMirrorSourceMissing):
		return errOfflineSource
	case errors.Is(err, ErrLinuxMirrorSourceCorrupt), errors.Is(err, privatefile.ErrChanged):
		return operationErrorWithCause("invalid_message_source", "the Linux message source failed integrity verification", err)
	case errors.Is(err, ErrLinuxMirrorSourceLimit):
		return operationErrorWithCause(transport.CodeIMAPRawSourceTooLarge, "the original exceeds the interactive raw-source limit", err)
	}
	return err
}

func isMirrorStaleRead(err error) bool {
	var coded interface{ ErrorCode() string }
	return errors.As(err, &coded) && (coded.ErrorCode() == "stale_reference" || coded.ErrorCode() == transport.CodeMailboxUIDValidityChanged)
}

func (gateway *LinuxReadGateway) GetRawSource(ctx context.Context, ref string) (string, error) {
	var output strings.Builder
	// Both sources are capped at mail.MaximumRawSourceBytes before this runs.
	err := gateway.copyRawSource(ctx, ref, func(size int64) io.Writer {
		output.Grow(int(size))
		return &output
	})
	if err != nil {
		return "", err
	}
	return output.String(), nil
}

func (gateway *LinuxReadGateway) WriteRawSource(ctx context.Context, ref string, writer io.Writer) error {
	return gateway.copyRawSource(ctx, ref, func(int64) io.Writer { return writer })
}

// copyRawSource copies the verified original into the writer that destination
// returns for its known size.
func (gateway *LinuxReadGateway) copyRawSource(ctx context.Context, ref string, destination func(size int64) io.Writer) (resultErr error) {
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return err
	}
	source, size, remote, err := gateway.openReadSource(ctx, target)
	if err != nil {
		return err
	}
	defer joinCloseError(&resultErr, source, "Linux RFC source")
	if err := gateway.confirmReadTarget(ctx, target, remote); err != nil {
		return err
	}
	return mirrorReadSourceError(copyHydratedSource(ctx, destination(size), source, size))
}

func (gateway *LinuxReadGateway) SaveAttachmentTo(ctx context.Context, ref, attachmentID, outputPath string) error {
	_, err := gateway.SaveAttachmentToWithEvidence(ctx, ref, attachmentID, outputPath)
	return err
}

func (gateway *LinuxReadGateway) SaveAttachmentToWithEvidence(ctx context.Context, ref, attachmentID, outputPath string) (_ mail.AttachmentEvidence, resultErr error) {
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	source, _, remote, err := gateway.openReadSource(ctx, target)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	defer joinCloseError(&resultErr, source, "Linux attachment source")
	// Complete the bounded part proof before creating the destination. The
	// second pass streams only the selected part from the same pinned source.
	document, err := parseMIMEDocumentWithContextAndRetention(ctx, mimeContextReader{ctx: ctx, reader: source},
		false, false, false, false)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	part, found := document.Parts[attachmentID]
	if !found {
		return mail.AttachmentEvidence{}, operationError("not_found", "the requested MIME attachment was not identified")
	}
	if !part.Complete {
		return mail.AttachmentEvidence{}, operationError("attachment_not_downloaded", "the requested MIME attachment is incomplete")
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return mail.AttachmentEvidence{}, err
	}
	if err := gateway.confirmReadTarget(ctx, target, remote); err != nil {
		return mail.AttachmentEvidence{}, err
	}
	evidence, err := extractMIMEAttachmentWithEvidence(ctx, source, attachmentID, outputPath)
	return evidence, mirrorReadSourceError(err)
}

func (gateway *LinuxReadGateway) MessageState(ctx context.Context, ref string) (mail.MessageState, error) {
	target, err := gateway.readTarget(ctx, ref)
	if err != nil {
		return mail.MessageState{}, err
	}
	summary := mirrorMessageSummary(ref, target.member.Header)
	state := mail.MessageState{Ref: ref, ServerState: mail.MessageServerStateUnverified,
		LocalIndexFlags: mail.LocalIndexFlags{Read: summary.Read, Flagged: summary.Flagged, Junk: summary.Junk, Deleted: summary.Deleted},
		StalenessNote:   "local flags reflect the most recent Linux mirror observation"}
	if mail.OfflineRead(ctx) {
		if !target.memberKnown {
			return mail.MessageState{}, errOfflineSource
		}
		return state, nil
	}
	config, err := gateway.remoteReadConfig(ctx, target)
	if err != nil {
		return mail.MessageState{}, err
	}
	snapshot, err := gateway.client.FetchFlags(ctx, config, target.wire, target.uid, target.validity)
	if err != nil {
		return mail.MessageState{}, err
	}
	if err := gateway.confirmReadTarget(ctx, target, true); err != nil {
		return mail.MessageState{}, err
	}
	state.ServerUID, state.ServerUIDValidity = target.uid, snapshot.UIDValidity
	if snapshot.Missing {
		state.ServerState = mail.MessageServerStateMissing
		return state, nil
	}
	state.ServerState, state.ServerFlags = mail.MessageServerStateObserved, append([]string{}, snapshot.Flags...)
	state.FlagsAgree = target.memberKnown && flagsAgreeWithLocal(state.ServerFlags, state.LocalIndexFlags)
	if !target.memberKnown {
		state.StalenessNote = "the Linux mirror has not observed this message"
	}
	return state, nil
}
