//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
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
	interrupted, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := reader.ListMessages(interrupted, request); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled first use did not exit before initializing the reader: %v", err)
	}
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
		readFixtureHeader(11, &date, "partial", "parent"),
	}
	witnesses[len(witnesses)-1].HeaderPartial = true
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
	adopted, err := mail.NewServiceWithReadTransport(reader, mail.SendTransport{}).AdoptStoreDraft(ctx, draftRef)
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

func TestLinuxMirrorThreadDeduplicatesProvenContentWithoutLosingMemberships(t *testing.T) {
	for _, proof := range []string{"verified SHA-256", "provider EMAILID"} {
		t.Run(proof, func(t *testing.T) {
			ctx := mail.WithOfflineRead(t.Context())
			store, reader, profile := seedLinuxReadStore(t)
			inbox := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
			archive := mirrorFixtureMailbox(t, store, profile.ID, "Private Drafts", 40)
			rootDate, replyDate := int64(100), int64(101)
			root := readFixtureHeader(1, &rootDate, "root", "")
			reply := readFixtureHeader(2, &replyDate, "reply", "root")
			if proof == "provider EMAILID" {
				root.ProviderObjectID = "shared-root-object"
			}
			duplicate := root
			duplicate.UID = 9
			if err := store.CommitInventory(ctx, inbox, []LinuxMirrorHeader{root, reply}, nil); err != nil {
				t.Fatal(err)
			}
			if err := store.CommitInventory(ctx, archive, []LinuxMirrorHeader{duplicate}, nil); err != nil {
				t.Fatal(err)
			}
			original := string(root.Headers) + "identical original body\r\n"
			if proof == "verified SHA-256" {
				commitThreadFixtureSource(t, store, inbox, root.UID, original)
				commitThreadFixtureSource(t, store, archive, duplicate.UID, original)
			}
			page, err := reader.ListMessages(ctx, mail.ListMessagesRequest{Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			var seed string
			for _, item := range page.Messages {
				if readFixtureUIDs(t, []mail.MessageSummary{item})[0] == reply.UID {
					seed = item.Ref
				}
			}
			thread, err := reader.MessageThread(ctx, mail.MessageThreadRequest{Ref: seed, Limit: 20})
			if err != nil || thread.ConversationID == 0 ||
				!reflect.DeepEqual(readFixtureUIDs(t, thread.Messages), []uint32{1, 9, 2}) {
				t.Fatalf("equivalent roots did not share all memberships: %+v, %v", thread, err)
			}
			assertPackagedMirrorThread(t, ctx, seed, thread)
			// The explicit retirement interval covers the old membership alone.
			if err := store.commitSyncWindow(ctx, inbox, nil, 1, 2,
				mirrorSyncProgress{coveredUIDNext: 3, historyDone: true}); err != nil {
				t.Fatal(err)
			}
			moved, err := reader.MessageThread(ctx, mail.MessageThreadRequest{Ref: seed, Limit: 20})
			if err != nil || moved.ConversationID != thread.ConversationID ||
				!reflect.DeepEqual(readFixtureUIDs(t, moved.Messages), []uint32{9, 2}) {
				t.Fatalf("root move changed conversation identity or surviving memberships: %+v, %v", moved, err)
			}
			assertPackagedMirrorThread(t, ctx, seed, moved)
			for _, item := range moved.Messages {
				if item.ConversationID != moved.ConversationID {
					t.Fatalf("member does not carry the stable conversation identity: %+v", item)
				}
			}
			commitThreadFixtureSource(t, store, archive, duplicate.UID, original)
			conflict := root
			conflict.UID = 3
			if err := store.CommitInventory(ctx, inbox, []LinuxMirrorHeader{conflict}, nil); err != nil {
				t.Fatal(err)
			}
			commitThreadFixtureSource(t, store, inbox, conflict.UID, string(conflict.Headers)+"different original body\r\n")
			ambiguous, err := reader.MessageThread(ctx, mail.MessageThreadRequest{Ref: seed, Limit: 20})
			if err != nil || ambiguous.ConversationID != 0 ||
				!reflect.DeepEqual(readFixtureUIDs(t, ambiguous.Messages), []uint32{2}) {
				t.Fatalf("contradictory immutable content was merged: %+v, %v", ambiguous, err)
			}
		})
	}
}

// Thread resolution runs one children query and one group query per tree
// level, however wide the level is: 64 messages in seven binary levels and 64
// messages in two star levels resolve completely.
func TestLinuxMirrorThreadResolutionQueriesPerLevel(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	date := int64(100)
	for offset, shape := range []struct {
		name    string
		parent  func(int) int
		queries int
	}{
		{"binary", func(node int) int { return (node - 1) / 2 }, 1 + 7 + 6},
		{"star", func(int) int { return 0 }, 1 + 2 + 1},
	} {
		headers := make([]LinuxMirrorHeader, 0, 64)
		for node := range 64 {
			parent := ""
			if node > 0 {
				parent = fmt.Sprintf("%s-%d", shape.name, shape.parent(node))
			}
			headers = append(headers, readFixtureHeader(uint32(100*offset+node+1), &date, fmt.Sprintf("%s-%d", shape.name, node), parent))
		}
		if err := store.CommitInventory(t.Context(), box, headers, nil); err != nil {
			t.Fatal(err)
		}
		transaction, err := store.database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		seed, _ := mail.ThreadIdentity(string(headers[0].Headers))
		root, members, queries, err := readMirrorThreadMembers(t.Context(), transaction, seed, mirrorFixtureKey(box, headers[0].UID))
		if err := errors.Join(err, transaction.Rollback()); err != nil {
			t.Fatal(err)
		}
		if root == nil || len(members) != 64 || queries != shape.queries {
			t.Fatalf("%s tree: root %v, %d members, %d queries (want 64, %d)", shape.name, root != nil, len(members), queries, shape.queries)
		}
	}
}

func TestLinuxMirrorThreadIndexesPreserveLegacyThreadsAndIsolateRestoreEpoch(t *testing.T) {
	ctx := mail.WithOfflineRead(t.Context())
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
	date := int64(100)
	headers := []LinuxMirrorHeader{readFixtureHeader(1, &date, "root", ""), readFixtureHeader(2, &date, "reply", "root")}
	for uid := uint32(3); uid <= 66; uid++ {
		headers = append(headers, readFixtureHeader(uid, nil, fmt.Sprintf("unrelated-%d", uid), "elsewhere"))
	}
	if err := store.CommitInventory(ctx, box, headers, nil); err != nil {
		t.Fatal(err)
	}
	readThread := func(gateway *LinuxReadGateway) mail.MessageThread {
		t.Helper()
		page, err := gateway.ListMessages(ctx, mail.ListMessagesRequest{Limit: 2})
		if err != nil || len(page.Messages) != 2 || !slices.Equal(readFixtureUIDs(t, page.Messages), []uint32{2, 1}) {
			t.Fatalf("incorrect fixture seed: %+v, %v", page, err)
		}
		thread, err := gateway.MessageThread(ctx, mail.MessageThreadRequest{Ref: page.Messages[0].Ref, Limit: 20})
		if err != nil || thread.ConversationID == 0 || !slices.Equal(readFixtureUIDs(t, thread.Messages), []uint32{1, 2}) {
			t.Fatalf("incorrect fixture thread: %+v, %v", thread, err)
		}
		return thread
	}
	before := readThread(reader)
	level := `["` + strings.Trim(headers[0].MessageID, "<>") + `"]`
	for _, probe := range []struct {
		query string
		index string
		key   string
	}{
		{mirrorThreadGroupLevel, "mirror_memberships_thread_identity", level},
		{mirrorThreadChildrenLevel, "mirror_memberships_thread_parent", level},
	} {
		rows, err := store.database.QueryContext(ctx, "EXPLAIN QUERY PLAN "+probe.query, profile.ID, probe.key)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(errors.Join(err, rows.Close()))
			}
			plan = append(plan, detail)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(plan, func(step string) bool {
			return strings.Contains(step, probe.index+" (account_id=? AND <expr>=?)")
		}) {
			t.Fatalf("thread seek %s did not use both indexed keys: %v", probe.index, plan)
		}
		t.Logf("%s used account and expression equality with %d unrelated rows outside the thread", probe.index, len(headers)-2)
	}
	// Reconstruct v6 without scoped revision triggers, the v8 account column,
	// the v9 deferred cursor columns, the v10 access path indexes or the v12
	// search columns.
	dropMirrorSearchColumns(t, store.database)
	var triggerSQL string
	if err := store.database.QueryRowContext(ctx, `SELECT group_concat('DROP TRIGGER ' || name, ';') FROM sqlite_schema WHERE type='trigger' AND name GLOB 'mirror_*_page_*'`).Scan(&triggerSQL); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.ExecContext(ctx, triggerSQL+`; ALTER TABLE mirror_accounts DROP COLUMN search_revision;
ALTER TABLE mirror_sync_progress DROP COLUMN deferred_after_octets;
ALTER TABLE mirror_sync_progress DROP COLUMN deferred_after_uid`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.ExecContext(ctx, `DROP INDEX mirror_memberships_thread_identity;
DROP INDEX mirror_memberships_thread_parent;
DROP INDEX mirror_memberships_raw_queue;
DROP INDEX mirror_memberships_deferred_queue;
DROP INDEX mirror_sources_verified_length;
CREATE INDEX mirror_memberships_current_source
    ON mirror_memberships(account_id, mailbox_id, uid_validity, uid DESC)
    WHERE present = 1 AND raw_state IN ('missing', 'deferred', 'unavailable');
PRAGMA user_version = 6`); err != nil {
		t.Fatal(err)
	}
	legacy := readThread(reader)
	if !reflect.DeepEqual(before, legacy) {
		t.Fatalf("legacy online state changed during offline thread lookup: before %+v, legacy %+v", before, legacy)
	}
	assertPackagedMirrorThread(t, ctx, legacy.Ref, legacy)
	var schemaVersion int
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); err != nil || schemaVersion != 6 {
		t.Fatalf("offline thread lookup changed the legacy schema: %d, %v", schemaVersion, err)
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenLinuxMirror(ctx, paths, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrated.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); err != nil || schemaVersion != mirrorSchemaVersion {
		t.Fatalf("writable open did not migrate the legacy mirror: %d, %v", schemaVersion, err)
	}
	if actual := readThread(reader); !reflect.DeepEqual(before, actual) {
		t.Fatalf("migration changed thread membership or identity: %+v", actual)
	}
	storeID, err := paths.ReadStoreID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.Data, "restore.pending"), []byte(storeID+"\n"+epoch+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	restoredReader := NewLinuxReadGateway(nil)
	t.Cleanup(func() {
		if err := restoredReader.Close(); err != nil {
			t.Error(err)
		}
	})
	restored := readThread(restoredReader)
	if restored.ConversationID == before.ConversationID || restored.Ref == before.Ref {
		t.Fatalf("restore reused thread identity or original reference: %+v", restored)
	}
	_, err = restoredReader.MessageThread(ctx, mail.MessageThreadRequest{Ref: before.Ref, Limit: 20})
	requireMirrorReadCode(t, err, "stale_reference")
	assertPackagedMirrorThread(t, ctx, restored.Ref, restored)
}

func assertPackagedMirrorThread(t *testing.T, ctx context.Context, seed string, expected mail.MessageThread) {
	t.Helper()
	binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY")
	if binary == "" {
		return
	}
	out, err := exec.CommandContext(ctx, binary, "messages", "thread", "--ref", seed, "--offline", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("packaged thread failed: %s, %v", out, err)
	}
	var response struct {
		OK   bool `json:"ok"`
		Data struct {
			Thread mail.MessageThread `json:"thread"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &response); err != nil || !response.OK ||
		response.Data.Thread.ConversationID != expected.ConversationID ||
		!slices.EqualFunc(response.Data.Thread.Messages, expected.Messages, func(left, right mail.MessageSummary) bool {
			return left.Ref == right.Ref && left.MessageID == right.MessageID && left.ConversationID == right.ConversationID
		}) {
		t.Fatalf("packaged thread differed from the native store view: %s, %v", out, err)
	}
}

func commitThreadFixtureSource(t *testing.T, store *LinuxMirror, mailbox LinuxMirrorMailbox, uid uint32, original string) {
	t.Helper()
	key := mirrorFixtureKey(mailbox, uid)
	digest, err := store.CommitSource(t.Context(), key, mailbox.Revision, strings.NewReader(original), int64(len(original)), 0)
	if err != nil || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(original))) {
		t.Fatalf("fixture source digest %s: %v", digest, err)
	}
	read, err := store.RawSource(t.Context(), key)
	if err != nil || string(read) != original {
		t.Fatalf("fixture source bytes differed: %v", err)
	}
}

func seedLinuxReadStore(t testing.TB) (*LinuxMirror, *LinuxReadGateway, accounts.Account) {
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
	profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: mirrorFixtureAccountA, Enabled: true, DisplayName: "Fixture mailbox", PrimarySender: "reader@example.invalid",
		SenderAliases: []string{"reader@example.invalid"}, MailboxPolicy: accounts.MailboxPolicy{Roles: accounts.MailboxRoles{Drafts: "Private Drafts"}},
		IMAP: &accounts.Endpoint{Host: "imap.example.invalid", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "test-profile-credential"},
	}, 0, nil)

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

// A cancellation while the read gateway opens surfaces as the cancellation,
// not as an account or store failure.
func TestLinuxReadGatewayOpenReportsCancellation(t *testing.T) {
	_, reader, _ := seedLinuxReadStore(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err := reader.open(canceled)
	var storeFailure *Error
	if !errors.Is(err, context.Canceled) || errors.As(err, &storeFailure) {
		t.Fatalf("canceled open = %v, want the bare cancellation", err)
	}
}
