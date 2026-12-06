package mailstore

import (
	"context"
	"reflect"
	"testing"

	"mailcli/internal/mail"
)

func TestEnrichmentOpensEachRowSourceOnce(t *testing.T) {
	store, inbox := newSearchFixture(t)
	ctx := context.Background()
	page, err := store.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: inbox, Limit: 25})
	if err != nil || len(page.Messages) < 2 {
		t.Fatalf("list fixture page: %d rows, %v", len(page.Messages), err)
	}
	refs := make([]string, len(page.Messages))
	for index, summary := range page.Messages {
		refs[index] = summary.Ref
	}
	client := &Client{store: store}
	threading, err := client.EnrichMessages(ctx, refs, mail.MessageEnrichmentRequest{Threading: true})
	if err != nil {
		t.Fatal(err)
	}
	excerpts, err := client.EnrichMessages(ctx, refs, mail.MessageEnrichmentRequest{Excerpt: true, ExcerptLength: 240})
	if err != nil {
		t.Fatal(err)
	}
	metrics := &readMetrics{}
	store.readMetrics = metrics
	combined, err := client.EnrichMessages(ctx, refs, mail.MessageEnrichmentRequest{Threading: true, Excerpt: true, ExcerptLength: 240})
	if err != nil {
		t.Fatal(err)
	}
	if opens := metrics.sourceOpens.Load(); opens != int64(len(refs)) {
		t.Fatalf("threading plus excerpt opened %d sources for %d rows, want one per row", opens, len(refs))
	}
	for index := range refs {
		want := excerpts[index]
		want.MessageID, want.From = threading[index].MessageID, threading[index].From
		want.InReplyTo, want.References = threading[index].InReplyTo, threading[index].References
		want.ThreadingComplete, want.ThreadingRequested = threading[index].ThreadingComplete, threading[index].ThreadingRequested
		if threading[index].EnrichmentError != "" {
			want.EnrichmentError = threading[index].EnrichmentError
		}
		if !reflect.DeepEqual(combined[index], want) {
			t.Fatalf("row %d combined = %+v\nwant %+v", index, combined[index], want)
		}
		if !combined[index].ThreadingRequested || combined[index].Excerpt == "" {
			t.Fatalf("row %d lacks threading or excerpt: %+v", index, combined[index])
		}
	}
}

func BenchmarkEnrichedPage25(b *testing.B) {
	store, inbox := newSearchFixture(b)
	ctx := context.Background()
	page, err := store.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: inbox, Limit: 25})
	if err != nil || len(page.Messages) == 0 {
		b.Fatalf("list fixture page: %d rows, %v", len(page.Messages), err)
	}
	refs := make([]string, len(page.Messages))
	for index, summary := range page.Messages {
		refs[index] = summary.Ref
	}
	client := &Client{store: store}
	request := mail.MessageEnrichmentRequest{Threading: true, Excerpt: true, ExcerptLength: 240}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := client.EnrichMessages(ctx, refs, request); err != nil {
			b.Fatal(err)
		}
	}
}

func TestMessageDetailOpensItsSourceOnce(t *testing.T) {
	store, inbox := newSearchFixture(t)
	ctx := context.Background()
	page, err := store.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: inbox, Limit: 3})
	if err != nil || len(page.Messages) == 0 {
		t.Fatalf("list fixture page: %d rows, %v", len(page.Messages), err)
	}
	ref := page.Messages[0].Ref
	headers, err := store.GetMessageWithIntent(ctx, ref, mail.MessageReadIntentHeaders)
	if err != nil {
		t.Fatal(err)
	}
	metrics := &readMetrics{}
	store.readMetrics = metrics
	detail, err := store.GetMessage(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if opens := metrics.sourceOpens.Load(); opens != 1 {
		t.Fatalf("messages get opened %d sources, want 1", opens)
	}
	raw, err := store.GetRawSource(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if read := metrics.sourceBytes.Load(); read != int64(len(raw)) {
		t.Fatalf("messages get read %d source bytes for a %d-byte source, want one pass", read, len(raw))
	}
	if detail.Headers != headers.Headers || detail.Content == "" || detail.Summary.MessageID != headers.Summary.MessageID {
		t.Fatalf("detail headers %q, content %q, message ID %q; want headers %q and message ID %q",
			detail.Headers, detail.Content, detail.Summary.MessageID, headers.Headers, headers.Summary.MessageID)
	}
}
