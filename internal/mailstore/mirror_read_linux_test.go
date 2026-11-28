//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func TestLinuxMirrorReadReferencesAndPagination(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	date := int64(100)
	commit := func(headers ...LinuxMirrorHeader) {
		t.Helper()
		if err := store.CommitInventory(t.Context(), box, headers, nil); err != nil {
			t.Fatal(err)
		}
	}
	commit(readFixtureHeader(1, &date, "one", ""), readFixtureHeader(2, &date, "two", ""),
		readFixtureHeader(3, nil, "three", ""), readFixtureHeader(4, nil, "four", ""))
	ctx := mail.WithOfflineRead(t.Context())
	request := mail.ListMessagesRequest{Limit: 2}
	first, err := reader.ListMessages(ctx, request)
	if err != nil || !reflect.DeepEqual(readFixtureUIDs(t, first.Messages), []uint32{2, 1}) || first.NextCursor == "" {
		t.Fatalf("incorrect equal-date page: %+v, %v", first, err)
	}
	commit(readFixtureHeader(5, &date, "newer", ""), readFixtureHeader(6, nil, "older", ""))
	request.Cursor = first.NextCursor
	second, err := reader.ListMessages(ctx, request)
	if err != nil || !reflect.DeepEqual(readFixtureUIDs(t, second.Messages), []uint32{6, 4}) || second.NextCursor == "" {
		t.Fatalf("null-date continuation misplaced inserted rows: %+v, %v", second, err)
	}
	request.Cursor = second.NextCursor
	third, err := reader.ListMessages(ctx, request)
	if err != nil || !reflect.DeepEqual(readFixtureUIDs(t, third.Messages), []uint32{3}) || third.NextCursor != "" {
		t.Fatalf("final page lost a null date: %+v, %v", third, err)
	}
	request.Cursor = ""
	request.Limit = 200
	page, err := reader.ListMessages(ctx, request)
	if err != nil || !reflect.DeepEqual(readFixtureUIDs(t, page.Messages), []uint32{5, 2, 1, 6, 4, 3}) {
		t.Fatalf("complete current listing changed identity order: %+v, %v", page, err)
	}
	value := first.Messages[0].Ref
	reference, err := mailref.DecodeMessage(value)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*mailref.Message)
	}{
		{"other account", func(ref *mailref.Message) { ref.AccountID = mirrorFixtureAccountB }},
		{"other store", func(ref *mailref.Message) { ref.ExpectedStoreUUID = mirrorFixtureAccountB }},
		{"other epoch", func(ref *mailref.Message) {
			ref.LibraryID = mailref.LinuxReferenceLibraryPrefix + mirrorFixtureAccountA
		}},
		{"other folder", func(ref *mailref.Message) { ref.MailboxPath = []string{"Archive"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			rebound := reference
			test.change(&rebound)
			foreign, err := mailref.EncodeMessage(rebound)
			if err != nil {
				t.Fatal(err)
			}
			_, err = reader.GetMessage(ctx, foreign)
			requireMirrorReadCode(t, err, "stale_reference")
		})
	}
	_, err = reader.GetMessage(ctx, "msg_%%not-a-token")
	requireMirrorReadCode(t, err, "invalid_reference")
	if _, err := store.database.ExecContext(ctx, `UPDATE mirror_memberships SET present = 0 WHERE account_id = ? AND mailbox_id = ? AND uid = 2`, box.AccountID, box.ID); err != nil {
		t.Fatal(err)
	}
	_, err = reader.GetMessage(ctx, value)
	requireMirrorReadCode(t, err, "stale_reference")
	olderRef := first.Messages[1].Ref
	box.UIDValidity++
	box, err = store.ObserveMailbox(ctx, box)
	if err != nil {
		t.Fatal(err)
	}
	commit(readFixtureHeader(1, &date, "UID recycled", ""))
	_, err = reader.MessageState(t.Context(), olderRef)
	requireMirrorReadCode(t, err, "stale_reference")
	_, err = reader.ListMessages(ctx, mail.ListMessagesRequest{Limit: 2, Cursor: first.NextCursor})
	requireMirrorReadCode(t, err, "invalid_cursor")
}

