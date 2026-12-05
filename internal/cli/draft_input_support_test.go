package cli

import (
	"context"
	"fmt"
	"io"
	mailmodel "mailcli/internal/mail"
)

func (options *draftInputFlags) read(ctx context.Context) (mailmodel.DraftInput, error) {
	return options.readMode(ctx, true)
}

func decodeDraftInput(reader io.Reader) (mailmodel.DraftInput, error) {
	return decodeDraftInputMode(reader, true)
}

func decodeDraftInputMode(reader io.Reader, requireBody bool) (mailmodel.DraftInput, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, maximumDraftInputBytes+1))
	if err != nil {
		return mailmodel.DraftInput{}, fmt.Errorf("read draft input: %w", err)
	}
	return decodeDraftInputPayload(payload, requireBody)
}
