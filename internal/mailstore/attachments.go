package mailstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/emersion/go-message"
	"golang.org/x/text/unicode/norm"

	"mailcli/internal/mail"
)

type attachmentRecord struct {
	ID   string
	Name string
}

const (
	maximumExternalAttachmentDirectoryEntries = 10_000
	maximumExternalAttachmentHashCandidates   = 128
	maximumExternalAttachmentHashBytes        = int64(1 << 30)
)

type externalAttachmentDiscoveryBudget struct {
	directoryEntries          int
	hashedAmbiguityCandidates int
	hashBytes                 int64
}

type externalAttachment struct {
	Path     string
	Size     int64
	identity os.FileInfo
	budget   *externalAttachmentDiscoveryBudget
}

func (budget *externalAttachmentDiscoveryBudget) reserveHashBytes(size int64) error {
	if size < 0 || budget.hashBytes > maximumExternalAttachmentHashBytes ||
		size > maximumExternalAttachmentHashBytes-budget.hashBytes {
		return externalAttachmentResourceLimit("cumulative hash bytes", maximumExternalAttachmentHashBytes)
	}
	budget.hashBytes += size
	return nil
}

func externalAttachmentResourceLimit(resource string, limit int64) error {
	return operationError(
		"attachment_resource_limit",
		fmt.Sprintf("external attachment discovery is incomplete: %s limit of %d exceeded", resource, limit),
	)
}

func (s *Store) messageAttachments(
	ctx context.Context,
	resolved resolvedMessage,
	source *emlxSource,
	parts map[string]mimePart,
) ([]mail.Attachment, error) {
	records, err := s.attachmentRecords(ctx, resolved.Record.RowID)
	if err != nil {
		return nil, err
	}
	records, err = mergeAttachmentRecords(records, parts)
	if err != nil {
		return nil, err
	}
	attachments := make([]mail.Attachment, 0, len(records))
	for _, record := range records {
		external, available, err := s.findExternalAttachment(ctx, resolved, record)
		if err != nil {
			return nil, err
		}
		part, hasPart := parts[record.ID]
		name := record.Name
		if name == "" && hasPart {
			name = part.Name
		}
		attachment := mail.Attachment{
			ID: record.ID, Name: name, MIMEType: guessedMIMEType(name),
			Downloaded: available || (hasPart && !source.partial && part.Complete),
		}
		if hasPart && part.MIMEType != "" {
			mediaType := part.MIMEType
			attachment.MIMEType = &mediaType
		}
		if available {
			attachment.Size = external.Size
			attachment.SizeKnown = true
		} else if hasPart && !source.partial && part.Complete {
			attachment.Size = part.Size
			attachment.SizeKnown = true
		}
		attachments = append(attachments, attachment)
	}
	return attachments, nil
}

func (s *Store) SaveAttachmentTo(
	ctx context.Context,
	messageRef string,
	attachmentID string,
	outputPath string,
) error {
	_, err := s.saveAttachmentToWithEvidence(ctx, messageRef, attachmentID, outputPath)
	return err
}

func (s *Store) saveAttachmentToWithEvidence(
	ctx context.Context,
	messageRef string,
	attachmentID string,
	outputPath string,
) (result mail.AttachmentEvidence, resultErr error) {
	resolved, source, err := s.openMessageSource(ctx, messageRef)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	defer joinCloseError(&resultErr, source, "message source")
	records, err := s.attachmentRecords(ctx, resolved.Record.RowID)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	var selected attachmentRecord
	foundInStore := false
	for _, record := range records {
		if record.ID == attachmentID {
			selected = record
			foundInStore = true
			break
		}
	}
	if foundInStore {
		external, available, err := s.findExternalAttachment(ctx, resolved, selected)
		if err != nil {
			return mail.AttachmentEvidence{}, err
		}
		if available {
			return s.copyExternalAttachmentWithEvidence(ctx, external, outputPath)
		}
	}
	document, err := parseMIMEDocumentWithContext(ctx, source.Reader(), source.partial, false, false)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	part, foundInMIME := document.Parts[attachmentID]
	if !foundInMIME {
		if !foundInStore {
			return mail.AttachmentEvidence{}, operationError("not_found", "attachment is not present on this message")
		}
		return mail.AttachmentEvidence{}, operationError(
			"attachment_not_downloaded",
			"attachment bytes are not downloaded; a targeted Mail.app fallback is required",
		)
	}
	if !part.Complete {
		return mail.AttachmentEvidence{}, operationError(
			"attachment_not_downloaded",
			"attachment bytes are not downloaded; a targeted Mail.app fallback is required",
		)
	}
	return extractMIMEAttachmentWithEvidence(ctx, source.Reader(), attachmentID, outputPath)
}

