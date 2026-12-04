//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
)

func upsertSendOnlyProfile(t *testing.T) {
	t.Helper()
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: "55555555-5555-4555-8555-555555555555", Enabled: true, DisplayName: "Send only",
		PrimarySender: "sender@example.invalid", SenderAliases: []string{"sender@example.invalid"},
		SMTP: &accounts.Endpoint{Host: "smtp.example.invalid", Port: 465, Username: "sender", TLSMode: accounts.TLSImplicit,
			AuthMethod: accounts.AuthPassword, CredentialID: "send-only-credential"},
	}, 0, nil); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxListCoverageIgnoresSendOnlyProfiles(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	upsertSendOnlyProfile(t)
	observedAt := time.Now().Unix()
	box, err := store.ObserveMailbox(t.Context(), LinuxMirrorMailbox{
		AccountID: profile.ID, ServerName: "INBOX", Delimiter: "/", Roles: []string{"\\Archive", "\\All"},
		Selectable: true, UIDValidity: 71, ObservedAt: &observedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	date := int64(100)
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{readFixtureHeader(1, &date, "one", "")},
		&LinuxMirrorInventory{Complete: true}); err != nil {
		t.Fatal(err)
	}
	page, err := reader.ListMessages(mail.WithOfflineRead(t.Context()), mail.ListMessagesRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if coverage := page.LocalCoverage; len(page.Messages) != 1 || coverage == nil || coverage.State != "fresh" ||
		coverage.ScopedInventories != 1 || coverage.CompleteInventories != 1 {
		t.Fatalf("mixed receiving and send-only setup = %d rows, coverage %+v; want fresh with one scoped inventory", len(page.Messages), coverage)
	}
}

func TestLinuxListGuidanceForOnlySendOnlyProfiles(t *testing.T) {
	_, reader, profile := seedLinuxReadStore(t)
	upsertSendOnlyProfile(t)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	profile.Enabled = false
	if _, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	page, err := reader.ListMessages(mail.WithOfflineRead(t.Context()), mail.ListMessagesRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if coverage := page.LocalCoverage; len(page.Messages) != 0 || coverage == nil || coverage.Reason != "no_enabled_receiving_account" ||
		coverage.SuggestedCommand != "mailcli accounts list --json" {
		t.Fatalf("send-only setup = %d rows, coverage %+v; want the receiving-account guidance", len(page.Messages), coverage)
	}
}
