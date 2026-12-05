package mail

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	stdmail "net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
	"mailcli/internal/mailref"
)

// CreateForwardDraft builds a reviewed local forward draft from a store-bound
// source message. When neither IncludeOriginal nor IncludeAttachments is set,
// legacy forward behavior is preserved unchanged.
func (s *Service) CreateForwardDraft(ctx context.Context, request CreateForwardDraftRequest) (result Draft, resultErr error) {
	if err := draftContextError(ctx, "forward"); err != nil {
		return Draft{}, err
	}
	if strings.TrimSpace(request.SourceRef) == "" {
		return Draft{}, validationError("reply and forward drafts require a source message ref")
	}
	decodedRef, err := mailref.DecodeMessage(request.SourceRef)
	if err != nil || !decodedRef.IsStoreBound() {
		return Draft{}, validationError("reply and forward drafts require a store-bound source message ref")
	}
	if len(request.Input.To)+len(request.Input.CC)+len(request.Input.BCC) == 0 {
		return Draft{}, validationError("forward drafts require at least one explicit recipient")
	}
	if strings.ContainsAny(request.Input.AccountRef, "\r\n\x00") {
		return Draft{}, validationError("account ref contains control characters")
	}
	if err := validateDraftLimits(request.Input); err != nil {
		return Draft{}, err
	}
	if err := validateDraftAddresses(request.Input); err != nil {
		return Draft{}, err
	}
	if request.AsAttachment && (request.IncludeOriginal || request.IncludeAttachments) {
		return Draft{}, validationError("as_attachment cannot be combined with include_original or include_attachments")
	}
	if request.AsAttachment {
		return s.createForwardAsAttachmentDraft(ctx, request)
	}

	if !request.IncludeOriginal && !request.IncludeAttachments {
		source, err := s.ThreadSource(ctx, request.SourceRef)
		if err != nil {
			return Draft{}, err
		}
		var from, account string
		var ownIdentities []string
		if request.Input.From == "" && request.Input.AccountRef == "" {
			from, account, ownIdentities = s.InferDerivedSender(ctx, request.SourceRef, source)
		}
		derived, sourceMessageID, references, err := DeriveReplyInput(source, DraftKindForward, false, request.Input, ownIdentities)
		if err != nil {
			return Draft{}, err
		}
		applyForwardInference(&derived, from, account)
		return s.CreateDraftContext(ctx, CreateDraftRequest{
			Kind:             DraftKindForward,
			SourceRef:        request.SourceRef,
			Input:            derived,
			NoSignature:      request.NoSignature,
			SourceMessageID:  sourceMessageID,
			SourceReferences: references,
		})
	}

	forwardSource, err := s.openForwardSource(ctx, request.SourceRef, request.IncludeOriginal, request.IncludeAttachments)
	if err != nil {
		return Draft{}, classifyDraftContextError(ctx, err, "forward")
	}
	defer func() {
		resultErr = errors.Join(resultErr, forwardSource.Close())
	}()

	message := forwardSource.Message()
	if request.IncludeOriginal && !forwardSource.BodyComplete() {
		return Draft{}, forwardSourceIncompleteError(message, true, false)
	}
	if request.IncludeAttachments && !forwardSource.AttachmentsComplete() {
		return Draft{}, forwardSourceIncompleteError(message, false, true)
	}

	source := forwardSource.ThreadSource()
	var from, account string
	var ownIdentities []string
	if request.Input.From == "" && request.Input.AccountRef == "" {
		from, account, ownIdentities = s.InferDerivedSender(ctx, request.SourceRef, source)
	}
	derived, sourceMessageID, references, err := DeriveReplyInput(source, DraftKindForward, false, request.Input, ownIdentities)
	if err != nil {
		return Draft{}, err
	}
	applyForwardInference(&derived, from, account)

	var quote *DraftQuoteSnapshot
	if request.IncludeOriginal {
		quote, err = buildForwardQuoteSnapshot(ctx, source, message)
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "forward")
		}
	}

	var signature *DraftSignatureSnapshot
	if !request.NoSignature {
		signature, err = s.resolveSignatureForDraft(ctx, derived.AccountRef, derived.From, false)
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "forward")
		}
	}

	if !request.IncludeAttachments || len(message.Attachments) == 0 {
		if err := forwardSource.VerifyIdentity(ctx); err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "forward")
		}
		return s.CreateDraftContext(ctx, CreateDraftRequest{
			Kind:             DraftKindForward,
			SourceRef:        request.SourceRef,
			Input:            derived,
			NoSignature:      signature == nil,
			Quote:            quote,
			signature:        signature,
			SourceMessageID:  sourceMessageID,
			SourceReferences: references,
		})
	}

	explicitCount := len(derived.Attachments)
	if explicitCount+len(message.Attachments) > MaximumDraftAttachments {
		return Draft{}, validationError("draft exceeds 100 attachments")
	}
	knownBytes := draftAttachmentPathBytes(derived.Attachments)
	for _, attachment := range message.Attachments {
		if attachment.SizeKnown && attachment.Size > 0 {
			if attachment.Size > MaximumDraftAttachmentBytes-knownBytes {
				return Draft{}, validationError("draft attachments exceed 512 MiB total")
			}
			knownBytes += attachment.Size
		}
	}
	if knownBytes > MaximumDraftAttachmentBytes {
		return Draft{}, validationError("draft attachments exceed 512 MiB total")
	}

	root, err := s.resolveDraftRoot()
	if err != nil {
		return Draft{}, err
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return Draft{}, err
	}
	draftRef, err := newDraftReference()
	if err != nil {
		return Draft{}, err
	}
	rootIdentity, err := os.Lstat(root)
	if err != nil || !rootIdentity.IsDir() {
		return Draft{}, errors.Join(errors.New("inspect forward draft directory"), err)
	}

	var stage *adoptionStaging
	publicationStarted := false
	defer func() {
		resultErr = finishDraftForward(stage, draftRef, publicationStarted, resultErr)
	}()

	stage, err = newAdoptionStaging(root, draftRef, rootIdentity)
	if err != nil {
		return Draft{}, err
	}

	allPaths := make([]string, explicitCount+len(message.Attachments))
	copy(allPaths, derived.Attachments)
	runningBytes := draftAttachmentPathBytes(derived.Attachments)
	var stageErr error
	attempts := 0
	stagePart := func(index int, save func(string, int64) error) (err error) {
		if stageErr != nil {
			return stageErr
		}
		attempts++
		defer func() { stageErr = err }()
		if index < 0 || index >= len(message.Attachments) || save == nil {
			return errors.New("invalid forwarded attachment callback")
		}
		if allPaths[explicitCount+index] != "" {
			return errors.New("duplicate forwarded attachment callback")
		}
		attachment := message.Attachments[index]
		if err := draftContextError(ctx, "forward"); err != nil {
			return err
		}
		if err := stage.verify(); err != nil {
			return err
		}
		visibleName := normalizeDraftAttachmentVisibleName(attachment.Name, index)
		diskName := safeManagedAttachmentDiskName(index, visibleName)
		destination := filepath.Join(stage.path, diskName)
		if err := save(destination, MaximumDraftAttachmentBytes-runningBytes); err != nil {
			if errors.Is(err, ErrAttachmentWriteLimit) {
				return validationError("draft attachments exceed 512 MiB total")
			}
			return classifyDraftContextError(ctx, err, "forward")
		}
		if err := stage.verify(); err != nil {
			return err
		}
		identity, err := stage.root.Lstat(diskName)
		if err != nil || !adoptionPrivateFile(identity) {
			return errors.Join(errors.New("staged forward attachment is not a private regular file"), err)
		}
		stage.files = append(stage.files, adoptionStagedFile{
			name:        diskName,
			identity:    identity,
			draftIndex:  explicitCount + index,
			visibleName: visibleName,
		})
		if identity.Size() < 0 || identity.Size() > MaximumDraftAttachmentBytes-runningBytes {
			return validationError("draft attachments exceed 512 MiB total")
		}
		runningBytes += identity.Size()
		allPaths[explicitCount+index] = destination
		return nil
	}

	var streamed bool
	if source, ok := forwardSource.(ForwardMIMEAttachmentSource); ok && len(message.Attachments) > 1 {
		streamed, err = source.StageMIMEAttachments(ctx, stagePart)
		if stageErr != nil && !errors.Is(err, stageErr) {
			err = errors.Join(stageErr, err)
		}
		if err == nil && ((streamed && attempts != len(message.Attachments)) || (!streamed && attempts != 0)) {
			return Draft{}, errors.New("incomplete forwarded attachment stream")
		}
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "forward")
		}
	}
	if !streamed {
		for index, attachment := range message.Attachments {
			if err := stagePart(index, func(path string, remaining int64) error {
				return forwardSource.SaveAttachmentTo(WithAttachmentWriteLimit(ctx, remaining), attachment.ID, path)
			}); err != nil {
				return Draft{}, err
			}
		}
	}

	derived.Attachments = allPaths
	opCtx, cancel := context.WithTimeout(ctx, draftOperationBudget(draftAttachmentPathBytes(allPaths)))
	defer cancel()

	draft, err := prepareDraftWithAttachmentsObserverContext(opCtx, CreateDraftRequest{
		Kind:             DraftKindForward,
		SourceRef:        request.SourceRef,
		SourceMessageID:  sourceMessageID,
		SourceReferences: references,
		Input:            derived,
		Quote:            quote,
		signature:        signature,
		preassignedRef:   draftRef,
	}, nil, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(opCtx, err, "forward")
	}
	if err := draftContextError(opCtx, "forward"); err != nil {
		return Draft{}, err
	}
	if err := forwardSource.VerifyIdentity(opCtx); err != nil {
		return Draft{}, classifyDraftContextError(opCtx, err, "forward")
	}

	lockContext, lockCancel := draftLockContext(opCtx)
	defer lockCancel()
	lease, err := acquireDraftLease(lockContext, root, draftRef)
	if err != nil {
		return Draft{}, classifyDraftContextError(opCtx, err, "forward")
	}
	defer func() {
		resultErr = errors.Join(resultErr, lease.release())
	}()
	if err := verifyAdoptionDirectory(lease.storage.root, ".", root, rootIdentity); err != nil {
		return Draft{}, err
	}
	if _, err := lease.storage.lstat(draftRef + ".json"); !os.IsNotExist(err) {
		return Draft{}, errors.Join(errors.New("forwarded draft destination already exists"), err)
	}
	if err := stage.verify(); err != nil {
		return Draft{}, err
	}
	if err := lease.storage.root.Mkdir(adoptedAttachmentDirName(draftRef), 0o700); err != nil {
		return Draft{}, err
	}
	publicationStarted = true
	if err := publishAdoptionAttachments(opCtx, stage, lease.storage, &draft); err != nil {
		return Draft{}, err
	}
	if err := verifyAdoptionDirectory(lease.storage.root, ".", root, rootIdentity); err != nil {
		return Draft{}, err
	}
	draft.restoreEpoch = epoch
	if err := refreshDraftRevision(&draft); err != nil {
		return Draft{}, err
	}
	if err := writeDraftFileContext(opCtx, root, draft, lease.storage); err != nil {
		return Draft{}, err
	}
	return draft, nil
}

