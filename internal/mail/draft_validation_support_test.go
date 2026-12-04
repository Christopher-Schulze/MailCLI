package mail

import "context"

func prepareDraft(request CreateDraftRequest) (Draft, error) {
	return prepareDraftWithObserver(request, nil)
}

func prepareDraftWithObserver(request CreateDraftRequest, observer draftContentObserver) (Draft, error) {
	return prepareDraftWithAttachmentsObserver(request, nil, observer)
}

func prepareDraftWithAttachmentsObserver(
	request CreateDraftRequest,
	previous []DraftAttachment,
	observer draftContentObserver,
) (Draft, error) {
	return prepareDraftWithAttachmentsObserverContext(context.Background(), request, previous, observer)
}
