package mailstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

func TestSenderDisplayKeepsDecodedNames(t *testing.T) {
	for _, test := range []struct {
		name, address, want string
	}{
		{name: "🇮🇹 Dolci Lusso", address: "support@dolcilusso.de", want: `"🇮🇹 Dolci Lusso" <support@dolcilusso.de>`},
		{name: "Jörg Müller", address: "j@example.com", want: `"Jörg Müller" <j@example.com>`},
		{name: "Support", address: "support@openai.com", want: `"Support" <support@openai.com>`},
		{name: `Quote "Q" \ Back`, address: "q@example.com", want: `"Quote \"Q\" \\ Back" <q@example.com>`},
		// Control characters keep the net/mail RFC 2047 form.
		{name: "Jörg \x1b[2J", address: "c@example.com", want: (&stdmail.Address{Name: "Jörg \x1b[2J", Address: "c@example.com"}).String()},
		{address: "plain@example.com", want: "plain@example.com"},
	} {
		got := formatSender(test.name, test.address)
		if got != test.want {
			t.Fatalf("formatSender(%q, %q) = %q, want %q", test.name, test.address, got, test.want)
		}
		if test.name == "" {
			continue
		}
		if parsed, err := stdmail.ParseAddress(got); err != nil || parsed.Name != test.name || parsed.Address != test.address {
			t.Fatalf("formatSender(%q) = %q is not exact: %+v, %v", test.name, got, parsed, err)
		}
	}
	headers, err := sourceHeadersFromReader(strings.NewReader(
		"From: =?utf-8?q?J=C3=B6rg?= <j@example.com>\r\nReply-To: =?utf-8?q?J=C3=B6rg_M=C3=BCller?= <reply@example.com>\r\n\r\nbody"))
	if err != nil || headers.ReplyToText != `"Jörg Müller" <reply@example.com>` {
		t.Fatalf("Reply-To display = %q, error = %v", headers.ReplyToText, err)
	}
	// Reply derivation re-parses From, so it keeps its header-safe form.
	if headers.From != "=?utf-8?q?J=C3=B6rg?= <j@example.com>" {
		t.Fatalf("From changed: %q", headers.From)
	}
}

func TestStoreReadsNullableMessageIdentity(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	updateFixtureMessage(t, store, `UPDATE messages SET message_id = NULL WHERE ROWID = 102`)

	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	messageRef := messageRefWithSubject(t, page.Messages, "Status Update")
	decoded, err := mailref.DecodeMessage(messageRef)
	if err != nil {
		t.Fatalf("DecodeMessage() error = %v", err)
	}
	if decoded.ExpectedStoreMessageID != 0 {
		t.Fatalf("ExpectedStoreMessageID = %d, want 0", decoded.ExpectedStoreMessageID)
	}
	if _, err := store.GetMessage(context.Background(), messageRef); err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Status Update", Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	if _, err := store.SearchMessages(context.Background(), query); err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
}

func TestListMessagesWithoutMailboxLabelsUsesPhysicalMailboxMembership(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	updateFixtureMessage(t, store, `DELETE FROM labels WHERE mailbox_id = 1`)

	ctx := context.Background()
	first, err := store.ListMessages(ctx, mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 1,
	})
	if err != nil || len(first.Messages) != 1 || first.NextCursor == "" {
		t.Fatalf("ListMessages(first) = %+v, error = %v; want one message and a cursor", first, err)
	}
	if first.Messages[0].Subject != "Status Update" {
		t.Fatalf("ListMessages(first) subject = %q, want Status Update", first.Messages[0].Subject)
	}

	later, err := store.ListMessages(ctx, mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 1, Cursor: first.NextCursor,
	})
	if err != nil || len(later.Messages) != 1 || later.NextCursor != "" {
		t.Fatalf("ListMessages(later) = %+v, error = %v; want one final message", later, err)
	}
	if later.Messages[0].Subject != "Noise" {
		t.Fatalf("ListMessages(later) subject = %q, want Noise", later.Messages[0].Subject)
	}
}