func TestLinuxMirrorThreadAndDraftEvidence(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	drafts := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 40)
	date := int64(100)
	witnesses := []LinuxMirrorHeader{
		readFixtureHeader(1, &date, "parent", ""), readFixtureHeader(2, &date, "reply", "parent"),
		readFixtureHeader(3, &date, "duplicate", ""), readFixtureHeader(4, &date, "duplicate", "parent"),
		readFixtureHeader(5, &date, "unresolved", "duplicate"), readFixtureHeader(6, &date, "lost-a", "missing"),
		readFixtureHeader(7, &date, "lost-b", "missing"), readFixtureHeader(8, &date, "cycle-a", "cycle-b"),
		readFixtureHeader(9, &date, "cycle-b", "cycle-a"), readFixtureHeader(10, &date, "", "parent"),
	}
	if err := store.CommitInventory(t.Context(), box, witnesses, nil); err != nil {
		t.Fatal(err)
	}
	ctx := mail.WithOfflineRead(t.Context())
	page, err := reader.ListMessages(ctx, mail.ListMessagesRequest{Limit: 200})
	if err != nil || len(page.Messages) != len(witnesses) {
		t.Fatalf("failed to load thread witnesses: %+v, %v", page, err)
	}
	for _, row := range page.Messages {
		uid := readFixtureUIDs(t, []mail.MessageSummary{row})[0]
		result, err := reader.MessageThread(ctx, mail.MessageThreadRequest{Ref: row.Ref, Limit: 20})
		want := []uint32{uid}
		if uid == 1 || uid == 2 {
			want = []uint32{1, 2}
		}
		if err != nil || !reflect.DeepEqual(readFixtureUIDs(t, result.Messages), want) {
			t.Fatalf("UID %d acquired unrelated thread members: %+v, %v", uid, result, err)
		}
	}

	header := readFixtureHeader(1, &date, "stored-draft", "")
	header.Headers = []byte("From: sender@example.invalid\r\nTo: recipient@example.invalid\r\nSubject: Reviewed \r\n" +
		"Message-ID: <stored-draft@example.invalid>\r\nContent-Type: text/html; charset=utf-8\r\n\r\n")
	raw := string(header.Headers) + "<html><body><p>Text in HTML</p><script>ignoreMe()</script></body></html>\r\n"
	if err := store.CommitInventory(ctx, drafts, []LinuxMirrorHeader{header}, nil); err != nil {
		t.Fatal(err)
	}
	key := mirrorFixtureKey(drafts, 1)
	if _, err := store.CommitSource(ctx, key, drafts.Revision, strings.NewReader(raw), int64(len(raw)), 0); err != nil {
		t.Fatal(err)
	}
	draftList, err := reader.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: "drafts", Limit: 20})
	if err != nil || len(draftList.Messages) != 1 {
		t.Fatalf("draft role override did not resolve: %+v, %v", draftList, err)
	}
	draftRef := draftList.Messages[0].Ref
	opened, err := reader.OpenDraft(ctx, draftRef)
	if err != nil || !opened.ContentComplete || strings.TrimSpace(opened.Content) != "Text in HTML" {
		t.Fatalf("draft MIME did not render the safe HTML body: %+v, %v", opened, err)
	}
	_, err = reader.OpenDraft(ctx, page.Messages[0].Ref)
	requireMirrorReadCode(t, err, "invalid_reference")
	adopted, err := mail.NewServiceWithReads(reader).AdoptStoreDraft(ctx, draftRef)
	if err != nil || len(adopted.To) != 1 || adopted.To[0].Address != "recipient@example.invalid" || strings.TrimSpace(adopted.Body) != "Text in HTML" {
		t.Fatalf("draft adoption lost its local role or source evidence: %+v, %v", adopted, err)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(paths.Data, "drafts", adopted.Ref+".json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("adopted draft is absent from private XDG data: %v", err)
	}
}

func seedLinuxReadStore(t *testing.T) (*LinuxMirror, *LinuxReadGateway, accounts.Account) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := accounts.NewStore(paths).Upsert(t.Context(), accounts.Account{
		ID: mirrorFixtureAccountA, Enabled: true, DisplayName: "Fixture mailbox", PrimarySender: "reader@example.invalid",
		SenderAliases: []string{"reader@example.invalid"}, MailboxPolicy: accounts.MailboxPolicy{Roles: accounts.MailboxRoles{Drafts: "Private Drafts"}},
		IMAP: &accounts.Endpoint{Host: "imap.example.invalid", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "test-profile-credential"},
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenLinuxMirror(t.Context(), paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	reader := NewLinuxReadGateway(func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error) {
		t.Error("a stale or offline read attempted to resolve credentials")
		return transport.ImapConfig{}, errors.New("fixture unexpectedly reached credential resolution")
	})
	t.Cleanup(func() {
		if err := errors.Join(reader.Close(), store.Close()); err != nil {
			t.Error(err)
		}
	})
	catalog, err := buildMirrorCatalog([]transport.MailboxInfo{
		{WireName: "INBOX", Delimiter: "/", DisplayPath: []string{"INBOX"}},
		{WireName: "Private Drafts", Delimiter: "/", DisplayPath: []string{"Private Drafts"}},
	}, profile.MailboxPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.writeMirrorCatalog(t.Context(), profile, catalog, 100); err != nil {
		t.Fatal(err)
	}
	return store, reader, profile
}

func readFixtureHeader(uid uint32, date *int64, name, parent string) LinuxMirrorHeader {
	header := LinuxMirrorHeader{UID: uid, InternalDate: date}
	var fields strings.Builder
	fmt.Fprintf(&fields, "Subject: Message %d\r\n", uid)
	if name != "" {
		header.MessageID = "<" + name + "@example.invalid>"
		fmt.Fprintf(&fields, "Message-ID: %s\r\n", header.MessageID)
	}
	if parent != "" {
		fmt.Fprintf(&fields, "References: <%s@example.invalid>\r\n", parent)
	}
	fields.WriteString("\r\n")
	header.Headers = []byte(fields.String())
	return header
}

func readFixtureUIDs(t *testing.T, rows []mail.MessageSummary) []uint32 {
	t.Helper()
	uids := make([]uint32, 0, len(rows))
	for _, row := range rows {
		ref, err := mailref.DecodeMessage(row.Ref)
		if err != nil {
			t.Fatal(err)
		}
		uids = append(uids, ref.ExpectedIMAPUID)
	}
	return uids
}

func requireMirrorReadCode(t *testing.T, err error, expected string) {
	t.Helper()
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != expected {
		t.Fatalf("read returned %v, want %s", err, expected)
	}
}
