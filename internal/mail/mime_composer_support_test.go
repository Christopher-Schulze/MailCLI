package mail

import (
	"context"
	"errors"
)

// BuildMessage is the compatibility byte-returning adapter for the verified
// spool composer. It materializes the final message because its legacy API
// returns []byte; production send paths must use ComposeMessageSpool instead.
// messageID is used verbatim as the Message-ID header. BCC recipients are
// deliberately omitted from the output. Reply and forward drafts carry
// In-Reply-To and References threading headers when source threading is
// available. Subject prefixes (Re:/Fwd:) are applied at draft creation and
// are never added here.
func BuildMessage(draft Draft, messageID string) (payload []byte, resultErr error) {
	if messageID == "" {
		return nil, &ComposerError{Message: "message id is required"}
	}
	message, err := composeDraftSpool(context.Background(), draft, messageID, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := message.Remove(); err != nil {
			resultErr = errors.Join(resultErr, &ComposerError{Message: "remove message spool", Err: err})
		}
	}()
	return readComposedMessage(message)
}

func ComposeMessageSpool(draft Draft, messageID string) (*ComposedMessage, error) {
	return ComposeMessageSpoolContext(context.Background(), draft, messageID)
}

// threadReferences returns the canonical References chain for valid inputs.
func threadReferences(references, sourceMessageID string) string {
	canonical, err := canonicalThreadReferences(references, sourceMessageID)
	if err != nil {
		return ""
	}
	return canonical
}
