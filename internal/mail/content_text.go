package mail

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func normalizeLineEndings(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.ReplaceAll(value, "\r", "\n")
}

func plainLinkTarget(node *html.Node) string {
	for _, attribute := range node.Attr {
		if !strings.EqualFold(attribute.Key, "href") {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(attribute.Val))
		if err == nil && parsed.IsAbs() && allowsLinkScheme(parsed.Scheme) {
			return strings.TrimSpace(attribute.Val)
		}
	}
	return ""
}

func normalizeLinkLabel(value []byte) string {
	var output strings.Builder
	pendingSpace := false
	for len(value) > 0 {
		character, size := utf8.DecodeRune(value)
		value = value[size:]
		if unicode.IsSpace(character) {
			pendingSpace = true
			continue
		}
		if pendingSpace && output.Len() > 0 {
			output.WriteByte(' ')
		}
		pendingSpace = false
		output.WriteRune(character)
	}
	return strings.TrimSpace(output.String())
}

func equalLinkTargets(left, right string, legacy bool) bool {
	if left == right {
		return true
	}
	if !strings.EqualFold(left, right) {
		return false
	}
	if legacy {
		return true
	}
	// Scheme and host can differ in case. Preserve case-sensitive URL data.
	first, firstErr := url.Parse(left)
	second, secondErr := url.Parse(right)
	return firstErr == nil && secondErr == nil && first.Scheme == second.Scheme &&
		strings.EqualFold(first.Host, second.Host) && first.User.String() == second.User.String() &&
		first.Opaque == second.Opaque && first.EscapedPath() == second.EscapedPath() &&
		first.RawQuery == second.RawQuery && first.EscapedFragment() == second.EscapedFragment()
}

func redundantLinkTarget(label, href string, legacy bool) bool {
	if equalLinkTargets(label, href, legacy) {
		return true
	}
	parsed, err := url.Parse(href)
	if err != nil || !strings.EqualFold(parsed.Scheme, "mailto") {
		return false
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	address := strings.TrimSpace(parsed.Opaque)
	if address == "" {
		address = strings.TrimSpace(parsed.Path)
	}
	return strings.EqualFold(label, address)
}

func containsLinkTarget(targets []string, target string, legacy bool) bool {
	for _, value := range targets {
		if equalLinkTargets(value, target, legacy) {
			return true
		}
	}
	return false
}

func dropsPlainTextSubtree(name string) bool {
	switch name {
	case "applet", "audio", "base", "button", "canvas", "embed", "form", "frame", "frameset", "head", "iframe", "input", "link", "math", "meta", "noscript", "object", "option", "script", "select", "source", "style", "svg", "template", "textarea", "track", "video":
		return true
	default:
		return false
	}
}

func isPlainTextBlock(name string) bool {
	switch name {
	case "address", "article", "aside", "blockquote", "caption", "dd", "details", "div", "dl", "dt", "figcaption", "figure", "footer", "form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "main", "nav", "p", "section", "summary", "title":
		return true
	default:
		return false
	}
}

func maxInt(left, right int) int {
	if left > right {
		return left
	}
	return right
}
