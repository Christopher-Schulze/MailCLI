package mail

import "context"

func fingerprintAttachment(path string, maximumSize int64) (DraftAttachment, error) {
	return fingerprintAttachmentContext(context.Background(), path, maximumSize)
}

func verifyDraftAttachments(attachments []DraftAttachment) error {
	return verifyDraftAttachmentsContext(context.Background(), attachments)
}
