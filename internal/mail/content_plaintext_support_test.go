package mail

import (
	"bytes"
	"context"
	"io"

	"golang.org/x/net/html"
)

// HTMLToPlainText converts safe or incoming HTML to deterministic readable
// text. It preserves link destinations, code whitespace, list nesting and
// table cell boundaries while ignoring active or remotely loaded content.
func HTMLToPlainText(source []byte) string {
	text, err := htmlDraftText(bytes.NewReader(source))
	if err != nil {
		return ""
	}
	return text
}

func htmlDraftText(reader io.Reader) (string, error) {
	root, err := html.Parse(reader)
	if err != nil {
		return "", err
	}
	return renderDraftText(context.Background(), root, 0)
}
