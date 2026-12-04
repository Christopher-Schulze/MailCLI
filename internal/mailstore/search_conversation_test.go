package mailstore

import (
	"context"
	"testing"

	"mailcli/internal/mail"
)

// Metadata search, text search and list report the same Envelope Index
// conversation for each message.
func TestSearchPathsCarryTheListConversationID(t *testing.T) {
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	listed, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{MailboxRef: inboxRef, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{}
	for _, message := range listed.Messages {
		want[message.Subject] = message.ConversationID
	}
	if want["Status Update"] != 2 || want["Quarterly Report"] != 1 {
		t.Fatalf("listed conversations = %v", want)
	}
	for name, query := range map[string]mail.Query{
		"metadata": {MailboxRef: inboxRef, Subject: "Status", Limit: 10},
		"text":     {MailboxRef: inboxRef, Text: "needle", Limit: 10},
	} {
		prepared, err := mail.PrepareQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		page, err := store.SearchMessages(context.Background(), prepared)
		if err != nil {
			t.Fatalf("%s search: %v", name, err)
		}
		found := false
		for _, message := range page.Messages {
			if message.Summary.Subject == "Status Update" {
				found = true
			}
			if got := message.Summary.ConversationID; got != want[message.Summary.Subject] {
				t.Errorf("%s search %q conversation = %d, list %d", name, message.Summary.Subject, got, want[message.Summary.Subject])
			}
		}
		if !found {
			t.Fatalf("%s search did not return the conversation fixture: %+v", name, page.Messages)
		}
	}
}
