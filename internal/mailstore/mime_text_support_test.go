package mailstore

import (
	"context"

	"mailcli/internal/mail"
)

// htmlToText renders incoming HTML through the production conversion used
// by message reads, with the largest output allowance.
func htmlToText(source []byte) string {
	text, err := mail.HTMLToPlainTextContext(context.Background(), source, 32<<20)
	if err != nil {
		return ""
	}
	return text
}