func TestMailboxListQueryPlanIndexesAndOrdering(t *testing.T) {
	t.Parallel()
	store, _ := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	ctx := context.Background()

	labelRows, err := store.database.QueryContext(
		ctx, "EXPLAIN QUERY PLAN "+mailboxMessagesSQL(""), 1, 1, 26,
	)
	if err != nil {
		t.Fatalf("explain labeled mailbox list: %v", err)
	}
	var labelDetails []string
	for labelRows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := labelRows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			if closeErr := labelRows.Close(); closeErr != nil {
				t.Fatalf("scan labeled mailbox plan: %v; close: %v", err, closeErr)
			}
			t.Fatalf("scan labeled mailbox plan: %v", err)
		}
		labelDetails = append(labelDetails, detail)
	}
	if err := labelRows.Err(); err != nil {
		if closeErr := labelRows.Close(); closeErr != nil {
			t.Fatalf("iterate labeled mailbox plan: %v; close: %v", err, closeErr)
		}
		t.Fatalf("iterate labeled mailbox plan: %v", err)
	}
	if err := labelRows.Close(); err != nil {
		t.Fatalf("close labeled mailbox plan: %v", err)
	}
	labelPlan := strings.Join(labelDetails, "\n")
	if !strings.Contains(labelPlan, "messages_mailbox_date_received") ||
		!strings.Contains(labelPlan, "labels_mailbox") ||
		!strings.Contains(labelPlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("labeled mailbox plan lost indexed membership or its measured order sort: %s", labelPlan)
	}

	updateFixtureMessage(t, store, `DELETE FROM labels WHERE mailbox_id = 1`)
	physicalRows, err := store.database.QueryContext(
		ctx, "EXPLAIN QUERY PLAN "+physicalMailboxMessagesSQL(""), 1, 26,
	)
	if err != nil {
		t.Fatalf("explain physical mailbox list: %v", err)
	}
	var physicalDetails []string
	for physicalRows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := physicalRows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			if closeErr := physicalRows.Close(); closeErr != nil {
				t.Fatalf("scan physical mailbox plan: %v; close: %v", err, closeErr)
			}
			t.Fatalf("scan physical mailbox plan: %v", err)
		}
		physicalDetails = append(physicalDetails, detail)
	}
	if err := physicalRows.Err(); err != nil {
		if closeErr := physicalRows.Close(); closeErr != nil {
			t.Fatalf("iterate physical mailbox plan: %v; close: %v", err, closeErr)
		}
		t.Fatalf("iterate physical mailbox plan: %v", err)
	}
	if err := physicalRows.Close(); err != nil {
		t.Fatalf("close physical mailbox plan: %v", err)
	}
	physicalPlan := strings.Join(physicalDetails, "\n")
	if !strings.Contains(physicalPlan, "messages_deleted_date_received") ||
		strings.Contains(physicalPlan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("physical mailbox plan lost its deleted/date index or added an order sort: %s", physicalPlan)
	}
}

func TestStoreReturnsExactFullRawSource(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Status Update")
	raw, err := store.GetRawSource(context.Background(), ref)
	if err != nil {
		t.Fatalf("GetRawSource() error = %v", err)
	}
	want := "From: Alice <alice@example.com>\r\n" +
		"To: Christopher <christopher@example.com>\r\n" +
		"Subject: Test\r\n" +
		"Message-ID: <102@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"needle beta\r\n"
	if raw != want {
		t.Fatalf("GetRawSource() = %q, want exact source %q", raw, want)
	}
	var written strings.Builder
	if err := store.WriteRawSource(context.Background(), ref, &written); err != nil {
		t.Fatalf("WriteRawSource() error = %v", err)
	}
	if written.String() != want {
		t.Fatalf("WriteRawSource() = %q, want exact source %q", written.String(), want)
	}
}

