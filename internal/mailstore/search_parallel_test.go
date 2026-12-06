package mailstore

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"mailcli/internal/mail"
)

// Workers prepare candidates concurrently while byte reservations follow
// candidate order, so pages, cursors and coverage must not depend on
// scheduling. Runs proceed in parallel to vary the worker interleaving.
func TestParallelBodySearchIsDeterministic(t *testing.T) {
	t.Parallel()
	fixture := createSearchFixtureData(t, 60, false)
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	closeTestResource(t, store, "test store")
	queries := []mail.Query{
		{MailboxRef: fixture.inboxRef, Text: "needle", Limit: 7, MaxMessages: 1000},
		{MailboxRef: fixture.inboxRef, Text: "absentterm", Limit: 5, MaxMessages: 1000},
		// A byte budget below the candidate total stops the scan midway.
		{MailboxRef: fixture.inboxRef, Text: "absentterm", Limit: 5, MaxMessages: 1000, MaxBytes: fixture.sourceBytes / 3},
	}
	const runs = 100
	for _, query := range queries {
		prepared, err := mail.PrepareQuery(query)
		if err != nil {
			t.Fatalf("PrepareQuery(%+v) error = %v", query, err)
		}
		pages := make([]mail.SearchPage, runs)
		errs := make([]error, runs)
		var group sync.WaitGroup
		for run := range runs {
			group.Go(func() {
				pages[run], errs[run] = store.SearchMessages(context.Background(), prepared)
			})
		}
		group.Wait()
		for run := range runs {
			if errs[run] != nil {
				t.Fatalf("query %q budget %d run %d: SearchMessages() error = %v", query.Text, query.MaxBytes, run, errs[run])
			}
			if !reflect.DeepEqual(pages[run], pages[0]) {
				t.Fatalf("query %q budget %d run %d differs:\n got %+v\nwant %+v", query.Text, query.MaxBytes, run, pages[run], pages[0])
			}
		}
		if query.MaxBytes > 0 && (pages[0].Coverage.Complete || pages[0].NextCursor == "") {
			t.Fatalf("budget-limited search coverage = %+v, cursor %q; want an incomplete page with a cursor", pages[0].Coverage, pages[0].NextCursor)
		}
		if query.Text == "absentterm" && query.MaxBytes == 0 && pages[0].Coverage.ScannedMessages != fixture.messageCount {
			t.Fatalf("full scan covered %d messages, want %d", pages[0].Coverage.ScannedMessages, fixture.messageCount)
		}
	}
}

// Every pooled Envelope Index connection, not only the first, carries the
// SQL functions, the pragmas and the query-only state.
func TestEveryEnvelopeIndexConnectionIsConfigured(t *testing.T) {
	t.Parallel()
	store, _ := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	ctx := context.Background()
	connections := make([]*sql.Conn, 0, envelopeIndexConnections)
	defer func() {
		for _, connection := range connections {
			if err := connection.Close(); err != nil {
				t.Errorf("close pooled connection: %v", err)
			}
		}
	}()
	for range envelopeIndexConnections {
		connection, err := store.database.Conn(ctx)
		if err != nil {
			t.Fatalf("open pooled connection %d: %v", len(connections), err)
		}
		connections = append(connections, connection)
	}
	for index, connection := range connections {
		var folded, root string
		var queryOnly, trustedSchema, tempStore int
		row := connection.QueryRowContext(ctx, fmt.Sprintf(
			"SELECT %s('ÄBC'), %s('imap://"+testAccountID+"/INBOX'), "+
				"(SELECT query_only FROM pragma_query_only), "+
				"(SELECT trusted_schema FROM pragma_trusted_schema), "+
				"(SELECT temp_store FROM pragma_temp_store)",
			searchFoldSQLName, mailboxAccountRootSQLName,
		))
		if err := row.Scan(&folded, &root, &queryOnly, &trustedSchema, &tempStore); err != nil {
			t.Fatalf("connection %d: read configuration: %v", index, err)
		}
		if folded != "äbc" || root == "" || queryOnly != 1 || trustedSchema != 0 || tempStore != 2 {
			t.Fatalf("connection %d: fold %q, root %q, query_only %d, trusted_schema %d, temp_store %d",
				index, folded, root, queryOnly, trustedSchema, tempStore)
		}
	}
}
