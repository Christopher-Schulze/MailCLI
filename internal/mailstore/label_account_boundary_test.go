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
	if client.loadStore() == nil {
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

// A label row from another account's archived message to this account's
// inbox and archive proves no membership in the point checks and stays out of
// the Unified Inbox; same-account labels still count.
func TestLabelPointChecksStayInsideTheAccount(t *testing.T) {
	ctx := context.Background()
	fixture := createSearchFixtureData(t, 0, true)
	writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
	for _, statement := range []string{
		`INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source) VALUES (5,'imap://` + secondaryCatalogAccountID + `/Archive',1,0,0,1)`,
		`INSERT INTO subjects(ROWID,subject) VALUES (41,'Foreign archived label')`,
		`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (202,1202,2202,1,41,1,500,500,5,0,0,0,0,100,10,0,500,0)`,
		`INSERT INTO labels(message_id,mailbox_id) VALUES (202,1),(202,2)`,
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
	if client.loadStore() == nil {
		t.Fatalf("store rejected: %v", client.storeErr)
	}
	for _, check := range []struct {
		libraryID string
		mailbox   int64
		want      bool
	}{{"202", 1, false}, {"202", 2, false}, {"101", 1, true}} {
		present, err := client.store.messageHasMembership(ctx, check.libraryID, check.mailbox)
		if err != nil || present != check.want {
			t.Errorf("messageHasMembership(%s, %d) = %t, %v; want %t", check.libraryID, check.mailbox, present, err, check.want)
		}
	}
	hasPhysical, hasLabels, err := client.store.mailboxMembership(ctx, 2)
	if err != nil || !hasPhysical || hasLabels {
		t.Errorf("archive membership = physical %t, labels %t, %v; want only physical", hasPhysical, hasLabels, err)
	}
	if _, hasLabels, err := client.store.mailboxMembership(ctx, 1); err != nil || !hasLabels {
		t.Fatalf("inbox same-account label membership = %t, %v; want true", hasLabels, err)
	}
	unified, err := client.ListMessages(ctx, mail.ListMessagesRequest{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range unified.Messages {
		if message.Subject == "Foreign archived label" {
			t.Errorf("Unified Inbox listed another account's archived message through a crossing label: %+v", message)
		}
	}
	if len(unified.Messages) != 3 {
		t.Fatalf("Unified Inbox = %d messages; want the 3 same-account inbox members", len(unified.Messages))
	}
}