// saveMaterializedAttachmentWithEvidence copies an externally materialized
// attachment without opening the message source. It serves the IMAP fallback
// of attachments save: when Mail stored the bytes as an external file, the
// fallback must not re-hydrate the whole message over IMAP. saved=false means
// the attachment is not locally materialized and the caller may hydrate.
func (s *Store) saveMaterializedAttachmentWithEvidence(
	ctx context.Context,
	messageRef string,
	attachmentID string,
	outputPath string,
) (evidence mail.AttachmentEvidence, saved bool, resultErr error) {
	resolved, err := s.resolveMessage(ctx, messageRef)
	if err != nil {
		return mail.AttachmentEvidence{}, false, err
	}
	records, err := s.attachmentRecords(ctx, resolved.Record.RowID)
	if err != nil {
		return mail.AttachmentEvidence{}, false, err
	}
	for _, record := range records {
		if record.ID != attachmentID {
			continue
		}
		external, available, err := s.findExternalAttachment(ctx, resolved, record)
		if err != nil {
			return mail.AttachmentEvidence{}, false, err
		}
		if !available {
			return mail.AttachmentEvidence{}, false, nil
		}
		evidence, err := s.copyExternalAttachmentWithEvidence(ctx, external, outputPath)
		return evidence, true, err
	}
	return mail.AttachmentEvidence{}, false, nil
}

func mergeAttachmentRecords(
	records []attachmentRecord,
	parts map[string]mimePart,
) ([]attachmentRecord, error) {
	byID := make(map[string]attachmentRecord, len(records)+len(parts))
	for _, record := range records {
		byID[record.ID] = record
	}
	for identifier, part := range parts {
		if record, exists := byID[identifier]; exists {
			if part.Name != "" {
				record.Name = part.Name
				byID[identifier] = record
			}
			continue
		}
		byID[identifier] = attachmentRecord{ID: identifier, Name: part.Name}
	}
	merged := make([]attachmentRecord, 0, len(byID))
	for _, record := range byID {
		merged = append(merged, record)
	}
	sort.Slice(merged, func(left int, right int) bool { return merged[left].ID < merged[right].ID })
	return merged, nil
}

func (s *Store) attachmentRecords(
	ctx context.Context,
	rowID int64,
) (result []attachmentRecord, resultErr error) {
	rows, err := s.database.QueryContext(ctx, `
		SELECT COALESCE(attachment_id, ''), COALESCE(name, '')
		FROM attachments
		WHERE message = ?
		ORDER BY attachment_id, ROWID
	`, rowID)
	if err != nil {
		return nil, fmt.Errorf("list Envelope Index attachments: %w", err)
	}
	defer joinCloseError(&resultErr, rows, "attachment rows")
	var records []attachmentRecord
	// The one duplicate rule for every catalog reader: a repeated
	// identifier cannot select a single attachment, so list, detail and
	// both save paths fail before any output is opened.
	seen := make(map[string]struct{})
	for rows.Next() {
		var record attachmentRecord
		if err := rows.Scan(&record.ID, &record.Name); err != nil {
			return nil, fmt.Errorf("scan Envelope Index attachment: %w", err)
		}
		if !validAttachmentID(record.ID) {
			return nil, operationError("unsupported_mail_store_schema", "attachment has an unsafe MIME part identifier")
		}
		if _, duplicate := seen[record.ID]; duplicate {
			return nil, operationError("ambiguous_attachment", "attachment identifier is duplicated")
		}
		seen[record.ID] = struct{}{}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Envelope Index attachments: %w", err)
	}
	return records, nil
}

