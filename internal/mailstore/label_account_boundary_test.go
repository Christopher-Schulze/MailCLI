package mailstore

import (
	"context"
	"path/filepath"
	"testing"

	"mailcli/internal/mail"
)

// A label row that attaches another account's message to a mailbox never
// projects that message, while a label within the same account still lists.
func TestLabelMembershipStaysInsideItsAccount(t *testing.T) {
	ctx := context.Background()
	fixture := createSearchFixtureData(t, 0, true)
	writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
	for _, statement := range []string{
		`INSERT INTO subjects(ROWID,subject) VALUES (40,'Foreign label')`,
		`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (201,1201,2201,1,40,1,400,400,3,0,0,0,0,100,9,0,400,0)`,
		`INSERT INTO labels(message_id,mailbox_id) VALUES (201,1)`,
	} {
		if _, err := writer.ExecContext(ctx, statement); err != nil {
			closeTestResourceNow(t, writer, "crossing label writer")
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	client := NewClient(ctx, nil, Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs}, mail.SendTransport{})
	closeTestResource(t, client, "crossing label client")
	if client.store == nil {
		t.Fatalf("store rejected: %v", client.storeErr)
	}
	page, err := client.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	subjects := map[string]bool{}
	for _, message := range page.Messages {
		subjects[message.Subject] = true
	}
	if subjects["Foreign label"] || !subjects["Quarterly Report"] || len(page.Messages) != 3 {
		t.Fatalf("inbox listing crossed the account boundary or lost a same-account label: %v", subjects)
	}
	prepared, err := mail.PrepareQuery(mail.Query{MailboxRef: fixture.inboxRef, Subject: "Foreign", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	search, err := client.SearchMessages(ctx, prepared)
	if err != nil || len(search.Messages) != 0 {
		t.Fatalf("inbox search projected a crossing label row: %+v, %v", search.Messages, err)
	}
}
