//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"testing"
	"time"

	"mailcli/internal/mail"
)

func TestLinuxListPageReadsOneSnapshot(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	observedAt := time.Now().Unix()
	box, err := store.ObserveMailbox(t.Context(), LinuxMirrorMailbox{
		AccountID: profile.ID, ServerName: "INBOX", Delimiter: "/", Roles: []string{"\\Archive", "\\All"},
		Selectable: true, UIDValidity: 71, ObservedAt: &observedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	date := int64(100)
	headers := []LinuxMirrorHeader{readFixtureHeader(1, &date, "one", ""), readFixtureHeader(2, &date, "two", ""),
		readFixtureHeader(3, &date, "three", "")}
	if err := store.CommitInventory(t.Context(), box, headers, &LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	ctx := mail.WithOfflineRead(t.Context())
	request := mail.ListMessagesRequest{MailboxRef: "INBOX", Limit: 10}
	changed := false
	// A sync commits a new UIDVALIDITY on another connection after the page
	// selected its mailboxes and before it reads the rows.
	reader.beforeListRows = func() {
		if changed {
			return
		}
		changed = true
		current, err := store.Mailbox(t.Context(), profile.ID, "INBOX")
		if err != nil {
			t.Error(err)
			return
		}
		current.UIDValidity = 72
		if _, err := store.ObserveMailbox(t.Context(), current); err != nil {
			t.Error(err)
		}
	}
	during, err := reader.ListMessages(ctx, request)
	if err != nil || !changed {
		t.Fatalf("list during the generation change: %v (change committed: %t)", err, changed)
	}
	coverage := during.LocalCoverage
	if len(during.Messages) != 3 || coverage == nil || coverage.ScopedInventories != 1 || coverage.CompleteInventories != 1 || coverage.State != "fresh" {
		t.Fatalf("page mixed snapshots: %d rows with coverage %+v; want the pre-change rows and coverage", len(during.Messages), coverage)
	}
	after, err := reader.ListMessages(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if coverage := after.LocalCoverage; len(after.Messages) != 0 || coverage == nil || coverage.CompleteInventories != 0 || coverage.State == "fresh" {
		t.Fatalf("page after the change = %d rows with coverage %+v; want no rows of the new, unobserved generation and incomplete coverage",
			len(after.Messages), coverage)
	}
}
