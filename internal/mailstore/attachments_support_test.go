package mailstore

import (
	"context"
	"crypto/sha256"
	"io"
)

func (s *Store) copyExternalAttachment(ctx context.Context, selected externalAttachment, outputPath string) error {
	_, err := s.copyExternalAttachmentWithEvidence(ctx, selected, outputPath)
	return err
}

func extractMIMEAttachment(reader io.Reader, attachmentID string, outputPath string) error {
	_, err := extractMIMEAttachmentWithEvidence(context.Background(), reader, attachmentID, outputPath)
	return err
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
