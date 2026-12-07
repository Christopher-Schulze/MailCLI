package cli

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	"mailcli/internal/mail"
)

// BenchmarkFinalizeJSON measures output finalization of messages list
// envelopes of about 4 KiB, 256 KiB and 4 MiB, written by the real success
// encoder from generated message summaries.
func BenchmarkFinalizeJSON(b *testing.B) {
	for _, fixture := range []struct {
		name string
		size int
	}{
		{"4KiB", 4 << 10},
		{"256KiB", 256 << 10},
		{"4MiB", 4 << 20},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			payload := messagesListEnvelope(b, fixture.size)
			args := []string{"messages", "list", "--json"}
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				if code := FinalizeJSON(io.Discard, args, payload, 0, nil); code != 0 {
					b.Fatalf("FinalizeJSON() = %d, want 0", code)
				}
			}
		})
	}
}

// BenchmarkWriteMessagePageSuccess measures encoding a messages list page of
// about 1 MiB into its success envelope.
func BenchmarkWriteMessagePageSuccess(b *testing.B) {
	page := mail.MessagePage{Messages: make([]mail.MessageSummary, 2500), NextCursor: "cursor_0123456789abcdef"}
	for index := range page.Messages {
		page.Messages[index] = mail.MessageSummary{
			Ref: fmt.Sprintf("msg_%024x", index), MailboxRef: "mbx_00000000000000000000000a",
			MessageID: fmt.Sprintf("<message-%d@example.com>", index),
			Subject:   fmt.Sprintf("Quarterly planning notes and follow-up items, part %d", index),
			Sender:    "Example Sender <sender@example.com>", DateReceived: "2026-12-06T10:15:00Z",
			DateSent: "2026-12-06T10:14:30Z", Read: index%2 == 0, Size: int64(4096 + index),
			From: mail.Recipient{Name: "Example Sender", Address: "sender@example.com"}, ThreadingRequested: true,
		}
	}
	var output bytes.Buffer
	b.ReportAllocs()
	for b.Loop() {
		output.Reset()
		if code := writeSuccess(&output, "messages.list", responseData{Page: &page}); code != 0 {
			b.Fatalf("writeSuccess() = %d", code)
		}
	}
	b.SetBytes(int64(output.Len()))
}

// messagesListEnvelope encodes a messages list page that just reaches size
// bytes; the summaries carry realistic header-sized fields.
func messagesListEnvelope(b *testing.B, size int) []byte {
	b.Helper()
	encode := func(count int) []byte {
		page := mail.MessagePage{Messages: make([]mail.MessageSummary, count), NextCursor: "cursor_0123456789abcdef"}
		for index := range page.Messages {
			page.Messages[index] = mail.MessageSummary{
				Ref:          fmt.Sprintf("msg_%024x", index),
				MailboxRef:   "mbx_00000000000000000000000a",
				MessageID:    fmt.Sprintf("<message-%d@example.com>", index),
				Subject:      fmt.Sprintf("Quarterly planning notes and follow-up items, part %d", index),
				Sender:       "Example Sender <sender@example.com>",
				DateReceived: "2026-12-06T10:15:00Z",
				DateSent:     "2026-12-06T10:14:30Z",
				Read:         index%2 == 0,
				Size:         int64(4096 + index),
				InReplyTo:    []string{},
				References:   []string{},
				From:         mail.Recipient{Name: "Example Sender", Address: "sender@example.com"},
			}
		}
		var output bytes.Buffer
		if code := writeSuccess(&output, "messages.list", responseData{Page: &page}); code != 0 {
			b.Fatalf("writeSuccess() = %d", code)
		}
		return output.Bytes()
	}
	one := len(encode(1))
	perSummary := len(encode(2)) - one
	count := max(1, 1+(size-one)/perSummary)
	payload := encode(count)
	for len(payload) < size {
		count++
		payload = encode(count)
	}
	return payload
}