func (s *Store) findExternalAttachment(
	ctx context.Context,
	resolved resolvedMessage,
	record attachmentRecord,
) (result externalAttachment, available bool, resultErr error) {
	if err := ctx.Err(); err != nil {
		return externalAttachment{}, false, err
	}
	directory, err := s.attachmentDirectory(resolved, record.ID)
	if err != nil {
		return externalAttachment{}, false, err
	}
	directoryFile, _, err := openDirectoryPath(s.versionDirectory, s.versionRoot, directory)
	if os.IsNotExist(err) {
		return externalAttachment{}, false, nil
	}
	if err != nil {
		return externalAttachment{}, false, externalAttachmentPathError("directory", err)
	}
	defer joinCloseError(&resultErr, directoryFile, "external attachment directory")
	budget := &externalAttachmentDiscoveryBudget{}
	entries := make([]os.DirEntry, 0)
	directoryEnded := false
	for len(entries) < maximumExternalAttachmentDirectoryEntries {
		if err := ctx.Err(); err != nil {
			return externalAttachment{}, false, err
		}
		readSize := maximumExternalAttachmentDirectoryEntries - len(entries)
		if readSize > 128 {
			readSize = 128
		}
		batch, readErr := directoryFile.ReadDir(readSize)
		entries = append(entries, batch...)
		budget.directoryEntries = len(entries)
		if errors.Is(readErr, io.EOF) {
			directoryEnded = true
			break
		}
		if readErr != nil {
			return externalAttachment{}, false, fmt.Errorf("list external attachment files: %w", readErr)
		}
	}
	if len(entries) == maximumExternalAttachmentDirectoryEntries && !directoryEnded {
		extra, readErr := directoryFile.ReadDir(1)
		if len(extra) > 0 {
			budget.directoryEntries++
			return externalAttachment{}, false, externalAttachmentResourceLimit(
				"directory entries", maximumExternalAttachmentDirectoryEntries,
			)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return externalAttachment{}, false, fmt.Errorf("finish listing external attachment files: %w", readErr)
		}
	}
	files := make([]externalAttachment, 0, len(entries))
	nameMatches := make([]externalAttachment, 0, 1)
	wantedName := norm.NFC.String(record.Name)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return externalAttachment{}, false, err
		}
		path := filepath.Join(directory, entry.Name())
		file, fileInfo, err := openRegularPath(s.versionDirectory, s.versionRoot, path)
		if err != nil {
			return externalAttachment{}, false, externalAttachmentPathError("file", err)
		}
		if err := file.Close(); err != nil {
			return externalAttachment{}, false, fmt.Errorf("close external attachment file: %w", err)
		}
		candidate := externalAttachment{
			Path: path, Size: fileInfo.Size(), identity: fileInfo, budget: budget,
		}
		files = append(files, candidate)
		if wantedName != "" && norm.NFC.String(entry.Name()) == wantedName {
			nameMatches = append(nameMatches, candidate)
		}
	}
	if len(nameMatches) == 1 {
		return nameMatches[0], true, nil
	}
	if len(nameMatches) > 1 {
		return s.selectIdenticalAttachment(ctx, nameMatches)
	}
	if len(files) == 0 {
		return externalAttachment{}, false, nil
	}
	if len(files) == 1 {
		return files[0], true, nil
	}
	return s.selectIdenticalAttachment(ctx, files)
}

func externalAttachmentPathError(kind string, err error) error {
	var typed *Error
	if errors.As(err, &typed) && typed.Code == "unsafe_message_source" {
		return operationError(
			"ambiguous_attachment", "external attachment "+kind+" has an unsafe path",
		)
	}
	return fmt.Errorf("open external attachment %s: %w", kind, err)
}

func (s *Store) attachmentDirectory(resolved resolvedMessage, attachmentID string) (string, error) {
	if !validAttachmentID(attachmentID) {
		return "", operationError("invalid_argument", "attachment id is not a MIME part path")
	}
	messageBase, err := s.messageBasePath(resolved.PhysicalLocation, resolved.Record.RowID)
	if err != nil {
		return "", err
	}
	bucketRoot := filepath.Dir(filepath.Dir(messageBase))
	return filepath.Join(
		bucketRoot, "Attachments", strconv.FormatInt(resolved.Record.RowID, 10), attachmentID,
	), nil
}

