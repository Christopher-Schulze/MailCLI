package mail

import "context"

func prepareDraftContent(format DraftBodyFormat, source string) (preparedDraftContent, error) {
	return prepareDraftContentWithObserver(context.Background(), format, source, nil)
}