const (
	defaultForwardEMLFilename   = "forwarded-message.eml"
	maximumForwardEMLStemBytes  = 120
	maximumForwardRawHeaderRead = 256 * 1024
)

// applyForwardInference binds the inferred sender and the verified source
// account on a forward draft. An explicitly supplied sender, even an empty
// one, is preserved exactly; only an absent sender is derived. The account
// binding is independent of the sender choice, so an ambiguous or
// intentionally empty sender still binds the uniquely verified account.
func applyForwardInference(derived *DraftInput, from, account string) {
	if derived.From != "" || derived.AccountRef != "" {
		return
	}
	if !derived.FromSet {
		derived.From = from
	}
	derived.AccountRef = account
}

// forwardEMLFilename derives a safe visible .eml filename from a decoded source
// subject using NFC normalization, hyphen replacement for path separators and
// filesystem-reserved characters, control-character cleanup, whitespace
// collapse, and UTF-8 boundary truncation. Falls back to forwarded-message.eml
// when no usable basename remains.
func forwardEMLFilename(subject string) string {
	normalized := norm.NFC.String(subject)
	var builder strings.Builder
	builder.Grow(len(normalized))
	for _, r := range normalized {
		if r == utf8.RuneError && !utf8.ValidString(normalized) {
			continue
		}
		if unicode.IsControl(r) {
			builder.WriteByte(' ')
			continue
		}
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			builder.WriteByte('-')
		default:
			builder.WriteRune(r)
		}
	}
	collapsed := strings.Join(strings.Fields(builder.String()), " ")
	collapsed = strings.Trim(collapsed, ". ")
	if collapsed == "" || !containsUsableFilenameRune(collapsed) {
		return defaultForwardEMLFilename
	}
	stem := truncateUTF8Bytes(collapsed, maximumForwardEMLStemBytes)
	stem = strings.TrimRight(stem, ". ")
	if stem == "" || !containsUsableFilenameRune(stem) {
		return defaultForwardEMLFilename
	}
	candidate := stem + ".eml"
	if !validDraftAttachmentFilename(candidate) {
		return defaultForwardEMLFilename
	}
	return candidate
}