func TestStoreWriteRawSourceRejectsPartialSourceBeforeOutput(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Status Update")
	resolved, err := store.resolveMessage(context.Background(), ref)
	if err != nil {
		t.Fatalf("resolveMessage() error = %v", err)
	}
	base, err := store.messageBasePath(resolved.PhysicalLocation, resolved.Record.RowID)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.Rename(base+".emlx", base+".partial.emlx"); err != nil {
		t.Fatalf("rename partial source: %v", err)
	}
	var output strings.Builder
	err = store.WriteRawSource(context.Background(), ref, &output)
	if errorCodeForTest(err) != "raw_source_partial" || output.Len() != 0 ||
		!strings.Contains(err.Error(), "complete message source") || strings.Contains(err.Error(), "Mail.app fallback") {
		t.Fatalf("WriteRawSource() error = %v, output bytes = %d", err, output.Len())
	}
}

func TestListMessagesIgnoreSummaryStorageChanges(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	ctx := context.Background()
	request := mail.ListMessagesRequest{MailboxRef: inboxRef, Limit: 10}
	before, err := store.ListMessages(ctx, request)
	if err != nil {
		t.Fatalf("ListMessages(before) error = %v", err)
	}
	writer := openTestWriter(t, filepath.Join(store.versionRoot, "MailData", envelopeIndexName))
	if _, err := writer.Exec("UPDATE summaries SET summary = NULL WHERE ROWID = 2"); err != nil {
		closeTestResourceNow(t, writer, "fixture writer")
		t.Fatalf("null fixture summary: %v", err)
	}
	largeSummary := strings.Repeat("s", 1<<20)
	if _, err := writer.Exec(
		"INSERT INTO summaries(ROWID, summary) VALUES (4, ?)", largeSummary,
	); err != nil {
		closeTestResourceNow(t, writer, "fixture writer")
		t.Fatalf("insert large fixture summary: %v", err)
	}
	if _, err := writer.Exec("UPDATE messages SET summary = 4 WHERE ROWID = 103"); err != nil {
		closeTestResourceNow(t, writer, "fixture writer")
		t.Fatalf("assign large fixture summary: %v", err)
	}
	closeTestResourceNow(t, writer, "fixture writer")
	after, err := store.ListMessages(ctx, request)
	if err != nil {
		t.Fatalf("ListMessages(after) error = %v", err)
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("ListMessages() changed with null/large summaries: before=%#v after=%#v", before, after)
	}
	rows, err := store.database.QueryContext(
		ctx, "EXPLAIN QUERY PLAN "+mailboxMessagesSQL(""), 1, 1, request.Limit+1,
	)
	if err != nil {
		t.Fatalf("explain list query: %v", err)
	}
	closeTestResource(t, rows, "list query plan rows")
	planRows := 0
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan list query plan: %v", err)
		}
		planRows++
		if strings.Contains(strings.ToLower(detail), "summary") {
			t.Fatalf("list query plan still reads summaries: %s", detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate list query plan: %v", err)
	}
	if planRows == 0 {
		t.Fatal("list query plan is empty")
	}
}

func TestStoreRejectsRefAfterLogicalMailboxMembershipChanges(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	messageRef := messageRefWithSubject(t, page.Messages, "Quarterly Report")
	updateFixtureMessage(t, store, `DELETE FROM labels WHERE message_id = 101 AND mailbox_id = 1`)

	_, err = store.GetMessage(context.Background(), messageRef)
	if errorCodeForTest(err) != "stale_reference" {
		t.Fatalf("GetMessage() error = %v, want stale_reference", err)
	}
}

func TestMessageAttachmentsDoNotClaimMissingFullSourcePartIsDownloaded(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Quarterly Report")
	resolved, source, err := store.openMessageSource(context.Background(), ref)
	if err != nil {
		t.Fatalf("openMessageSource() error = %v", err)
	}
	closeTestResource(t, source, "message source")
	attachments, err := store.messageAttachments(context.Background(), resolved, source, map[string]mimePart{})
	if err != nil || len(attachments) != 1 || attachments[0].Downloaded {
		t.Fatalf("messageAttachments() = %+v, error = %v", attachments, err)
	}
}