func validAttachmentID(value string) bool {
	if value == "" {
		return false
	}
	for _, component := range strings.Split(value, ".") {
		part, err := strconv.ParseInt(component, 10, 32)
		if err != nil || part < 1 || strconv.FormatInt(part, 10) != component {
			return false
		}
	}
	return true
}

func (s *Store) selectIdenticalAttachment(ctx context.Context, files []externalAttachment) (externalAttachment, bool, error) {
	if len(files) == 0 {
		return externalAttachment{}, false, operationError(
			"ambiguous_attachment", "external attachment candidate set is empty",
		)
	}
	budget := files[0].budget
	if budget == nil {
		budget = &externalAttachmentDiscoveryBudget{}
	}
	for index := range files {
		files[index].budget = budget
	}
	sort.Slice(files, func(left int, right int) bool { return files[left].Path < files[right].Path })
	var expected [sha256.Size]byte
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return externalAttachment{}, false, err
		}
		if budget.hashedAmbiguityCandidates >= maximumExternalAttachmentHashCandidates {
			return externalAttachment{}, false, externalAttachmentResourceLimit(
				"hashed ambiguity candidates", maximumExternalAttachmentHashCandidates,
			)
		}
		budget.hashedAmbiguityCandidates++
		digest, err := s.hashStoreFile(ctx, file)
		if err != nil {
			return externalAttachment{}, false, err
		}
		if index == 0 {
			expected = digest
			continue
		}
		if digest != expected {
			return externalAttachment{}, false, operationError(
				"ambiguous_attachment", "multiple external attachment files have different bytes",
			)
		}
	}
	return files[0], true, nil
}

func (s *Store) hashStoreFile(ctx context.Context, selected externalAttachment) (result [sha256.Size]byte, resultErr error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	file, opened, err := openRegularPath(s.versionDirectory, s.versionRoot, selected.Path)
	if err != nil {
		return result, fmt.Errorf("open external attachment for hashing: %w", err)
	}
	defer joinCloseError(&resultErr, file, "external attachment")
	if !sameExternalAttachment(selected, opened) {
		return result, operationError("store_changed", "external attachment changed before hashing")
	}
	budget := selected.budget
	if budget == nil {
		budget = &externalAttachmentDiscoveryBudget{}
	}
	if err := budget.reserveHashBytes(selected.Size); err != nil {
		return result, err
	}
	hash := sha256.New()
	copied, err := io.CopyN(hash, mimeContextReader{ctx: ctx, reader: file}, selected.Size)
	if contextErr := ctx.Err(); contextErr != nil {
		return result, contextErr
	}
	if errors.Is(err, io.EOF) {
		return result, operationError("store_changed", "external attachment ended before its pinned size")
	}
	if err != nil {
		return result, fmt.Errorf("hash external attachment: %w", err)
	}
	if copied != selected.Size {
		return result, operationError("store_changed", "external attachment ended before its pinned size")
	}
	final, err := file.Stat()
	if err != nil || opened.Size() != final.Size() || !opened.ModTime().Equal(final.ModTime()) {
		return result, operationError("store_changed", "external attachment changed while hashing")
	}
	copy(result[:], hash.Sum(nil))
	return result, nil
}

func (s *Store) copyExternalAttachment(ctx context.Context, selected externalAttachment, outputPath string) error {
	_, err := s.copyExternalAttachmentWithEvidence(ctx, selected, outputPath)
	return err
}