func containsUsableFilenameRune(value string) bool {
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

type boundedRawSourceWriter struct {
	ctx           context.Context
	target        io.Writer
	rawLimit      int64
	combinedLimit int64
	written       int64
}

func (w *boundedRawSourceWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n := int64(len(p))
	if n > w.rawLimit-w.written {
		return 0, &OperationError{
			Code:    "raw_source_too_large",
			Message: "raw RFC message source exceeds 64 MiB",
		}
	}
	if n > w.combinedLimit-w.written {
		return 0, validationError("draft attachments exceed 512 MiB total")
	}
	written, err := w.target.Write(p)
	w.written += int64(written)
	return written, err
}

func (s *Service) createForwardAsAttachmentDraft(ctx context.Context, request CreateForwardDraftRequest) (result Draft, resultErr error) {
	explicitCount := len(request.Input.Attachments)
	if explicitCount+1 > MaximumDraftAttachments {
		return Draft{}, validationError("draft exceeds 100 attachments")
	}
	explicitBytes := draftAttachmentPathBytes(request.Input.Attachments)
	if explicitBytes > MaximumDraftAttachmentBytes {
		return Draft{}, validationError("draft attachments exceed 512 MiB total")
	}

	root, err := s.resolveDraftRoot()
	if err != nil {
		return Draft{}, err
	}
	epoch, err := s.draftRestoreEpoch(ctx, root)
	if err != nil {
		return Draft{}, err
	}
	draftRef, err := newDraftReference()
	if err != nil {
		return Draft{}, err
	}
	rootIdentity, err := os.Lstat(root)
	if err != nil || !rootIdentity.IsDir() {
		return Draft{}, errors.Join(errors.New("inspect forward draft directory"), err)
	}

	var stage *adoptionStaging
	publicationStarted := false
	defer func() {
		resultErr = finishDraftForward(stage, draftRef, publicationStarted, resultErr)
	}()

	stage, err = newAdoptionStaging(root, draftRef, rootIdentity)
	if err != nil {
		return Draft{}, err
	}

	diskName := fmt.Sprintf("%d-%s", explicitCount, defaultForwardEMLFilename)
	stagedPath := filepath.Join(stage.path, diskName)

	file, err := stage.root.OpenFile(diskName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return Draft{}, err
	}
	initialIdentity, err := stage.root.Lstat(diskName)
	if err != nil || !adoptionPrivateFile(initialIdentity) {
		return Draft{}, errors.Join(errors.New("staged forward EML is not a private regular file"), err, file.Close())
	}
	// Register the file immediately so cleanup removes it cleanly on any
	// mid-stream error, cancellation, or size bound violation.
	stage.files = append(stage.files, adoptionStagedFile{
		name:       diskName,
		identity:   initialIdentity,
		draftIndex: explicitCount,
	})

	hash := sha256.New()
	writer := &boundedRawSourceWriter{
		ctx:           ctx,
		target:        io.MultiWriter(file, hash),
		rawLimit:      MaximumRawSourceBytes,
		combinedLimit: MaximumDraftAttachmentBytes - explicitBytes,
	}
	streamErr := s.WriteRawSource(ctx, request.SourceRef, writer)
	if streamErr != nil {
		_ = file.Close()
		return Draft{}, classifyDraftContextError(ctx, streamErr, "forward")
	}
	if writer.written <= 0 {
		_ = file.Close()
		return Draft{}, &OperationError{
			Code:    "forward_source_incomplete",
			Message: "raw RFC message source is empty; cannot attach exact original",
		}
	}
	source, err := threadSourceFromStagedRawFile(file)
	if err != nil {
		_ = file.Close()
		return Draft{}, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return Draft{}, err
	}
	if err := file.Close(); err != nil {
		return Draft{}, err
	}
	if err := stage.verify(); err != nil {
		return Draft{}, err
	}
	finalIdentity, err := stage.root.Lstat(diskName)
	if err != nil || !adoptionPrivateFile(finalIdentity) || !os.SameFile(initialIdentity, finalIdentity) || finalIdentity.Size() != writer.written {
		return Draft{}, errors.Join(errors.New("staged forward EML identity changed before publication"), err)
	}
	visibleName := forwardEMLFilename(source.Subject)
	stage.files[0].identity = finalIdentity
	stage.files[0].visibleName = visibleName
	streamedSHA256 := hex.EncodeToString(hash.Sum(nil))

	var from, account string
	var ownIdentities []string
	if request.Input.From == "" && request.Input.AccountRef == "" {
		from, account, ownIdentities = s.InferDerivedSender(ctx, request.SourceRef, source)
	}
	derived, sourceMessageID, references, err := DeriveReplyInput(source, DraftKindForward, false, request.Input, ownIdentities)
	if err != nil {
		return Draft{}, err
	}
	applyForwardInference(&derived, from, account)

	var signature *DraftSignatureSnapshot
	if !request.NoSignature {
		signature, err = s.resolveSignatureForDraft(ctx, derived.AccountRef, derived.From, false)
		if err != nil {
			return Draft{}, classifyDraftContextError(ctx, err, "forward")
		}
	}

	allPaths := make([]string, 0, explicitCount+1)
	allPaths = append(allPaths, derived.Attachments...)
	allPaths = append(allPaths, stagedPath)
	derived.Attachments = allPaths

	opCtx, cancel := context.WithTimeout(ctx, draftOperationBudget(draftAttachmentPathBytes(allPaths)))
	defer cancel()

	draft, err := prepareDraftWithAttachmentsObserverContext(opCtx, CreateDraftRequest{
		Kind:             DraftKindForward,
		SourceRef:        request.SourceRef,
		SourceMessageID:  sourceMessageID,
		SourceReferences: references,
		Input:            derived,
		signature:        signature,
		preassignedRef:   draftRef,
	}, nil, s.contentObserver)
	if err != nil {
		return Draft{}, classifyDraftContextError(opCtx, err, "forward")
	}
	if draft.Attachments[explicitCount].Size != writer.written ||
		!strings.EqualFold(draft.Attachments[explicitCount].SHA256, streamedSHA256) {
		return Draft{}, validationError("staged forward EML changed while it was fingerprinted")
	}
	if err := draftContextError(opCtx, "forward"); err != nil {
		return Draft{}, err
	}

	lockContext, lockCancel := draftLockContext(opCtx)
	defer lockCancel()
	lease, err := acquireDraftLease(lockContext, root, draftRef)
	if err != nil {
		return Draft{}, classifyDraftContextError(opCtx, err, "forward")
	}
	defer func() {
		resultErr = errors.Join(resultErr, lease.release())
	}()
	if err := verifyAdoptionDirectory(lease.storage.root, ".", root, rootIdentity); err != nil {
		return Draft{}, err
	}
	if _, err := lease.storage.lstat(draftRef + ".json"); !os.IsNotExist(err) {
		return Draft{}, errors.Join(errors.New("forwarded draft destination already exists"), err)
	}
	if err := stage.verify(); err != nil {
		return Draft{}, err
	}
	if err := lease.storage.root.Mkdir(adoptedAttachmentDirName(draftRef), 0o700); err != nil {
		return Draft{}, err
	}
	publicationStarted = true
	if err := publishAdoptionAttachments(opCtx, stage, lease.storage, &draft); err != nil {
		return Draft{}, err
	}
	if err := verifyAdoptionDirectory(lease.storage.root, ".", root, rootIdentity); err != nil {
		return Draft{}, err
	}
	draft.restoreEpoch = epoch
	if err := refreshDraftRevision(&draft); err != nil {
		return Draft{}, err
	}
	if err := writeDraftFileContext(opCtx, root, draft, lease.storage); err != nil {
		return Draft{}, err
	}
	return draft, nil
}

func threadSourceFromStagedRawFile(file *os.File) (ThreadSource, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return ThreadSource{}, err
	}
	parsed, err := stdmail.ReadMessage(io.LimitReader(file, maximumForwardRawHeaderRead))
	if err != nil {
		return ThreadSource{}, &OperationError{
			Code:    "invalid_message_source",
			Message: "raw RFC message source has unreadable headers: " + err.Error(),
			Err:     err,
		}
	}
	rawMessageID := strings.TrimSpace(parsed.Header.Get("Message-ID"))
	if rawMessageID == "" {
		return ThreadSource{}, &OperationError{
			Code:    "invalid_message_source",
			Message: "source message has no Message-ID header",
		}
	}
	ids, complete := scanMessageIDs(rawMessageID)
	if !complete || len(ids) != 1 {
		return ThreadSource{}, invalidThreadMessageID("source message ID must be one standalone angle-bracket Message-ID")
	}
	wordDecoder := &mime.WordDecoder{
		CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
			switch strings.ToLower(strings.TrimSpace(charset)) {
			case "iso-8859-1", "iso8859-1", "latin1", "latin-1":
				return charmap.ISO8859_1.NewDecoder().Reader(input), nil
			case "windows-1252", "cp1252":
				return charmap.Windows1252.NewDecoder().Reader(input), nil
			default:
				return nil, fmt.Errorf("unsupported charset %q", charset)
			}
		},
	}
	subject := strings.TrimSpace(parsed.Header.Get("Subject"))
	if decodedSubject, decodeErr := wordDecoder.DecodeHeader(subject); decodeErr == nil {
		subject = decodedSubject
	}
	var toList, ccList []Recipient
	var toErr, ccErr error
	if rawTo := strings.TrimSpace(parsed.Header.Get("To")); rawTo != "" {
		if addrs, parseErr := (&stdmail.AddressParser{WordDecoder: wordDecoder}).ParseList(rawTo); parseErr == nil {
			for _, addr := range addrs {
				toList = append(toList, Recipient{Name: addr.Name, Address: MailboxAddrSpec(addr.Address)})
			}
		} else {
			toErr = parseErr
		}
	}
	if rawCC := strings.TrimSpace(parsed.Header.Get("Cc")); rawCC != "" {
		if addrs, parseErr := (&stdmail.AddressParser{WordDecoder: wordDecoder}).ParseList(rawCC); parseErr == nil {
			for _, addr := range addrs {
				ccList = append(ccList, Recipient{Name: addr.Name, Address: MailboxAddrSpec(addr.Address)})
			}
		} else {
			ccErr = parseErr
		}
	}
	fromRaw := strings.TrimSpace(parsed.Header.Get("From"))
	fromDisplay := fromRaw
	if fromRaw != "" {
		if addr, parseErr := (&stdmail.AddressParser{WordDecoder: wordDecoder}).Parse(fromRaw); parseErr == nil {
			fromDisplay = formatForwardQuoteRecipient(Recipient{Name: addr.Name, Address: MailboxAddrSpec(addr.Address)})
		}
	}
	return ThreadSource{
		Subject:             subject,
		From:                fromRaw,
		FromDisplay:         fromDisplay,
		To:                  toList,
		CC:                  ccList,
		MessageID:           ids[0],
		References:          strings.TrimSpace(parsed.Header.Get("References")),
		InReplyTo:           strings.TrimSpace(parsed.Header.Get("In-Reply-To")),
		RecipientParseError: errors.Join(toErr, ccErr),
	}, nil
}