func TestMessageAttachmentsRejectSymlinkedExternalBytes(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Quarterly Report")
	resolved, source, err := store.openMessageSource(context.Background(), ref)
	if err != nil {
		t.Fatalf("openMessageSource() error = %v", err)
	}
	closeTestResource(t, source, "message source")
	directory, err := store.attachmentDirectory(resolved, "2")
	if err != nil {
		t.Fatalf("attachmentDirectory() error = %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	target := filepath.Join(t.TempDir(), "target.pdf")
	if err := os.WriteFile(target, []byte("untrusted"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Symlink(target, filepath.Join(directory, "invoice.pdf")); err != nil {
		t.Fatalf("Symlink() error = %v", err)
	}
	_, err = store.messageAttachments(context.Background(), resolved, source, map[string]mimePart{})
	if errorCodeForTest(err) != "ambiguous_attachment" {
		t.Fatalf("messageAttachments() error = %v, want ambiguous_attachment", err)
	}
}

func TestMessageAttachmentsKeepExternalPrecedenceForCompleteInlinePart(t *testing.T) {
	store, messageRef, resolved, directory := newExternalAttachmentFixture(t)
	writeCompleteInlineAttachmentMessage(t, store, resolved)
	inlineMessage, err := store.GetMessage(context.Background(), messageRef)
	if err != nil || !inlineMessage.ContentComplete || len(inlineMessage.Attachments) != 1 ||
		!inlineMessage.Attachments[0].Downloaded {
		t.Fatalf("GetMessage() without external bytes = %+v, error = %v; want complete inline attachment",
			inlineMessage, err)
	}
	externalBytes := []byte("external bytes override inline MIME")
	if err := os.WriteFile(filepath.Join(directory, "invoice.pdf"), externalBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(external attachment) error = %v", err)
	}
	message, err := store.GetMessage(context.Background(), messageRef)
	if err != nil || !message.ContentComplete || len(message.Attachments) != 1 ||
		!message.Attachments[0].Downloaded || !message.Attachments[0].SizeKnown ||
		message.Attachments[0].Size != int64(len(externalBytes)) {
		t.Fatalf("GetMessage() = %+v, error = %v; want complete inline content and external size %d",
			message, err, len(externalBytes))
	}
	output := filepath.Join(t.TempDir(), "invoice.pdf")
	evidence, err := store.saveAttachmentToWithEvidence(
		context.Background(), messageRef, "2", output,
	)
	if err != nil {
		t.Fatalf("saveAttachmentToWithEvidence() error = %v", err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatalf("ReadFile(saved attachment) error = %v", err)
	}
	if !bytes.Equal(got, externalBytes) || evidence.Size != int64(len(externalBytes)) {
		t.Fatalf("saved attachment = %q with evidence %+v; want external bytes %q",
			got, evidence, externalBytes)
	}
}

func TestMessageAttachmentsFailClosedOnExternalDirectoryLimit(t *testing.T) {
	store, messageRef, resolved, directory := newExternalAttachmentFixture(t)
	writeCompleteInlineAttachmentMessage(t, store, resolved)
	inlineMessage, err := store.GetMessage(context.Background(), messageRef)
	if err != nil || !inlineMessage.ContentComplete || len(inlineMessage.Attachments) != 1 ||
		!inlineMessage.Attachments[0].Downloaded {
		t.Fatalf("GetMessage() without external candidates = %+v, error = %v; want complete inline attachment",
			inlineMessage, err)
	}
	createExternalAttachmentHardLinks(t, store, directory, maximumExternalAttachmentDirectoryEntries-1)
	for _, count := range []int{maximumExternalAttachmentDirectoryEntries - 1, maximumExternalAttachmentDirectoryEntries} {
		selected, available, err := store.findExternalAttachment(t.Context(), resolved, attachmentRecord{ID: "2", Name: "invoice.pdf"})
		if err != nil || !available || selected.budget == nil || selected.budget.directoryEntries != count {
			t.Fatalf("entry count %d: available=%v budget=%+v error=%v", count, available, selected.budget, err)
		}
		if err := os.Link(filepath.Join(directory, "invoice.pdf"), filepath.Join(directory, fmt.Sprintf("edge-%d.bin", count))); err != nil {
			t.Fatal(err)
		}
	}
	partialMessage, err := store.GetMessage(context.Background(), messageRef)
	if errorCodeForTest(err) != "attachment_resource_limit" || len(partialMessage.Attachments) != 0 {
		t.Fatalf("GetMessage() = %+v, error = %v; want no partial result and typed limit",
			partialMessage, err)
	}
	if safeTargetedFallback(err) {
		t.Fatalf("safeTargetedFallback(%v) = true; a partial directory scan must not hydrate over IMAP", err)
	}
	output := filepath.Join(t.TempDir(), "invoice.pdf")
	_, err = store.saveAttachmentToWithEvidence(context.Background(), messageRef, "2", output)
	if errorCodeForTest(err) != "attachment_resource_limit" {
		t.Fatalf("saveAttachmentToWithEvidence() error = %v, want attachment_resource_limit", err)
	}
	if _, err := os.Lstat(output); !os.IsNotExist(err) {
		t.Fatalf("output exists after incomplete external discovery: %v", err)
	}
}

func TestListCursorIsBoundToMailStore(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 1,
	})
	if err != nil || page.NextCursor == "" {
		t.Fatalf("ListMessages() = %+v, error = %v", page, err)
	}
	if _, err := decodeListCursor(page.NextCursor, inboxRef, "different-store"); errorCodeForTest(err) != "invalid_cursor" {
		t.Fatalf("decodeListCursor() error = %v, want invalid_cursor", err)
	}
}

func TestListMessagesRejectsMalformedCursorBeforeCatalogRead(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	if _, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Cursor: "lcur_!!!", Limit: 1,
	}); errorCodeForTest(err) != "invalid_cursor" {
		t.Fatalf("ListMessages() error = %v, want invalid_cursor", err)
	}
	if store.mailboxCatalogQueries != 0 {
		t.Fatalf("malformed cursor triggered %d mailbox catalog queries", store.mailboxCatalogQueries)
	}
}

func TestListCursorAcceptsLegacyJSONFixture(t *testing.T) {
	t.Parallel()
	want := listCursor{
		Version: legacyListCursorVersion, StoreUUID: "store-uuid", MailboxRef: "mbx_ref",
		DateReceived: 1700000000, RowID: 42,
	}
	payload, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	token := "lcur_" + base64.RawURLEncoding.EncodeToString(payload)
	got, err := decodeListCursor(token, want.MailboxRef, want.StoreUUID)
	if err != nil {
		t.Fatalf("decodeListCursor() error = %v", err)
	}
	if *got != want {
		t.Fatalf("legacy list cursor = %+v, want %+v", *got, want)
	}
}

func TestCompactListCursorPreservesNullDateAndReducesSize(t *testing.T) {
	t.Parallel()
	want := listCursor{
		Version: listCursorVersion, StoreUUID: "store-uuid-424242", MailboxRef: "mbx_very-long-nested-mailbox-reference",
		DateReceivedNull: true, RowID: 424242,
	}
	token, err := encodeListCursor(want)
	if err != nil {
		t.Fatalf("encodeListCursor() error = %v", err)
	}
	got, err := decodeListCursor(token, want.MailboxRef, want.StoreUUID)
	if err != nil {
		t.Fatalf("decodeListCursor() error = %v", err)
	}
	if *got != want {
		t.Fatalf("compact list cursor = %+v, want %+v", *got, want)
	}
	legacyPayload, err := json.Marshal(listCursor{
		Version: legacyListCursorVersion, StoreUUID: want.StoreUUID, MailboxRef: want.MailboxRef,
		DateReceived: want.DateReceived, DateReceivedNull: want.DateReceivedNull, RowID: want.RowID,
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if len(token) >= len("lcur_"+base64.RawURLEncoding.EncodeToString(legacyPayload)) {
		t.Fatalf("compact token size = %d, legacy token size = %d; want reduction", len(token), len("lcur_"+base64.RawURLEncoding.EncodeToString(legacyPayload)))
	}
	compactTokenBytes := len(token)
	legacyTokenBytes := len("lcur_" + base64.RawURLEncoding.EncodeToString(legacyPayload))
	if (compactTokenBytes+3)/4 >= (legacyTokenBytes+3)/4 {
		t.Fatalf("compact token estimate = %d, legacy token estimate = %d; want reduction", (compactTokenBytes+3)/4, (legacyTokenBytes+3)/4)
	}
}

func TestListCursorLegacyAndCompactContinueIdentically(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 4)
	closeTestResource(t, store, "test store")
	first, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{MailboxRef: inboxRef, Limit: 1})
	if err != nil || first.NextCursor == "" {
		t.Fatalf("ListMessages(first) = %#v, error = %v", first, err)
	}
	compactCursor, err := decodeListCursor(first.NextCursor, inboxRef, store.storeUUID)
	if err != nil {
		t.Fatalf("decodeListCursor(compact) error = %v", err)
	}
	legacyPayload, err := json.Marshal(listCursor{
		Version: legacyListCursorVersion, StoreUUID: compactCursor.StoreUUID, MailboxRef: compactCursor.MailboxRef,
		DateReceived: compactCursor.DateReceived, DateReceivedNull: compactCursor.DateReceivedNull, RowID: compactCursor.RowID,
	})
	if err != nil {
		t.Fatalf("json.Marshal(legacy cursor) error = %v", err)
	}
	legacyCursor := "lcur_" + base64.RawURLEncoding.EncodeToString(legacyPayload)
	var continuations [][]string
	for _, cursor := range []string{first.NextCursor, legacyCursor} {
		next, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{MailboxRef: inboxRef, Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListMessages(next) error = %v", err)
		}
		ids := make([]string, 0, len(next.Messages))
		for _, item := range next.Messages {
			ref, err := mailref.DecodeMessage(item.Ref)
			if err != nil {
				t.Fatalf("DecodeMessage() error = %v", err)
			}
			ids = append(ids, ref.LibraryID)
		}
		continuations = append(continuations, ids)
	}
	if !reflect.DeepEqual(continuations[0], continuations[1]) {
		t.Fatalf("compact continuation = %v, legacy continuation = %v", continuations[0], continuations[1])
	}
}

func FuzzDecodeListCursor(f *testing.F) {
	compact, _ := encodeListCursor(listCursor{StoreUUID: "store", MailboxRef: "mbx", DateReceived: 1, RowID: 1})
	for _, seed := range []string{compact, "", "lcur_!!!", "lcur_eyJ2ZXJzaW9uIjoyfQ"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, token string) {
		_, _ = decodeListCursor(token, "mbx", "store")
	})
}

func BenchmarkListCursorEncoding(b *testing.B) {
	cursor := listCursor{StoreUUID: "store-uuid", MailboxRef: "mbx_nested_mailbox_reference", DateReceived: 1700000000, RowID: 424242}
	b.Run("compact", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			token, err := encodeListCursor(cursor)
			if err != nil {
				b.Fatal(err)
			}
			if i == 0 {
				b.ReportMetric(float64(len(token)), "bytes/token")
			}
		}
	})
	b.Run("legacy-json", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			payload, err := json.Marshal(listCursor{Version: legacyListCursorVersion, StoreUUID: cursor.StoreUUID, MailboxRef: cursor.MailboxRef, DateReceived: cursor.DateReceived, RowID: cursor.RowID})
			if err != nil {
				b.Fatal(err)
			}
			token := "lcur_" + base64.RawURLEncoding.EncodeToString(payload)
			if i == 0 {
				b.ReportMetric(float64(len(token)), "bytes/token")
			}
		}
	})
}
