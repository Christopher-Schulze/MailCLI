package mailstore

import (
	"context"
	"io"
)

func parseMIMEDocument(reader io.Reader, partial bool, hashAttachments bool, skipNonTextBodies bool) (mimeDocument, error) {
	return parseMIMEDocumentWithContext(
		context.Background(), reader, partial, hashAttachments, skipNonTextBodies,
	)
}

func parseMIMEDocumentWithLimits(
	ctx context.Context,
	reader io.Reader,
	partial bool,
	hashAttachments bool,
	skipNonTextBodies bool,
	limits mimeParseBudgetLimits,
) (mimeDocument, error) {
	return parseMIMEDocumentWithLimitsAndRetention(
		ctx, reader, partial, hashAttachments, skipNonTextBodies, limits, true, false,
	)
}