func finishDraftForward(stage *adoptionStaging, ref string, publicationStarted bool, resultErr error) error {
	retained, path := false, ""
	if stage != nil {
		path = stage.path
		if resultErr == nil || !publicationStarted {
			cleanupErr := stage.cleanup()
			retained = cleanupErr != nil
			resultErr = errors.Join(resultErr, cleanupErr)
		} else {
			retained = stage.owned
		}
		resultErr = errors.Join(resultErr, stage.close())
	}
	if resultErr == nil {
		return nil
	}
	if publicationStarted || retained {
		return &DraftAdoptionError{
			Ref:                ref,
			StagingPath:        path,
			PublicationStarted: publicationStarted,
			StagingRetained:    retained,
			Err:                resultErr,
		}
	}
	return resultErr
}

func forwardSourceIncompleteError(message Message, wantBody bool, wantAttachments bool) error {
	detail := "the forward source is incomplete"
	switch {
	case wantBody && wantAttachments:
		detail = "the forward source is partial; the requested body and attachments cannot be verified"
	case wantBody:
		detail = "the forward source is partial; the requested original body cannot be verified"
	case wantAttachments:
		detail = "the forward source is partial; its attachments cannot be proven complete"
	}
	if len(message.MissingParts) > 0 {
		detail += " (missing: " + strings.Join(message.MissingParts, ", ") + ")"
	}
	if message.Hydration != nil && message.Hydration.Remediation != "" {
		detail += "; " + message.Hydration.Remediation
	}
	return &OperationError{
		Code:    "forward_source_incomplete",
		Message: detail,
	}
}

