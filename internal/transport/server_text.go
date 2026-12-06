package transport

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxServerTextBytes bounds server-originated text that MailCLI repeats in
// error messages and rejection evidence.
const MaxServerTextBytes = 512

// BoundedServerText drops control characters and cuts the text at a UTF-8
// boundary so it holds at most MaxServerTextBytes bytes.
func BoundedServerText(text string) string {
	var bounded strings.Builder
	bounded.Grow(min(len(text), MaxServerTextBytes))
	for _, r := range text {
		if unicode.IsControl(r) {
			continue
		}
		if bounded.Len()+utf8.RuneLen(r) > MaxServerTextBytes {
			break
		}
		bounded.WriteRune(r)
	}
	return bounded.String()
}

// BoundedServerLines joins a multiline server reply with spaces before
// bounding it, so line breaks do not merge adjacent words.
func BoundedServerLines(text string) string {
	return BoundedServerText(strings.ReplaceAll(text, "\n", " "))
}

// SMTPReplyError carries a negative SMTP reply by its code. Final marks the
// reply to the end of DATA, whose retryability follows the reply class, never
// the reply text. Its message omits the server text, which the wrapping error
// already carries bounded.
type SMTPReplyError struct {
	ReplyCode int
	Final     bool
	Err       error
}

func (e *SMTPReplyError) Error() string { return fmt.Sprintf("SMTP reply %03d", e.ReplyCode) }

func (e *SMTPReplyError) Unwrap() error { return e.Err }

// TransientFinal reports a 4xx reply to the end of DATA.
func (e *SMTPReplyError) TransientFinal() bool {
	return e.Final && e.ReplyCode >= 400 && e.ReplyCode < 500
}