func (s *Store) copyExternalAttachmentWithEvidence(
	ctx context.Context,
	selected externalAttachment,
	outputPath string,
) (evidence mail.AttachmentEvidence, resultErr error) {
	expectedDigest, err := s.hashStoreFile(ctx, selected)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	source, openedInfo, err := openRegularPath(s.versionDirectory, s.versionRoot, selected.Path)
	if err != nil {
		return mail.AttachmentEvidence{}, fmt.Errorf("open external attachment: %w", err)
	}
	if !sameExternalAttachment(selected, openedInfo) {
		resultErr := error(operationError("store_changed", "external attachment changed before copying"))
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	proof, err := writeVerifiedExclusiveFileWithEvidence(ctx, outputPath, source, selected.Size, expectedDigest)
	if err != nil {
		resultErr := err
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	finalInfo, err := source.Stat()
	if err != nil || openedInfo.Size() != finalInfo.Size() ||
		!openedInfo.ModTime().Equal(finalInfo.ModTime()) {
		resultErr := error(operationError("store_changed", "external attachment changed while copying"))
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	pathFile, pathInfo, err := openRegularPath(s.versionDirectory, s.versionRoot, selected.Path)
	if err != nil {
		resultErr := fmt.Errorf("recheck external attachment path: %w", err)
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	pathCloseErr := pathFile.Close()
	if !sameExternalAttachment(selected, pathInfo) {
		resultErr := error(operationError("store_changed", "external attachment path changed while copying"))
		if pathCloseErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close external attachment path: %w", pathCloseErr))
		}
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	if pathCloseErr != nil {
		resultErr := fmt.Errorf("close external attachment path: %w", pathCloseErr)
		joinCloseError(&resultErr, source, "external attachment")
		return mail.AttachmentEvidence{}, resultErr
	}
	if err := source.Close(); err != nil {
		return mail.AttachmentEvidence{}, fmt.Errorf("close external attachment: %w", err)
	}
	return mail.AttachmentEvidence{
		Path: outputPath, Size: proof.size, SHA256: hex.EncodeToString(proof.digest[:]),
		Identity: proof.identity,
	}, nil
}

func sameExternalAttachment(selected externalAttachment, opened os.FileInfo) bool {
	return selected.identity != nil && os.SameFile(selected.identity, opened) &&
		selected.Size == opened.Size() && selected.identity.ModTime().Equal(opened.ModTime())
}

func extractMIMEAttachment(reader io.Reader, attachmentID string, outputPath string) error {
	_, err := extractMIMEAttachmentWithEvidence(context.Background(), reader, attachmentID, outputPath)
	return err
}

func extractMIMEAttachmentWithEvidence(
	ctx context.Context,
	reader io.Reader,
	attachmentID string,
	outputPath string,
) (evidence mail.AttachmentEvidence, resultErr error) {
	err := walkSelectedMIMEParts(ctx, reader, map[string]int{attachmentID: 0}, func(_ int, body io.Reader) error {
		proof, err := writeExclusiveFileWithEvidence(ctx, outputPath, body)
		if err == nil {
			evidence = mail.AttachmentEvidence{Path: outputPath, Size: proof.size, SHA256: hex.EncodeToString(proof.digest[:]), Identity: proof.identity}
		}
		return err
	})
	return evidence, err
}

func stageForwardMIMEParts(ctx context.Context, source io.ReadSeeker, attachments []mail.Attachment, stage mail.ForwardAttachmentStage) error {
	if len(attachments) == 0 {
		return ctx.Err()
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return err
	}
	selected := make(map[string]int, len(attachments))
	for index, attachment := range attachments {
		if _, duplicate := selected[attachment.ID]; duplicate {
			return operationError("invalid_message_source", "duplicate MIME attachment ID")
		}
		selected[attachment.ID] = index
	}
	return walkSelectedMIMEParts(ctx, source, selected, func(index int, body io.Reader) error {
		return stage(index, func(path string, remaining int64) error {
			_, err := writeExclusiveFileWithEvidence(ctx, path, io.LimitReader(body, remaining+1))
			return err
		})
	})
}

func walkSelectedMIMEParts(ctx context.Context, reader io.Reader, selected map[string]int, visit func(int, io.Reader) error) error {
	errExtracted := errors.New("selected MIME parts extracted")
	entity, readErr := message.Read(mimeContextReader{ctx: ctx, reader: reader})
	if entity == nil || readErr != nil && !mimeDecodingWarning(readErr) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return operationError("invalid_message_source", fmt.Sprintf("parse RFC message: %v", readErr))
	}
	walkErr := entity.Walk(func(path []int, part *message.Entity, partErr error) error {
		id := mimePartID(path)
		index, requested := selected[id]
		if !requested || part.MultipartReader() != nil {
			return nil
		}
		if len(path) == 0 {
			partErr = readErr
		}
		if mimeDecodingWarning(partErr) {
			return operationError("attachment_not_downloaded", "the selected MIME attachment has unsupported decoding")
		}
		if partErr != nil {
			return partErr
		}
		if err := visit(index, part.Body); err != nil {
			return err
		}
		delete(selected, id)
		if len(selected) == 0 {
			return errExtracted
		}
		return nil
	})
	if errors.Is(walkErr, errExtracted) {
		return nil
	}
	if walkErr != nil {
		return fmt.Errorf("extract MIME attachment: %w", walkErr)
	}
	return operationError("not_found", "MIME attachment part is not present")
}

type attachmentOutputExpectation struct {
	size   int64
	digest [sha256.Size]byte
}

func writeVerifiedExclusiveFile(
	path string,
	reader io.Reader,
	size int64,
	digest [sha256.Size]byte,
) error {
	_, err := writeAttachmentOutputWithEvidence(context.Background(), path, reader, &attachmentOutputExpectation{size: size, digest: digest})
	return err
}

type attachmentOutputEvidence struct {
	size     int64
	digest   [sha256.Size]byte
	identity os.FileInfo
}

func writeExclusiveFileWithEvidence(
	ctx context.Context,
	path string,
	reader io.Reader,
) (attachmentOutputEvidence, error) {
	return writeAttachmentOutputWithEvidence(ctx, path, reader, nil)
}

func writeVerifiedExclusiveFileWithEvidence(
	ctx context.Context,
	path string,
	reader io.Reader,
	size int64,
	digest [sha256.Size]byte,
) (attachmentOutputEvidence, error) {
	return writeAttachmentOutputWithEvidence(ctx, path, reader, &attachmentOutputExpectation{size: size, digest: digest})
}

func writeAttachmentOutputWithEvidence(
	ctx context.Context,
	path string,
	reader io.Reader,
	expected *attachmentOutputExpectation,
) (proof attachmentOutputEvidence, resultErr error) {
	if err := ctx.Err(); err != nil {
		return attachmentOutputEvidence{}, err
	}
	limit, bounded := mail.AttachmentWriteLimit(ctx)
	if bounded && expected != nil && expected.size > limit {
		return attachmentOutputEvidence{}, mail.ErrAttachmentWriteLimit
	}
	parentPath := filepath.Dir(path)
	parentIdentity, err := os.Lstat(parentPath)
	if err != nil {
		return attachmentOutputEvidence{}, fmt.Errorf("inspect attachment output directory: %w", err)
	}
	if !parentIdentity.IsDir() || parentIdentity.Mode()&os.ModeSymlink != 0 {
		return attachmentOutputEvidence{}, operationError(
			"unsafe_message_source", "attachment output parent is not a directory",
		)
	}
	root, err := os.OpenRoot(parentPath)
	if err != nil {
		return attachmentOutputEvidence{}, fmt.Errorf("open attachment output directory: %w", err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("close attachment output directory: %w", err))
		}
	}()
	name := filepath.Base(path)
	file, identity, err := openExclusiveAttachmentOutput(root, parentPath, parentIdentity, name)
	if err != nil {
		return attachmentOutputEvidence{}, err
	}
	defer func() {
		if err := file.Close(); err != nil {
			closeErr := fmt.Errorf("close attachment output: %w", err)
			if resultErr == nil {
				resultErr = closeErr
			} else {
				resultErr = errors.Join(resultErr, closeErr)
			}
		}
		if resultErr != nil {
			if cleanupErr := removeOwnedAttachmentOutput(root, name, identity); cleanupErr != nil {
				resultErr = errors.Join(resultErr, cleanupErr)
			}
		}
	}()
	digest := sha256.New()
	source := io.Reader(mimeContextReader{ctx: ctx, reader: reader})
	if bounded {
		source = io.LimitReader(source, limit+1)
	}
	copied, copyErr := io.Copy(file, io.TeeReader(source, digest))
	if copyErr != nil {
		return attachmentOutputEvidence{}, fmt.Errorf("write attachment output: %w", copyErr)
	}
	if bounded && copied > limit {
		return attachmentOutputEvidence{}, mail.ErrAttachmentWriteLimit
	}
	actualDigest := [sha256.Size]byte{}
	copy(actualDigest[:], digest.Sum(nil))
	if expected == nil {
		expected = &attachmentOutputExpectation{size: copied, digest: actualDigest}
	}
	if copied != expected.size || actualDigest != expected.digest {
		return attachmentOutputEvidence{}, operationError("store_changed", "attachment bytes changed while copying")
	}
	if err := verifyAttachmentOutput(ctx, root, parentPath, parentIdentity, name, file, identity, *expected); err != nil {
		return attachmentOutputEvidence{}, err
	}
	finalIdentity, err := file.Stat()
	if err != nil {
		return attachmentOutputEvidence{}, fmt.Errorf("inspect verified attachment output: %w", err)
	}
	return attachmentOutputEvidence{size: copied, digest: actualDigest, identity: finalIdentity}, nil
}

func openExclusiveAttachmentOutput(
	root *os.Root,
	parentPath string,
	parentIdentity os.FileInfo,
	name string,
) (*os.File, os.FileInfo, error) {
	if err := verifyAttachmentOutputParent(root, parentPath, parentIdentity); err != nil {
		return nil, nil, err
	}
	file, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("create attachment output: %w", err)
	}
	identity, err := file.Stat()
	if err != nil {
		closeErr := file.Close()
		return nil, nil, errors.Join(fmt.Errorf("inspect attachment output: %w", err), closeErr)
	}
	if !identity.Mode().IsRegular() {
		closeErr := file.Close()
		return nil, nil, errors.Join(
			operationError("unsafe_message_source", "attachment output is not a regular file"), closeErr,
		)
	}
	return file, identity, nil
}

func verifyAttachmentOutputParent(
	root *os.Root,
	parentPath string,
	parentIdentity os.FileInfo,
) error {
	current, err := os.Lstat(parentPath)
	if err != nil {
		return operationError("store_changed", fmt.Sprintf("attachment output directory changed: %v", err))
	}
	if !current.IsDir() || current.Mode()&os.ModeSymlink != 0 ||
		!os.SameFile(parentIdentity, current) {
		return operationError("store_changed", "attachment output directory changed")
	}
	opened, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("inspect pinned attachment output directory: %w", err)
	}
	if !opened.IsDir() || !os.SameFile(parentIdentity, opened) {
		return operationError("store_changed", "pinned attachment output directory changed")
	}
	return nil
}