func (s *Service) openForwardSource(ctx context.Context, ref string, includeOriginal bool, includeAttachments bool) (ForwardSource, error) {
	if provider, ok := s.reads.(ForwardSourceProvider); ok {
		return provider.OpenForwardSource(ctx, ref, includeOriginal, includeAttachments)
	}
	source, err := s.ThreadSource(ctx, ref)
	if err != nil {
		return nil, err
	}
	intent := MessageReadIntentAttachments
	if includeOriginal {
		intent = MessageReadIntentFull
	}
	message, err := s.GetMessageWithIntent(ctx, ref, intent)
	if err != nil {
		return nil, err
	}
	return &fallbackForwardSource{
		service: s,
		ref:     ref,
		thread:  source,
		message: message,
	}, nil
}

type fallbackForwardSource struct {
	service *Service
	ref     string
	thread  ThreadSource
	message Message
}

func (f *fallbackForwardSource) ThreadSource() ThreadSource { return f.thread }
func (f *fallbackForwardSource) Message() Message           { return f.message }
func (f *fallbackForwardSource) BodyComplete() bool         { return f.message.ContentComplete }
func (f *fallbackForwardSource) AttachmentsComplete() bool {
	if !f.message.ContentComplete {
		return false
	}
	for _, attachment := range f.message.Attachments {
		if !attachment.Downloaded {
			return false
		}
	}
	return true
}
func (f *fallbackForwardSource) SaveAttachmentTo(ctx context.Context, attachmentID string, outputPath string) error {
	return f.service.reads.SaveAttachmentTo(ctx, f.ref, attachmentID, outputPath)
}
func (f *fallbackForwardSource) VerifyIdentity(ctx context.Context) error { return ctx.Err() }
func (f *fallbackForwardSource) Close() error                             { return nil }

