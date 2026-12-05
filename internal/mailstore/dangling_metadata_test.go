package mailstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"mailcli/internal/mail"
)

// danglingMetadataFixture adds inbox rows (mailbox 1, conversation 2) to the
// search fixture. Subject 99 and sender 98 have no rows (dangling); a nil
// value stores SQL NULL (legitimately empty).
func danglingMetadataFixture(t *testing.T, rows ...[2]any) (*Store, searchFixtureData) {
	t.Helper()
	fixture := createSearchFixtureData(t, 0, false)
	writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
	for index, row := range rows {
		rowID, received := 110+index, 400-10*index
		if _, err := writer.Exec(
			`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color)
VALUES (?,?,?,?,?,2,?,?,1,0,1,0,0,100,2,0,?,0)`,
			rowID, 1000+rowID, 2000+rowID, row[1], row[0], received, received, received,
		); err != nil {
			closeTestResourceNow(t, writer, "dangling metadata fixture")
			t.Fatal(err)
		}
	}
	closeTestResourceNow(t, writer, "dangling metadata fixture")
	pathStore := &Store{versionRoot: filepath.Join(fixture.mailRoot, "V10"), storeUUID: testAccountID}
	location, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
	if err != nil {
		t.Fatal(err)
	}
	for index := range rows {
		base, err := pathStore.messageBasePath(location, int64(110+index))
		if err != nil {
			t.Fatal(err)
		}
		source := fmt.Sprintf("From: Alice <alice@example.com>\r\nMessage-ID: <%d@example.com>\r\n\r\nbody\r\n", 110+index)
		framed := append([]byte(fmt.Sprintf("%-10d\n", len(source))+source), validPlistTrailer()...)
		if err := os.WriteFile(base+".emlx", framed, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := Open(context.Background(), Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs})
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, store, "dangling metadata store")
	return store, fixture
}

// Row values are {subject, sender}.
var (
	danglingSubjectRow = [2]any{99, 1}
	danglingSenderRow  = [2]any{2, 98}
	nullSubjectRow     = [2]any{nil, 1}
	statusUpdateRow    = [2]any{2, 1}
)

func TestDanglingMetadataKeepsMessagesVisible(t *testing.T) {
	t.Parallel()
	store, fixture := danglingMetadataFixture(t, danglingSubjectRow, danglingSenderRow, nullSubjectRow)
	ctx := context.Background()
	// Inbox: 101 (labeled), 102, 103 and the three added rows.
	listed, err := store.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 20})
	if err != nil || len(listed.Messages) != 6 {
		t.Fatalf("list = %d messages, %v; want all 6 including dangling metadata", len(listed.Messages), err)
	}
	searched, err := store.SearchMessages(ctx, mustPrepareQuery(t, mail.Query{MailboxRef: fixture.inboxRef, Limit: 20}))
	if err != nil || len(searched.Messages) != 6 || !searched.Coverage.SourcesComplete || !searched.Coverage.Complete {
		t.Fatalf("unfiltered search = %d messages, coverage %+v, %v; want 6 complete", len(searched.Messages), searched.Coverage, err)
	}
	unknown := 0
	for _, message := range listed.Messages {
		if message.Subject != "" && message.Sender != "" {
			continue
		}
		unknown++
		read, err := store.GetMessage(ctx, message.Ref)
		if err != nil || read.Summary.Subject != message.Subject || read.Summary.Sender != message.Sender {
			t.Fatalf("get %s = %+v, %v", message.Ref, read.Summary, err)
		}
	}
	if unknown != 3 {
		t.Fatalf("rows with an empty or unknown subject or sender = %d, want 3", unknown)
	}
	var seed string
	for _, message := range listed.Messages {
		if message.Subject == "Status Update" && message.Sender != "" {
			seed = message.Ref
		}
	}
	thread, err := store.MessageThread(ctx, mail.MessageThreadRequest{Ref: seed, Limit: 20})
	if err != nil || len(thread.Messages) != 4 {
		t.Fatalf("thread = %d messages, %v; want conversation 2 with all 4 members", len(thread.Messages), err)
	}
}

