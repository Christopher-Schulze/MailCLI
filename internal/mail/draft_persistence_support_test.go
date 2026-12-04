package mail

import "context"

func writeDraftFile(root string, draft Draft, storage ...*draftStorage) error {
	return writeDraftFileContext(context.Background(), root, draft, storage...)
}
