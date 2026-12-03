package mailstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"mailcli/internal/mail"
)

// duplicateAttachmentFixture gives the "Quarterly Report" message (row 101,
// catalog attachment 2) a second catalog row with the same attachment ID.
func duplicateAttachmentFixture(t *testing.T) (*Store, string, resolvedMessage, string) {
	t.Helper()
	fixture := createSearchFixtureData(t, 0, false)
	writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
	if _, err := writer.Exec(`INSERT INTO attachments(message,attachment_id,name) VALUES (101,'2','other.pdf')`); err != nil {
		closeTestResourceNow(t, writer, "duplicate attachment fixture")
		t.Fatal(err)
	}
	closeTestResourceNow(t, writer, "duplicate attachment fixture")
	store, err := Open(context.Background(), Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs})
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, store, "duplicate attachment store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Quarterly Report")
	resolved, err := store.resolveMessage(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	directory, err := store.attachmentDirectory(resolved, "2")
	if err != nil {
		t.Fatal(err)
	}
	return store, ref, resolved, directory
}

func TestDuplicatedAttachmentIDFailsBeforeAnyOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// external writes the Mail-materialized file; otherwise the message
		// carries the bytes as a complete MIME part.
		external bool
		save     func(*Store, string, string) error
	}{
		{name: "save external file", external: true, save: func(store *Store, ref, output string) error {
			return store.SaveAttachmentTo(context.Background(), ref, "2", output)
		}},
		{name: "save MIME extraction", save: func(store *Store, ref, output string) error {
			return store.SaveAttachmentTo(context.Background(), ref, "2", output)
		}},
		{name: "materialized fallback", external: true, save: func(store *Store, ref, output string) error {
			_, saved, err := store.saveMaterializedAttachmentWithEvidence(context.Background(), ref, "2", output)
			if saved {
				t.Error("materialized fallback reported a saved attachment")
			}
			return err
		}},
		{name: "detail", external: true, save: func(store *Store, ref, _ string) error {
			_, err := store.GetMessage(context.Background(), ref)
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, ref, resolved, directory := duplicateAttachmentFixture(t)
			if test.external {
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, "invoice.pdf"), []byte("first bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				writeCompleteInlineAttachmentMessage(t, store, resolved)
			}
			output := filepath.Join(t.TempDir(), "saved.pdf")
			if err := test.save(store, ref, output); errorCodeForTest(err) != "ambiguous_attachment" {
				t.Fatalf("error = %v, want ambiguous_attachment", err)
			}
			if _, err := os.Lstat(output); !os.IsNotExist(err) {
				t.Fatalf("output path exists after an ambiguous attachment: %v", err)
			}
		})
	}
}
