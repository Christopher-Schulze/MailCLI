package mailstore

import (
	"context"
	"mailcli/internal/mail"
	"strings"
)

func messageFromRawFallback(ctx context.Context, base mail.Message, summary mail.MessageSummary, raw string) (mail.Message, error) {
	return messageFromRawReader(ctx, base, summary, strings.NewReader(raw))
}