func verifyAttachmentOutput(
	ctx context.Context,
	root *os.Root,
	parentPath string,
	parentIdentity os.FileInfo,
	name string,
	file *os.File,
	identity os.FileInfo,
	expected attachmentOutputExpectation,
) error {
	if err := verifyAttachmentOutputParent(root, parentPath, parentIdentity); err != nil {
		return err
	}
	pathInfo, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect attachment output after writing: %w", err)
	}
	if !pathInfo.Mode().IsRegular() || !os.SameFile(identity, pathInfo) {
		return operationError("store_changed", "attachment output changed while writing")
	}
	fileInfo, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect written attachment output: %w", err)
	}
	if fileInfo.Size() != expected.size {
		return operationError("store_changed", "attachment output size changed while writing")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind attachment output for verification: %w", err)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, mimeContextReader{ctx: ctx, reader: file}); err != nil {
		return fmt.Errorf("hash attachment output: %w", err)
	}
	actualDigest := [sha256.Size]byte{}
	copy(actualDigest[:], hash.Sum(nil))
	if actualDigest != expected.digest {
		return operationError("store_changed", "attachment output bytes changed while writing")
	}
	finalInfo, err := file.Stat()
	if err != nil || finalInfo.Size() != expected.size {
		return operationError("store_changed", "attachment output changed while verifying")
	}
	if err := verifyAttachmentOutputParent(root, parentPath, parentIdentity); err != nil {
		return err
	}
	finalPathInfo, err := root.Lstat(name)
	if err != nil || !finalPathInfo.Mode().IsRegular() || !os.SameFile(identity, finalPathInfo) {
		return operationError("store_changed", "attachment output changed while verifying")
	}
	return nil
}

func removeOwnedAttachmentOutput(root *os.Root, name string, identity os.FileInfo) error {
	pathInfo, err := root.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect attachment output for cleanup: %w", err)
	}
	if !pathInfo.Mode().IsRegular() || !os.SameFile(identity, pathInfo) {
		return nil
	}
	if err := root.Remove(name); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove attachment output: %w", err)
	}
	return nil
}