func TestDanglingMetadataMakesFilteredSearchIncompleteOnEveryPage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		rows         [][2]any
		query        mail.Query
		wantMatches  int
		wantComplete bool
	}{
		{name: "dangling subject with subject filter", rows: [][2]any{danglingSubjectRow, statusUpdateRow, statusUpdateRow},
			query: mail.Query{Subject: "Status"}, wantMatches: 3},
		{name: "dangling sender with sender filter", rows: [][2]any{danglingSenderRow, statusUpdateRow, statusUpdateRow},
			query: mail.Query{Sender: "alice"}, wantMatches: 5},
		{name: "null subject stays decidable", rows: [][2]any{nullSubjectRow, statusUpdateRow, statusUpdateRow},
			query: mail.Query{Subject: "Status"}, wantMatches: 3, wantComplete: true},
		{name: "dangling sender is irrelevant for a subject filter", rows: [][2]any{danglingSenderRow, statusUpdateRow},
			query: mail.Query{Subject: "Status"}, wantMatches: 3, wantComplete: true},
		{name: "combined filter considers the sender kind", rows: [][2]any{danglingSenderRow, statusUpdateRow, statusUpdateRow},
			query: mail.Query{Subject: "Status", Sender: "alice"}, wantMatches: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, fixture := danglingMetadataFixture(t, test.rows...)
			query := test.query
			query.MailboxRef, query.Limit = fixture.inboxRef, 2
			matches, pages := 0, 0
			for {
				page, err := store.SearchMessages(context.Background(), mustPrepareQuery(t, query))
				if err != nil {
					t.Fatal(err)
				}
				pages++
				matches += len(page.Messages)
				for _, message := range page.Messages {
					if test.query.Subject != "" && message.Summary.Subject == "" || test.query.Sender != "" && message.Summary.Sender == "" {
						t.Fatalf("an unknown value matched the filter: %+v", message.Summary)
					}
				}
				if page.Coverage.SourcesComplete != test.wantComplete || page.Coverage.Complete != test.wantComplete {
					t.Fatalf("page %d coverage = %+v, want sources_complete and complete %t", pages, page.Coverage, test.wantComplete)
				}
				if page.NextCursor == "" {
					break
				}
				query.Cursor = page.NextCursor
			}
			if matches != test.wantMatches || pages < 2 {
				t.Fatalf("matches = %d over %d pages, want %d over at least 2", matches, pages, test.wantMatches)
			}
		})
	}
}

// An Envelope Index change between the page data and the dangling-metadata
// probe invalidates the page instead of combining two revisions.
func TestDanglingMetadataProbeRunsInsideTheRevisionBracket(t *testing.T) {
	t.Parallel()
	store, fixture := danglingMetadataFixture(t, danglingSubjectRow, statusUpdateRow)
	query := mustPrepareQuery(t, mail.Query{MailboxRef: fixture.inboxRef, Subject: "Status", Limit: 20})
	probes := 0
	store.searchProbeObserved = func() {
		probes++
		if probes == 1 {
			mutateSearchIndex(t, store, `UPDATE messages SET read = 0 WHERE ROWID = 111`)
		}
	}
	_, err := store.SearchMessages(context.Background(), query)
	var storeErr *Error
	if probes != 1 || !errors.As(err, &storeErr) || storeErr.Code != "search_index_changed" {
		t.Fatalf("search across a revision change after the probe = %v (probes %d); want search_index_changed", err, probes)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil || probes != 2 || page.Coverage.Complete || len(page.Messages) != 2 {
		t.Fatalf("retried search = %d messages, coverage %+v, probes %d, %v; want 2 incomplete", len(page.Messages), page.Coverage, probes, err)
	}
}
