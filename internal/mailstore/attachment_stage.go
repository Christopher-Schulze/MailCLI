package mailstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"mailcli/internal/mail"
)

// saveMIMEAttachmentWithEvidence saves one attachment of a local message in a
// single MIME pass. The parse that decides not_found, attachment_not_downloaded
// and completeness also writes the selected part's decoded bytes to a private
// stage file in the output directory; only a complete part is published under
// the output name, never replacing an existing file.
func saveMIMEAttachmentWithEvidence(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	foundInStore bool,
	attachmentID string,
	outputPath string,
) (result mail.AttachmentEvidence, resultErr error) {
	stage := &attachmentStage{ctx: ctx, partID: attachmentID, path: outputPath}
	defer func() {
		// errors.Join would wrap a lone error and hide its typed code.
		if closeErr := stage.close(); closeErr != nil {
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	document, err := parseMIMEDocumentWithStage(
		ctx, reader, partial, false, false, defaultMIMEParseBudgetLimits(), true, false, stage,
	)
	if err != nil {
		return mail.AttachmentEvidence{}, err
	}
	part, foundInMIME := document.Parts[attachmentID]
	if !foundInMIME {
		if !foundInStore {
			return mail.AttachmentEvidence{}, operationError("not_found", "attachment is not present on this message")
		}
		return mail.AttachmentEvidence{}, attachmentNotDownloadedError()
	}
	if !part.Complete {
		return mail.AttachmentEvidence{}, attachmentNotDownloadedError()
	}
	return stage.publish()
}

func attachmentNotDownloadedError() error {
	return operationError(
		"attachment_not_downloaded",
		"attachment bytes are not downloaded; a targeted Mail.app fallback is required",
	)
}

// attachmentStage receives the selected part's decoded bytes during the MIME
// pass. Write errors are recorded instead of returned, so a failing stage never
// changes how the parse classifies the part; publish reports them afterwards.
type attachmentStage struct {
	ctx    context.Context
	partID string
	path   string

	root           *os.Root
	parentPath     string
	parentIdentity os.FileInfo
	stageName      string
	file           *os.File
	identity       os.FileInfo
	digest         hash.Hash
	size           int64
	limit          int64
	bounded        bool
	exceeded       bool
	captured       bool
	err            error
}

// capture opens the stage for the selected part and returns its body teed
// into the stage.
func (s *attachmentStage) capture(body io.Reader) io.Reader {
	if s.captured {
		return body
	}
	s.captured = true
	s.err = s.open()
	return io.TeeReader(body, s)
}

func (s *attachmentStage) open() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	s.limit, s.bounded = mail.AttachmentWriteLimit(s.ctx)
	s.parentPath = filepath.Dir(s.path)
	parentIdentity, err := os.Lstat(s.parentPath)
	if err != nil {
		return fmt.Errorf("inspect attachment output directory: %w", err)
	}
	if !parentIdentity.IsDir() || parentIdentity.Mode()&os.ModeSymlink != 0 {
		return operationError("unsafe_message_source", "attachment output parent is not a directory")
	}
	s.parentIdentity = parentIdentity
	root, err := os.OpenRoot(s.parentPath)
	if err != nil {
		return fmt.Errorf("open attachment output directory: %w", err)
	}
	s.root = root
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return fmt.Errorf("name attachment stage: %w", err)
	}
	s.stageName = ".mailcli-attachment-" + hex.EncodeToString(random[:])
	file, identity, err := openExclusiveAttachmentOutput(root, s.parentPath, parentIdentity, s.stageName)
	if err != nil {
		return err
	}
	s.file, s.identity, s.digest = file, identity, sha256.New()
	return nil
}

func (s *attachmentStage) Write(buffer []byte) (int, error) {
	if s.err != nil || s.exceeded {
		return len(buffer), nil
	}
	if s.bounded && s.size+int64(len(buffer)) > s.limit {
		s.exceeded = true
		return len(buffer), nil
	}
	if _, err := s.file.Write(buffer); err != nil {
		s.err = fmt.Errorf("write attachment output: %w", err)
		return len(buffer), nil
	}
	s.digest.Write(buffer)
	s.size += int64(len(buffer))
	return len(buffer), nil
}

// publish verifies the staged bytes and links them under the output name. A
// destination filesystem without hard links gets an exclusive verified copy of
// the stage instead.
func (s *attachmentStage) publish() (mail.AttachmentEvidence, error) {
	if !s.captured {
		return mail.AttachmentEvidence{}, operationError("not_found", "MIME attachment part is not present")
	}
	if s.err != nil {
		return mail.AttachmentEvidence{}, s.err
	}
	if s.exceeded {
		return mail.AttachmentEvidence{}, mail.ErrAttachmentWriteLimit
	}
	expected := attachmentOutputExpectation{size: s.size}
	copy(expected.digest[:], s.digest.Sum(nil))
	if err := verifyAttachmentOutput(s.ctx, s.root, s.parentPath, s.parentIdentity, s.stageName, s.file, s.identity, expected); err != nil {
		return mail.AttachmentEvidence{}, err
	}
	name := filepath.Base(s.path)
	linkErr := s.root.Link(s.stageName, name)
	if errors.Is(linkErr, fs.ErrExist) {
		return mail.AttachmentEvidence{}, fmt.Errorf("create attachment output: %w", linkErr)
	}
	if linkErr != nil {
		if _, err := s.file.Seek(0, io.SeekStart); err != nil {
			return mail.AttachmentEvidence{}, fmt.Errorf("rewind attachment stage: %w", err)
		}
		proof, err := writeVerifiedExclusiveFileWithEvidence(s.ctx, s.path, s.file, expected.size, expected.digest)
		if err != nil {
			return mail.AttachmentEvidence{}, err
		}
		return mail.AttachmentEvidence{Path: s.path, Size: proof.size, SHA256: hex.EncodeToString(proof.digest[:]), Identity: proof.identity}, nil
	}
	// A failure after the link withdraws the published name while it is still
	// this stage's file, so no failed save leaves an output behind.
	withdraw := func(err error) (mail.AttachmentEvidence, error) {
		if removeErr := removeOwnedAttachmentOutput(s.root, name, s.identity); removeErr != nil {
			return mail.AttachmentEvidence{}, errors.Join(err, removeErr)
		}
		return mail.AttachmentEvidence{}, err
	}
	if err := removeOwnedAttachmentOutput(s.root, s.stageName, s.identity); err != nil {
		return withdraw(err)
	}
	published, err := s.root.Lstat(name)
	if err != nil {
		return withdraw(fmt.Errorf("inspect published attachment output: %w", err))
	}
	if !published.Mode().IsRegular() || !os.SameFile(s.identity, published) {
		return mail.AttachmentEvidence{}, operationError("store_changed", "attachment output changed while publishing")
	}
	identity, err := s.file.Stat()
	if err != nil {
		return withdraw(fmt.Errorf("inspect published attachment output: %w", err))
	}
	return mail.AttachmentEvidence{Path: s.path, Size: s.size, SHA256: hex.EncodeToString(expected.digest[:]), Identity: identity}, nil
}

// close removes the stage name if it still names the stage file and releases
// the stage; the published name keeps its own link to the file.
func (s *attachmentStage) close() error {
	var err error
	if s.file != nil {
		if closeErr := s.file.Close(); closeErr != nil {
			err = fmt.Errorf("close attachment stage: %w", closeErr)
		}
		err = errors.Join(err, removeOwnedAttachmentOutput(s.root, s.stageName, s.identity))
	}
	if s.root != nil {
		if closeErr := s.root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close attachment output directory: %w", closeErr))
		}
	}
	return err
}
