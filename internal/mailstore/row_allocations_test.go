package mailstore

import (
	"context"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

// storeRowReference is a list row as the Envelope Index returns it.
var storeRowReference = messageRecord{
	RowID: 424242, StoreMessageID: 1001, StoreGlobalID: 2001, StoreMailboxID: 5,
	RemoteID: 777, RemoteMailboxID: 9, Subject: "Quarterly report for the project team",
}

func TestMessageReferenceEncodingAllocations(t *testing.T) {
	path := []string{"Projects", "2026", "Inbox"}
	want, err := encodeMessageReference(storeRowReference, testAccountID, path, testAccountID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := mailref.DecodeMessage(want)
	if err != nil || decoded.LibraryID != "424242" || decoded.ExpectedIMAPUID != 777 || decoded.ExpectedStoreUUID != testAccountID {
		t.Fatalf("round trip = %+v, %v", decoded, err)
	}
	allocations := testing.AllocsPerRun(200, func() {
		if got, err := encodeMessageReference(storeRowReference, testAccountID, path, testAccountID); err != nil || got != want {
			t.Fatalf("encoding changed: %q, %v", got, err)
		}
	})
	if allocations > 2 {
		t.Fatalf("encodeMessageReference allocates %.0f times per reference, want at most 2", allocations)
	}
}

func TestFormatSenderFormatsOnce(t *testing.T) {
	for _, test := range []struct {
		name, address, want string
		allocations         float64
	}{
		{"", "alice@example.com", "alice@example.com", 0},
		{"Alice Example", "alice@example.com", `"Alice Example" <alice@example.com>`, 2},
		{`Jörg "JJ" Müller`, "jj@example.com", `"Jörg \"JJ\" Müller" <jj@example.com>`, 2},
		{"Bad\x01Name", "bad@example.com", `=?utf-8?q?Bad=01Name?= <bad@example.com>`, -1},
	} {
		if got := formatSender(test.name, test.address); got != test.want {
			t.Fatalf("formatSender(%q) = %q, want %q", test.name, got, test.want)
		}
		if test.allocations < 0 {
			continue
		}
		if allocations := testing.AllocsPerRun(200, func() { formatSender(test.name, test.address) }); allocations > test.allocations {
			t.Errorf("formatSender(%q) allocates %.0f times, want at most %.0f", test.name, allocations, test.allocations)
		}
	}
}

// BenchmarkListMessagesGenerated100 measures a 100-row list page over the
// generated fixture, where every row encodes a reference and a sender.
func BenchmarkListMessagesGenerated100(b *testing.B) {
	fixture := newGeneratedStoreFixture(b)
	store := openGeneratedStoreFixture(b, fixture)
	b.Cleanup(func() {
		if err := store.Close(); err != nil {
			b.Errorf("close generated benchmark store: %v", err)
		}
	})
	ctx := context.Background()
	request := mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 100}
	b.ReportAllocs()
	for b.Loop() {
		page, err := store.ListMessages(ctx, request)
		if err != nil || len(page.Messages) != 100 {
			b.Fatalf("list generated 100-message page: count=%d error=%v", len(page.Messages), err)
		}
	}
}

func BenchmarkMessageReferenceEncoding(b *testing.B) {
	path := []string{"Projects", "2026", "Inbox"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := encodeMessageReference(storeRowReference, testAccountID, path, testAccountID); err != nil {
			b.Fatal(err)
		}
	}
}
