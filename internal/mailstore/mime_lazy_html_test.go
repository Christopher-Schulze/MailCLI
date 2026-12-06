package mailstore

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func lazyHTMLMessage(contentType string, parts ...string) string {
	var source strings.Builder
	source.WriteString("Content-Type: " + contentType + "; boundary=b\r\n\r\n")
	for _, part := range parts {
		source.WriteString("--b\r\n" + part + "\r\n")
	}
	source.WriteString("--b--\r\n")
	return source.String()
}

func TestHTMLAlternativeConvertsOnlyWhenSelected(t *testing.T) {
	plain := "Content-Type: text/plain\r\n\r\nPlain body"
	blankPlain := "Content-Type: text/plain\r\n\r\n   "
	html := "Content-Type: text/html\r\n\r\n<p>HTML <b>body</b></p>"
	related := "Content-Type: multipart/related; boundary=r\r\n\r\n--r\r\n" + html + "\r\n--r--"
	for _, test := range []struct {
		name        string
		source      string
		content     string
		conversions int
	}{
		{"plain and HTML alternatives", lazyHTMLMessage("multipart/alternative", plain, html), "Plain body", 0},
		{"HTML before plain", lazyHTMLMessage("multipart/alternative", html, plain), "Plain body", 0},
		{"HTML alternative only", lazyHTMLMessage("multipart/alternative", html), "HTML body", 1},
		{"blank plain alternative", lazyHTMLMessage("multipart/alternative", blankPlain, html), "HTML body", 1},
		{"related HTML alternative", lazyHTMLMessage("multipart/alternative", plain, related), "Plain body", 1},
		{"mixed parts", lazyHTMLMessage("multipart/mixed", plain, html), "Plain body\n\nHTML body", 1},
		{"single HTML part", "Content-Type: text/html\r\n\r\n<p>HTML <b>body</b></p>", "HTML body", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, err := parseMIMEDocumentWithContext(context.Background(), strings.NewReader(test.source), false, false, false)
			if err != nil || !document.Complete || document.Content != test.content || document.htmlConversions != test.conversions {
				t.Fatalf("content=%q complete=%v conversions=%d error=%v; want %q with %d conversions",
					document.Content, document.Complete, document.htmlConversions, err, test.content, test.conversions)
			}
		})
	}
}

func BenchmarkParseLargeHTMLAlternative(b *testing.B) {
	html := "Content-Type: text/html\r\n\r\n<html><body>" + strings.Repeat("<p>Paragraph <b>bold</b> <a href=\"https://example.com\">link</a></p>", 8192) + "</body></html>"
	raw := []byte(lazyHTMLMessage("multipart/alternative", "Content-Type: text/plain\r\n\r\nPlain body", html))
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		document, err := parseMIMEDocumentWithContext(context.Background(), bytes.NewReader(raw), false, false, false)
		if err != nil || document.Content != "Plain body" {
			b.Fatalf("content=%q error=%v", document.Content, err)
		}
	}
}