func buildForwardQuoteSnapshot(ctx context.Context, source ThreadSource, message Message) (*DraftQuoteSnapshot, error) {
	from := formatForwardQuoteFrom(source, message)
	date := formatForwardQuoteDate(source, message)
	subject := sanitizeQuoteHeaderValue(source.Subject)
	if subject == "" {
		subject = sanitizeQuoteHeaderValue(message.Summary.Subject)
	}
	toRecipients := source.To
	if len(toRecipients) == 0 {
		toRecipients = message.To
	}
	ccRecipients := source.CC
	if len(ccRecipients) == 0 {
		ccRecipients = message.CC
	}

	snapshot := &DraftQuoteSnapshot{
		From:    from,
		Date:    date,
		Subject: subject,
		To:      formatForwardQuoteRecipients(toRecipients),
		CC:      formatForwardQuoteRecipients(ccRecipients),
	}

	if message.DraftHTML != "" {
		preprocessed, err := preprocessForwardQuoteHTML(ctx, message.DraftHTML, message.InlineContentIDs)
		if err != nil {
			return nil, err
		}
		snapshot.Format = DraftBodyHTML
		snapshot.Body = preprocessed
	} else {
		plain := message.Content
		if message.DraftPlain != nil {
			plain = *message.DraftPlain
		}
		plain = strings.ReplaceAll(plain, "\x00", "")
		snapshot.Format = DraftBodyPlain
		snapshot.Body = normalizeFragmentLineEndings(plain)
	}
	if err := validateDraftQuoteSnapshot(*snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func formatForwardQuoteFrom(source ThreadSource, message Message) string {
	if value := sanitizeQuoteHeaderValue(source.FromDisplay); value != "" {
		return value
	}
	if strings.TrimSpace(source.From) != "" {
		if parsed, err := stdmail.ParseAddress(source.From); err == nil {
			return formatForwardQuoteRecipient(Recipient{Name: parsed.Name, Address: MailboxAddrSpec(parsed.Address)})
		}
		if decoded, err := (&mime.WordDecoder{}).DecodeHeader(source.From); err == nil {
			if value := sanitizeQuoteHeaderValue(decoded); value != "" {
				return value
			}
		}
		if value := sanitizeQuoteHeaderValue(source.From); value != "" {
			return value
		}
	}
	return sanitizeQuoteHeaderValue(message.Summary.Sender)
}

func formatForwardQuoteDate(source ThreadSource, message Message) string {
	if value := sanitizeQuoteHeaderValue(source.Date); value != "" {
		return value
	}
	if value := sanitizeQuoteHeaderValue(message.Summary.DateSent); value != "" {
		return value
	}
	return sanitizeQuoteHeaderValue(message.Summary.DateReceived)
}

func formatForwardQuoteRecipients(recipients []Recipient) string {
	if len(recipients) == 0 {
		return ""
	}
	parts := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		formatted := formatForwardQuoteRecipient(recipient)
		if formatted != "" {
			parts = append(parts, formatted)
		}
	}
	return strings.Join(parts, ", ")
}

func formatForwardQuoteRecipient(recipient Recipient) string {
	name := sanitizeQuoteHeaderValue(recipient.Name)
	address := sanitizeQuoteHeaderValue(recipient.Address)
	if name == "" {
		return address
	}
	if address == "" {
		return name
	}
	return name + " <" + address + ">"
}

func sanitizeQuoteHeaderValue(value string) string {
	if value == "" {
		return ""
	}
	var builder strings.Builder
	builder.Grow(len(value))
	for _, r := range value {
		if r == '\r' || r == '\n' || r == '\t' {
			builder.WriteByte(' ')
			continue
		}
		if r == 0 || r < 0x20 || r == 0x7f {
			continue
		}
		if r == utf8.RuneError && !utf8.ValidString(value) {
			continue
		}
		builder.WriteRune(r)
	}
	normalized := strings.Join(strings.Fields(builder.String()), " ")
	if len(normalized) > MaximumDraftSubjectBytes {
		normalized = truncateUTF8Bytes(normalized, MaximumDraftSubjectBytes)
	}
	return normalized
}

// preprocessForwardQuoteHTML replaces each complete parsed <img> element whose
// src uses the cid: scheme with a single text node ([image: NAME] when the same
// verified source identifies a safe filename, otherwise [image]) before the
// source fragment is sanitized. Removing the <img> prevents alt text from being
// emitted beside the placeholder. Remote image URLs remain untouched for the
// generic sanitizer allowlist.
func preprocessForwardQuoteHTML(ctx context.Context, rawHTML string, inlineContentIDs map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(rawHTML) > MaximumDraftBodyBytes {
		return "", validationError("draft body exceeds 4 MiB")
	}
	if !utf8.ValidString(rawHTML) || strings.ContainsRune(rawHTML, 0) {
		return "", validationError("source HTML contains invalid characters")
	}
	document, err := html.Parse(contextReader{ctx: ctx, reader: strings.NewReader(rawHTML)})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", validationError("source HTML could not be parsed")
	}
	if err := validateDraftContentTree(ctx, document); err != nil {
		return "", err
	}
	body := findHTMLBodyNode(document)
	if body == nil {
		return "", nil
	}
	lookup := buildInlineContentIDLookup(inlineContentIDs)
	if err := replaceCIDImageNodes(ctx, body, lookup); err != nil {
		return "", err
	}
	output := draftHTMLWriter{ctx: ctx}
	for child := body.FirstChild; child != nil; child = child.NextSibling {
		if err := html.Render(&output, child); err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(output.value.String()), ctx.Err()
}

func findHTMLBodyNode(root *html.Node) *html.Node {
	for node := root; node != nil; {
		if node.Type == html.ElementNode && node.Data == "body" {
			return node
		}
		if node.FirstChild != nil {
			node = node.FirstChild
			continue
		}
		for node != root && node.NextSibling == nil {
			node = node.Parent
		}
		if node == root {
			break
		}
		node = node.NextSibling
	}
	return nil
}

type inlineContentIDLookup struct {
	exact map[string]string
	lower map[string]string
}

func buildInlineContentIDLookup(raw map[string]string) inlineContentIDLookup {
	lookup := inlineContentIDLookup{}
	if len(raw) == 0 {
		return lookup
	}
	lookup.exact = make(map[string]string, len(raw))
	lookup.lower = make(map[string]string, len(raw))
	for cid, name := range raw {
		normalized := normalizeInlineContentID(cid)
		if normalized == "" {
			continue
		}
		lookup.exact[normalized] = name
		lowerKey := strings.ToLower(normalized)
		if _, exists := lookup.lower[lowerKey]; !exists {
			lookup.lower[lowerKey] = name
		}
	}
	return lookup
}

func (l inlineContentIDLookup) placeholder(cidRaw string) string {
	normalized := normalizeInlineContentID(cidRaw)
	if normalized == "" {
		return "[image]"
	}
	name, ok := l.exact[normalized]
	if !ok {
		name = l.lower[strings.ToLower(normalized)]
	}
	if validDraftAttachmentFilename(name) {
		return "[image: " + name + "]"
	}
	return "[image]"
}

func normalizeInlineContentID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if unescaped, err := url.PathUnescape(trimmed); err == nil {
		trimmed = strings.TrimSpace(unescaped)
	}
	trimmed = strings.TrimPrefix(trimmed, "<")
	trimmed = strings.TrimSuffix(trimmed, ">")
	return strings.TrimSpace(trimmed)
}

func replaceCIDImageNodes(ctx context.Context, parent *html.Node, lookup inlineContentIDLookup) error {
	for child := parent.FirstChild; child != nil; {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := child.NextSibling
		if child.Type == html.ElementNode && child.Data == "img" {
			if cidTarget, ok := cidImageSource(child); ok {
				placeholder := &html.Node{
					Type: html.TextNode,
					Data: lookup.placeholder(cidTarget),
				}
				parent.InsertBefore(placeholder, child)
				parent.RemoveChild(child)
				child = next
				continue
			}
		}
		if child.FirstChild != nil {
			if err := replaceCIDImageNodes(ctx, child, lookup); err != nil {
				return err
			}
		}
		child = next
	}
	return nil
}

func cidImageSource(node *html.Node) (string, bool) {
	for _, attr := range node.Attr {
		if !strings.EqualFold(attr.Key, "src") {
			continue
		}
		value := strings.TrimSpace(attr.Val)
		if len(value) >= 4 && strings.EqualFold(value[:4], "cid:") {
			return value[4:], true
		}
		return "", false
	}
	return "", false
}
