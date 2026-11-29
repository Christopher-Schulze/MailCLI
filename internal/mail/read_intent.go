package mail

import "context"

// ReadGateway supplies the account catalog and message reads used by the
// CLI and local draft derivations. Exporting bytes does not change mail state.
type ReadGateway interface {
	ListAccounts(ctx context.Context) ([]Account, error)
	ListMailboxes(ctx context.Context, request ListMailboxesRequest) ([]Mailbox, error)
	ListMessages(ctx context.Context, request ListMessagesRequest) (MessagePage, error)
	MessageThread(ctx context.Context, request MessageThreadRequest) (MessageThread, error)
	GetMessage(ctx context.Context, ref string) (Message, error)
	OpenDraft(ctx context.Context, ref string) (Message, error)
	GetRawSource(ctx context.Context, ref string) (string, error)
	SaveAttachmentTo(ctx context.Context, messageRef string, attachmentID string, outputPath string) error
	MessageState(ctx context.Context, ref string) (MessageState, error)
}

type offlineReadKey struct{}

func WithOfflineRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, offlineReadKey{}, true)
}

func OfflineRead(ctx context.Context) bool {
	return ctx.Value(offlineReadKey{}) == true
}

// MessageReadIntent selects the smallest message representation a caller
// needs. Full preserves the historical GetMessage behavior.
type MessageReadIntent string

const (
	MessageReadIntentFull        MessageReadIntent = "full"
	MessageReadIntentIndex       MessageReadIntent = "index"
	MessageReadIntentHeaders     MessageReadIntent = "headers"
	MessageReadIntentAttachments MessageReadIntent = "attachments"
	MessageReadIntentAdoption    MessageReadIntent = "draft_adoption"
)

// MessageReadGateway is an optional Gateway extension for callers that can
// consume a narrower read without changing legacy gateway implementations.
type MessageReadGateway interface {
	GetMessageWithIntent(context.Context, string, MessageReadIntent) (Message, error)
}

// GetMessageWithIntent reads only the requested message representation when
// the configured gateway supports it; otherwise it preserves the full read.
func (s *Service) GetMessageWithIntent(
	ctx context.Context,
	ref string,
	intent MessageReadIntent,
) (Message, error) {
	if ref == "" {
		return Message{}, validationError("message ref is required")
	}
	switch intent {
	case MessageReadIntentFull:
		return s.reads.GetMessage(ctx, ref)
	case MessageReadIntentIndex, MessageReadIntentHeaders, MessageReadIntentAttachments:
		reader, ok := s.reads.(MessageReadGateway)
		if ok {
			return reader.GetMessageWithIntent(ctx, ref, intent)
		}
		return s.reads.GetMessage(ctx, ref)
	default:
		return Message{}, validationError("message read intent is invalid")
	}
}

// OpenDraftWithIntent preserves draft-opening semantics while allowing the
// gateway to read only the representation required by a JSON projection.
func (s *Service) OpenDraftWithIntent(ctx context.Context, ref string, intent MessageReadIntent) (Message, error) {
	if ref == "" {
		return Message{}, validationError("draft message ref is required")
	}
	switch intent {
	case MessageReadIntentFull:
		return s.reads.OpenDraft(ctx, ref)
	case MessageReadIntentIndex, MessageReadIntentHeaders, MessageReadIntentAttachments, MessageReadIntentAdoption:
		if reader, ok := s.reads.(interface {
			OpenDraftWithIntent(context.Context, string, MessageReadIntent) (Message, error)
		}); ok {
			return reader.OpenDraftWithIntent(ctx, ref, intent)
		}
		return s.reads.OpenDraft(ctx, ref)
	default:
		return Message{}, validationError("message read intent is invalid")
	}
}
