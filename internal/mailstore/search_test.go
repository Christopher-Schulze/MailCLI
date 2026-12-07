package mailstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const testAccountID = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"

func TestStoreListAndSearchUsesLabelsAndStatelessEMLX(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")

	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(page.Messages) != 3 || page.Messages[0].Subject != "Quarterly Report" {
		t.Fatalf("ListMessages() = %#v", page)
	}

	metadataQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Quarterly", Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	metadata, err := store.SearchMessages(context.Background(), metadataQuery)
	if err != nil {
		t.Fatalf("SearchMessages(metadata) error = %v", err)
	}
	if len(metadata.Messages) != 1 || metadata.Coverage.Backend != "envelope_sql" ||
		metadata.Coverage.CandidateMessages != 1 || !metadata.Coverage.CandidateMessagesExact ||
		!metadata.Coverage.Complete ||
		metadata.Coverage.Consistency != mail.SearchConsistencyBestEffort ||
		metadata.Coverage.IndexRevision == "" {
		t.Fatalf("metadata search = %#v", metadata)
	}

	bodyQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	bodyPage, err := store.SearchMessages(context.Background(), bodyQuery)
	if err != nil {
		t.Fatalf("SearchMessages(body) error = %v", err)
	}
	if len(bodyPage.Messages) != 1 || bodyPage.Messages[0].Summary.Subject != "Quarterly Report" ||
		bodyPage.NextCursor == "" || bodyPage.Coverage.Complete {
		t.Fatalf("body search page = %#v", bodyPage)
	}
	firstCursor, err := mail.DecodeSearchCursor(bodyPage.NextCursor, bodyQuery.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor(first) error = %v", err)
	}
	if firstCursor.RowID != 101 || firstCursor.IndexRevision != bodyPage.Coverage.IndexRevision {
		t.Fatalf("first body cursor = %+v, coverage = %+v", firstCursor, bodyPage.Coverage)
	}

	nextQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1, Cursor: bodyPage.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	nextPage, err := store.SearchMessages(context.Background(), nextQuery)
	if err != nil {
		t.Fatalf("SearchMessages(next) error = %v", err)
	}
	if len(nextPage.Messages) != 1 || nextPage.Messages[0].Summary.Subject != "Status Update" {
		t.Fatalf("next body search page = %#v", nextPage)
	}
	nextCursor, err := mail.DecodeSearchCursor(nextPage.NextCursor, nextQuery.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor(next) error = %v", err)
	}
	if nextCursor.RowID != 102 {
		t.Fatalf("next body cursor row = %d, want last examined row 102", nextCursor.RowID)
	}
}

func TestMetadataSearchUsesBoundedPageAndOptionalCount(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	prepared, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Status", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), prepared)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if len(page.Messages) != 1 || page.NextCursor == "" {
		t.Fatalf("metadata page = %#v, want one result and a cursor", page)
	}
	if page.Coverage.CandidateMessages != 2 || page.Coverage.CandidateMessagesExact || !page.Coverage.Complete {
		t.Fatalf("metadata coverage = %#v, want a two-row lower bound", page.Coverage)
	}
	if got := store.searchMetadataRowsLoaded.Load(); got != 2 {
		t.Fatalf("metadata rows loaded = %d, want page plus one continuation row", got)
	}
	if got := store.searchCandidateCountQueries.Load(); got != 0 {
		t.Fatalf("candidate count queries = %d, want no default count query", got)
	}
}

func TestMetadataSearchExactCountHonorsCursorScope(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	first, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Status", Limit: 1, MaxMessages: 1000,
		ExactCount: true,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	firstPage, err := store.SearchMessages(context.Background(), first)
	if err != nil || firstPage.NextCursor == "" {
		t.Fatalf("SearchMessages(first) = %#v, error = %v", firstPage, err)
	}
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Status", Limit: 25, MaxMessages: 1000,
		ExactCount: true, Cursor: firstPage.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	nextPage, err := store.SearchMessages(context.Background(), next)
	if err != nil {
		t.Fatalf("SearchMessages(next) error = %v", err)
	}
	plan, empty, err := store.prepareSearchPlan(context.Background(), next)
	if err != nil || empty {
		t.Fatalf("prepareSearchPlan(reference) = empty %t, error = %v", empty, err)
	}
	var referenceTotal int
	referenceQuery := plan.prefixSQL + "SELECT count(*) " + plan.fromWhereSQL
	if err := store.database.QueryRowContext(context.Background(), referenceQuery, plan.arguments...).Scan(&referenceTotal); err != nil {
		t.Fatalf("reference candidate count: %v", err)
	}
	if len(nextPage.Messages) != 25 || nextPage.NextCursor == "" {
		t.Fatalf("metadata exact page = %#v, want 25 results and a cursor", nextPage)
	}
	if nextPage.Coverage.CandidateMessages != referenceTotal || referenceTotal != 600 ||
		!nextPage.Coverage.CandidateMessagesExact || !nextPage.Coverage.Complete {
		t.Fatalf("metadata exact coverage = %#v, want reference total %d (600) after cursor", nextPage.Coverage, referenceTotal)
	}
	if got := store.searchCandidateCountQueries.Load(); got != 2 {
		t.Fatalf("candidate count queries = %d, want one explicit count per page", got)
	}
}

func TestMetadataSearchExactCountRejectsBoundExceeded(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	prepared, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Subject: "Status", Limit: 1, MaxMessages: 100,
		ExactCount: true,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	if _, err := store.SearchMessages(context.Background(), prepared); errorCodeForTest(err) != "search_count_limit_exceeded" {
		t.Fatalf("SearchMessages() error = %v, want search_count_limit_exceeded", err)
	}
	if got := store.searchCandidateCountQueries.Load(); got != 1 {
		t.Fatalf("candidate count queries = %d, want one explicit count", got)
	}
}

func TestMetadataSearchPaginationPreservesEqualAndNullDates(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 4)
	closeTestResource(t, store, "test store")
	updateFixtureMessage(t, store, `UPDATE messages SET date_received = 900 WHERE ROWID IN (104, 105)`)
	updateFixtureMessage(t, store, `UPDATE messages SET date_received = NULL WHERE ROWID IN (106, 107)`)

	var rowIDs []string
	cursor := ""
	for pageNumber, limit := range []int{2, 1, 4} {
		prepared, err := mail.PrepareQuery(mail.Query{
			MailboxRef: inboxRef, Subject: "Status", Limit: limit, Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("PrepareQuery(page %d) error = %v", pageNumber, err)
		}
		page, err := store.SearchMessages(context.Background(), prepared)
		if err != nil {
			t.Fatalf("SearchMessages(page %d) error = %v", pageNumber, err)
		}
		for _, message := range page.Messages {
			ref, err := mailref.DecodeMessage(message.Summary.Ref)
			if err != nil {
				t.Fatalf("DecodeMessage(page %d) error = %v", pageNumber, err)
			}
			rowIDs = append(rowIDs, ref.LibraryID)
		}
		cursor = page.NextCursor
	}
	assertSearchRowIDs(t, rowIDs, []string{"105", "104", "102", "107", "106"})
}

func TestSearchCursorLegacyAndCompactContinueIdentically(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 4)
	closeTestResource(t, store, "test store")
	first, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Subject: "Status", Limit: 1})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), first)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("SearchMessages(first) = %#v, error = %v", page, err)
	}
	decoded, err := mail.DecodeSearchCursor(page.NextCursor, first.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor() error = %v", err)
	}
	legacyPayload, err := json.Marshal(mail.SearchCursor{
		Version: 3, Fingerprint: decoded.Fingerprint, StoreUUID: decoded.StoreUUID,
		IndexRevision: decoded.IndexRevision, ReceivedAt: decoded.ReceivedAt,
		ReceivedAtNull: decoded.ReceivedAtNull, RowID: decoded.RowID, Inclusive: decoded.Inclusive,
	})
	if err != nil {
		t.Fatalf("json.Marshal(legacy cursor) error = %v", err)
	}
	legacyCursor := "scur_" + base64.RawURLEncoding.EncodeToString(legacyPayload)
	var continuations [][]string
	for _, cursor := range []string{page.NextCursor, legacyCursor} {
		next, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Subject: "Status", Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("PrepareQuery(next) error = %v", err)
		}
		nextPage, err := store.SearchMessages(context.Background(), next)
		if err != nil {
			t.Fatalf("SearchMessages(next) error = %v", err)
		}
		ids := make([]string, 0, len(nextPage.Messages))
		for _, item := range nextPage.Messages {
			ref, err := mailref.DecodeMessage(item.Summary.Ref)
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

func TestOpenSearchCandidateRejectsStaleStoreIdentity(t *testing.T) {
	tests := []struct {
		name   string
		update string
		want   string
	}{
		{
			name:   "message identity replaced",
			update: `UPDATE messages SET message_id = 9001 WHERE ROWID = 101`,
			want:   "stale_reference",
		},
		{
			name:   "mailbox moved",
			update: `UPDATE messages SET mailbox = 1 WHERE ROWID = 101`,
			want:   "stale_reference",
		},
		{
			name:   "subject replaced",
			update: `UPDATE subjects SET subject = 'Replaced' WHERE ROWID = 1`,
			want:   "stale_reference",
		},
		{
			name:   "message deleted",
			update: `UPDATE messages SET deleted = 1 WHERE ROWID = 101`,
			want:   "not_found",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, inboxRef := newSearchFixture(t)
			closeTestResource(t, store, "test store")
			page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
				MailboxRef: inboxRef, Limit: 3,
			})
			if err != nil {
				t.Fatalf("ListMessages() error = %v", err)
			}
			messageRef := messageRefWithSubject(t, page.Messages, "Quarterly Report")
			resolved, err := store.resolveMessage(context.Background(), messageRef)
			if err != nil {
				t.Fatalf("resolveMessage() error = %v", err)
			}
			updateFixtureMessage(t, store, test.update)
			source, unavailable, err := store.openSearchCandidate(context.Background(), resolved.Record)
			if source != nil {
				if closeErr := source.Close(); closeErr != nil {
					t.Fatalf("close unexpected source: %v", closeErr)
				}
				t.Fatal("openSearchCandidate() returned source for stale identity")
			}
			if unavailable.missing {
				t.Fatal("openSearchCandidate() marked stale identity as missing source")
			}
			if errorCodeForTest(err) != test.want {
				t.Fatalf("openSearchCandidate() error = %v, want %s", err, test.want)
			}
		})
	}
}

func TestBodySearchReportsByteLimit(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 10, MaxBytes: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	var requiredByteError interface{ RequiredBytes() int64 }
	if errorCodeForTest(err) != "search_budget_too_small" ||
		!errors.As(err, &requiredByteError) || requiredByteError.RequiredBytes() <= 1 ||
		len(page.Messages) != 0 || page.NextCursor != "" {
		t.Fatalf("SearchMessages() = page %#v, error %v; want terminal byte-budget error", page, err)
	}
}

func TestBodySearchStopsAtFirstCandidateOutsideByteBudget(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 10, MaxBytes: 256,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	var requiredByteError interface{ RequiredBytes() int64 }
	if errorCodeForTest(err) != "search_budget_too_small" ||
		!errors.As(err, &requiredByteError) || requiredByteError.RequiredBytes() <= 256 ||
		len(page.Messages) != 0 || page.NextCursor != "" {
		t.Fatalf("SearchMessages() = page %#v, error %v; want first candidate byte-limit failure", page, err)
	}
}

func TestAttachmentFilterUsesMIMEWhenEnvelopeCatalogLags(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	attachmentBytes := []byte("catalog-lag attachment")
	writeFixtureEMLX(
		t,
		store,
		101,
		"imap://"+testAccountID+"/%5BGmail%5D/All",
		sentFixtureSource(101, sentMessageFixture{
			Body: "needle alpha", RecipientTypes: []int{0},
			Attachments: []fixtureAttachment{{Name: "report.bin", Content: attachmentBytes}},
		}),
	)
	updateFixtureMessage(t, store, `DELETE FROM attachments WHERE message = 101`)

	hasAttachment := true
	withQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, HasAttachment: &hasAttachment, Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(with attachment) error = %v", err)
	}
	withPage, err := store.SearchMessages(context.Background(), withQuery)
	if err != nil || len(withPage.Messages) != 1 ||
		withPage.Messages[0].Summary.Subject != "Quarterly Report" ||
		withPage.Messages[0].Summary.AttachmentCount != 1 ||
		withPage.Coverage.Backend != "emlx_stream" || !withPage.Coverage.Complete {
		t.Fatalf("attachment=true page = %#v, error = %v", withPage, err)
	}

	hasAttachment = false
	withoutQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, HasAttachment: &hasAttachment, Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(without attachment) error = %v", err)
	}
	withoutPage, err := store.SearchMessages(context.Background(), withoutQuery)
	if err != nil || len(withoutPage.Messages) != 2 ||
		withoutPage.Coverage.Backend != "emlx_stream" || !withoutPage.Coverage.Complete {
		t.Fatalf("attachment=false page = %#v, error = %v", withoutPage, err)
	}
}

func TestAttachmentFilterUsesPositiveCatalogWhenSourceIsMissing(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	location, err := parseMailboxURL("imap://" + testAccountID + "/%5BGmail%5D/All")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	base, err := store.messageBasePath(location, 101)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.Remove(base + ".emlx"); err != nil {
		t.Fatalf("remove fixture source: %v", err)
	}

	hasAttachment := true
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, HasAttachment: &hasAttachment, Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil || len(page.Messages) != 1 ||
		page.Messages[0].Summary.Subject != "Quarterly Report" ||
		page.Messages[0].Summary.AttachmentCount != 1 ||
		page.Coverage.CatalogProvenMessages != 1 {
		t.Fatalf("attachment=true missing-source page = %#v, error = %v", page, err)
	}
	// Only 101's source is gone; the two catalog-zero candidates (102/103)
	// still scan normally: hybrid coverage, complete because every
	// candidate was either catalog-proven or scanned.
	if page.Coverage.ScannedMessages != 2 || page.Coverage.MissingSources != 0 {
		t.Fatalf("coverage = %#v; the catalog-zero candidates must still be scanned", page.Coverage)
	}
	if !page.Coverage.Complete {
		t.Fatalf("coverage = %#v; catalog-proven plus scanned is complete", page.Coverage)
	}
}

// Catalog-proven candidates decide attachment-only filters without opening
// their source: positive catalog counts prove both filter directions with
// no scan and no byte budget. Catalog-zero candidates stay on the scan
// path (catalog lag), which this fixture makes visible as missing sources.
func TestBodySearchDegradesWhenSourceIsDeletedBeforeScan(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	location, err := parseMailboxURL("imap://" + testAccountID + "/%5BGmail%5D/All")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	base, err := store.messageBasePath(location, 101)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.Remove(base + ".emlx"); err != nil {
		t.Fatalf("remove fixture source: %v", err)
	}
	query, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Text: "needle", Limit: 10})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if page.Coverage.MissingSources != 1 || page.Coverage.Complete {
		t.Fatalf("coverage = %#v; deleted source must degrade the page", page.Coverage)
	}
}

func TestBodySearchAbortsOnPermissionDeniedSource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed for root")
	}
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	location, err := parseMailboxURL("imap://" + testAccountID + "/%5BGmail%5D/All")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	base, err := store.messageBasePath(location, 101)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	path := base + ".emlx"
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat fixture source: %v", err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatalf("remove fixture source permissions: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(path, info.Mode().Perm())
	})
	query, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Text: "needle", Limit: 10})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	_, err = store.SearchMessages(context.Background(), query)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("SearchMessages() error = %v, want permission denied", err)
	}
}

func TestSearchSourceErrorClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		err         error
		unavailable bool
	}{
		{name: "typed missing", err: operationError("message_source_missing", "missing"), unavailable: true},
		{name: "typed invalid", err: operationError("invalid_emlx", "invalid"), unavailable: true},
		{name: "wrapped not found", err: fmt.Errorf("open source: %w", fs.ErrNotExist), unavailable: true},
		{name: "permission denied", err: fs.ErrPermission},
		{name: "unexpected", err: errors.New("unexpected source failure")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isUnavailableSearchSourceError(test.err); got != test.unavailable {
				t.Fatalf("isUnavailableSearchSourceError() = %v, want %v", got, test.unavailable)
			}
		})
	}
}

func TestAttachmentOnlySearchSkipsCatalogProvenSources(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	// 101 keeps its catalog attachment row; its source stays on disk.
	// Remove the other sources so a scan attempt would be visible via
	// MissingSources.
	for _, rowID := range []int64{102, 103} {
		location, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
		if err != nil {
			t.Fatalf("parseMailboxURL() error = %v", err)
		}
		base, err := store.messageBasePath(location, rowID)
		if err != nil {
			t.Fatalf("messageBasePath() error = %v", err)
		}
		if err := os.Remove(base + ".emlx"); err != nil {
			t.Fatalf("remove fixture source: %v", err)
		}
	}

	hasAttachment := true
	withQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, HasAttachment: &hasAttachment, Limit: 10, MaxBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	withPage, err := store.SearchMessages(context.Background(), withQuery)
	if err != nil || len(withPage.Messages) != 1 ||
		withPage.Messages[0].Summary.AttachmentCount != 1 {
		t.Fatalf("attachment=true page = %#v, error = %v", withPage, err)
	}
	if withPage.Coverage.CatalogProvenMessages != 1 {
		t.Fatalf("catalog-proven = %d, want 1 (message 101 decided by catalog)", withPage.Coverage.CatalogProvenMessages)
	}
	// 102/103 have catalog zero, so the scan path still tries them; their
	// sources are removed, making the attempt a missing scan and the
	// coverage honestly incomplete - 101 itself was never opened.
	if withPage.Coverage.MissingSources != 2 || withPage.Coverage.ScannedBytes != 0 {
		t.Fatalf("coverage = %#v; the proven candidate must stay untouched, the zero-count candidates must be attempted",
			withPage.Coverage)
	}
	if withPage.Coverage.Complete {
		t.Fatalf("coverage = %#v; missing zero-count sources keep the search incomplete", withPage.Coverage)
	}

	hasAttachment = false
	withoutQuery, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, HasAttachment: &hasAttachment, Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(without attachment) error = %v", err)
	}
	withoutPage, err := store.SearchMessages(context.Background(), withoutQuery)
	if err != nil {
		t.Fatalf("attachment=false search error = %v", err)
	}
	for _, message := range withoutPage.Messages {
		if message.Summary.AttachmentCount > 0 {
			t.Fatalf("attachment=false matched a catalog-attachment message: %#v", message)
		}
	}
	if withoutPage.Coverage.CatalogProvenMessages != 1 {
		t.Fatalf("catalog-proven = %d, want 1 (negative direction decided by catalog too)", withoutPage.Coverage.CatalogProvenMessages)
	}
}

// Text terms keep the full scan path: a catalog attachment row never
// satisfies a text query.
func TestAttachmentFilterWithTextStillScans(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	hasAttachment := true
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", HasAttachment: &hasAttachment, Limit: 10,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if page.Coverage.CatalogProvenMessages != 0 || page.Coverage.ScannedMessages == 0 {
		t.Fatalf("coverage = %#v; text terms must keep the scan path", page.Coverage)
	}
}

func TestSearchCursorIsBoundToMailStore(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	first, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Text: "needle", Limit: 1})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), first)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("SearchMessages() = %+v, error = %v", page, err)
	}
	cursor, err := mail.DecodeSearchCursor(page.NextCursor, first.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor() error = %v", err)
	}
	wrongStore, err := mail.EncodeSearchCursorWithRevision(
		first.Fingerprint, "different-store", "legacy",
		cursor.ReceivedAt, cursor.ReceivedAtNull, cursor.RowID)

	if err != nil {
		t.Fatalf("EncodeSearchCursor() error = %v", err)
	}
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1, Cursor: wrongStore,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	if _, err := store.SearchMessages(context.Background(), next); errorCodeForTest(err) != "invalid_cursor" {
		t.Fatalf("SearchMessages(wrong store) error = %v", err)
	}
}

func TestSearchCursorRejectsIndexMutation(t *testing.T) {
	tests := []struct {
		name      string
		statement string
	}{
		{
			name: "insert",
			statement: `INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color)
				VALUES (104,1004,2004,1,2,2,250,250,1,0,1,0,0,100,4,0,250,0)`,
		},
		{name: "delete", statement: `DELETE FROM messages WHERE ROWID = 103`},
		{name: "move", statement: `UPDATE messages SET mailbox = 2 WHERE ROWID = 102`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store, inboxRef := newSearchFixture(t)
			closeTestResource(t, store, "test store")
			first, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Limit: 1})
			if err != nil {
				t.Fatalf("PrepareQuery(first) error = %v", err)
			}
			page, err := store.SearchMessages(context.Background(), first)
			if err != nil || page.NextCursor == "" {
				t.Fatalf("SearchMessages(first) = %#v, error = %v", page, err)
			}
			mutateSearchIndex(t, store, test.statement)
			next, err := mail.PrepareQuery(mail.Query{
				MailboxRef: inboxRef, Limit: 1, Cursor: page.NextCursor,
			})
			if err != nil {
				t.Fatalf("PrepareQuery(next) error = %v", err)
			}
			if _, err := store.SearchMessages(context.Background(), next); errorCodeForTest(err) != "search_cursor_stale" {
				t.Fatalf("SearchMessages(next) error = %v, want search_cursor_stale", err)
			}
		})
	}
}

func TestSearchCursorReplaysAcrossUnchangedStoreReopen(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	mailRoot := filepath.Dir(store.versionRoot)
	first, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Limit: 1})
	if err != nil {
		closeTestResourceNow(t, store, "test store")
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), first)
	if err != nil || page.NextCursor == "" {
		closeTestResourceNow(t, store, "test store")
		t.Fatalf("SearchMessages(first) = %#v, error = %v", page, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}
	reopened, err := Open(context.Background(), Config{
		MailRoot: mailRoot, ActiveAccountURLs: []string{"imap://" + testAccountID + "/"},
	})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	closeTestResource(t, reopened, "reopened store")
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Limit: 1, Cursor: page.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	if _, err := reopened.SearchMessages(context.Background(), next); err != nil {
		t.Fatalf("SearchMessages(next) after reopen error = %v", err)
	}
}

func TestBodySearchSourceReplacementReportsIncompleteCoverage(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	first, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Text: "needle", Limit: 1})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), first)
	if err != nil || page.NextCursor == "" {
		t.Fatalf("SearchMessages(first) = %#v, error = %v", page, err)
	}
	location, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	base, err := store.messageBasePath(location, 102)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.WriteFile(base+".emlx", []byte("invalid replacement"), 0o600); err != nil {
		t.Fatalf("replace fixture source: %v", err)
	}
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1, Cursor: page.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	nextPage, err := store.SearchMessages(context.Background(), next)
	if err != nil {
		t.Fatalf("SearchMessages(next) error = %v", err)
	}
	if nextPage.Coverage.Complete || nextPage.Coverage.MissingSources == 0 {
		t.Fatalf("next coverage = %#v, want detectable incomplete replacement", nextPage.Coverage)
	}
}

func mutateSearchIndex(t *testing.T, store *Store, statement string) {
	t.Helper()
	writer := openTestWriter(t, store.databasePath)
	if _, err := writer.Exec(statement); err != nil {
		closeTestResourceNow(t, writer, "search mutation writer")
		t.Fatalf("mutate search index: %v", err)
	}
	if _, err := writer.Exec(
		`UPDATE properties SET value = CAST(value AS INTEGER) + 1 WHERE key = ?`,
		writeTransactionGenerationKey,
	); err != nil {
		closeTestResourceNow(t, writer, "search mutation writer")
		t.Fatalf("advance search index generation: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close search mutation writer: %v", err)
	}
}

// Body-search candidate loading is chunked: resident records stay bounded
// while results, cursors, and coverage stay identical to a monolithic load
// of the same fixture. The baseline reproduces the pre-057 shape inside the
// test: one full-candidate record query plus the original scan loop.
func TestBodySearchChunkedCandidatesMatchMonolithic(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")

	prepared, err := mail.PrepareQuery(mail.Query{MailboxRef: inboxRef, Text: "needle", Limit: 25})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	chunkedPage, err := store.SearchMessages(context.Background(), prepared)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	baselinePage, err := monolithicBodySearch(context.Background(), store, prepared)
	if err != nil {
		t.Fatalf("monolithicBodySearch() error = %v", err)
	}

	if len(chunkedPage.Messages) != len(baselinePage.Messages) {
		t.Fatalf("chunked = %d messages, monolithic = %d", len(chunkedPage.Messages), len(baselinePage.Messages))
	}
	for index := range chunkedPage.Messages {
		if !reflect.DeepEqual(chunkedPage.Messages[index], baselinePage.Messages[index]) {
			t.Fatalf("message %d differs: chunked %#v monolithic %#v",
				index, chunkedPage.Messages[index], baselinePage.Messages[index])
		}
	}
	if chunkedPage.Coverage != baselinePage.Coverage {
		t.Fatalf("coverage differs: chunked %#v monolithic %#v",
			chunkedPage.Coverage, baselinePage.Coverage)
	}
	if chunkedPage.NextCursor != baselinePage.NextCursor {
		t.Fatalf("cursor differs: chunked %q monolithic %q",
			chunkedPage.NextCursor, baselinePage.NextCursor)
	}
	if !chunkedPage.Coverage.Complete {
		t.Fatalf("full-corpus chunked scan must stay complete: %#v", chunkedPage.Coverage)
	}
}

// monolithicBodySearch reproduces the pre-057 single-load body-search
// shape: one querySearchRecords call over the full candidate set plus the
// original windowed scan loop, kept as the equality baseline for the
// chunked path.
func monolithicBodySearch(ctx context.Context, store *Store, prepared mail.PreparedQuery) (mail.SearchPage, error) {
	indexRevision, err := store.searchIndexRevision(ctx)
	if err != nil {
		return mail.SearchPage{}, err
	}
	prepared.IndexRevision = indexRevision
	plan, empty, err := store.prepareSearchPlan(ctx, prepared)
	if err != nil || empty {
		return mail.SearchPage{}, err
	}
	maximum := prepared.Query.MaxMessages
	items, err := store.querySearchRecords(ctx, plan, maximum+1)
	if err != nil {
		return mail.SearchPage{}, err
	}
	total, err := store.countSearchCandidates(ctx, plan, maximum)
	if err != nil {
		return mail.SearchPage{}, err
	}
	limitedByCount := len(items) > maximum
	if limitedByCount {
		items = items[:maximum]
	}

	coverage := mail.SearchCoverage{
		Consistency: mail.SearchConsistencyBestEffort, IndexRevision: indexRevision,
		Backend: "emlx_stream", CandidateMessages: total, CandidateMessagesExact: true,
		SourcesComplete: true, Complete: !limitedByCount,
	}
	terms := normalizedSearchTerms(prepared.Query.Text)
	results := make([]mail.SearchMessage, 0, prepared.Query.Limit+1)
	resultItems := make([]messageRecord, 0, prepared.Query.Limit+1)
	var reservedBytes int64
	batchSize := min(searchBatchSize, max(minimumSearchBatchSize, prepared.Query.Limit+1))
	for start := 0; start < len(items) && len(results) <= prepared.Query.Limit; {
		matchesBefore := len(results)
		end := min(start+batchSize, len(items))
		scans, budgetLimited, err := store.scanSearchBatch(
			ctx, items[start:end], terms, prepared.Query.HasAttachment,
			prepared.Query.MaxBytes, &reservedBytes,
		)
		if err != nil {
			return mail.SearchPage{}, err
		}
		if budgetLimited {
			coverage.Complete = false
		}
		for index, scan := range scans {
			mergeSearchCoverage(&coverage, scan)
			if !scan.match {
				continue
			}
			summary, err := store.searchSummary(items[start+index], plan.mailbox, plan.scope)
			if err != nil {
				return mail.SearchPage{}, err
			}
			summary.AttachmentCount = scan.attachments
			results = append(results, mail.SearchMessage{Summary: summary, Snippet: scan.snippet})
			resultItems = append(resultItems, items[start+index])
			if len(results) > prepared.Query.Limit {
				break
			}
		}
		start = end
		remaining := prepared.Query.Limit + 1 - len(results)
		if len(results) == matchesBefore {
			batchSize = min(searchBatchSize, batchSize*2)
		} else {
			batchSize = min(searchBatchSize, max(minimumSearchBatchSize, remaining))
		}
		if budgetLimited {
			break
		}
	}
	hasMore := len(results) > prepared.Query.Limit
	if hasMore {
		results = results[:prepared.Query.Limit]
		resultItems = resultItems[:prepared.Query.Limit]
	}
	if coverage.ScannedMessages+coverage.CatalogProvenMessages < coverage.CandidateMessages {
		coverage.Complete = false
	}
	page := mail.SearchPage{Messages: results, Coverage: coverage}
	if hasMore && len(results) > 0 {
		page.NextCursor, err = searchCursorFor(
			resultItems[len(resultItems)-1], prepared.Fingerprint, store.storeUUID, indexRevision,
		)
		return page, err
	}
	return page, nil
}

// NULL date_received rows sort last in SQLite DESC order; the keyset
// cursor must not skip them across a chunk boundary. Oracle: 600 extras
// (chunk 1 = rows 104..615), rows 616..703 NULLed - "needle extra 512"
// (row 616) lives in chunk 2 inside the NULL group. The pre-fix keyset
// skipped all NULL rows, so the chunked path found nothing while the
// monolithic path found the row.
func TestBodySearchChunkHandlesNullDateCandidates(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	updateFixtureMessage(t, store, `UPDATE messages SET date_received = NULL WHERE ROWID BETWEEN 616 AND 703`)

	prepared, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle extra 512", Limit: 25,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	chunkedPage, err := store.SearchMessages(context.Background(), prepared)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if len(chunkedPage.Messages) != 1 {
		t.Fatalf("chunked found %d messages, want 1 (the NULL-dated row 616)", len(chunkedPage.Messages))
	}
	baselinePage, err := monolithicBodySearch(context.Background(), store, prepared)
	if err != nil {
		t.Fatalf("monolithicBodySearch() error = %v", err)
	}
	if len(chunkedPage.Messages) != len(baselinePage.Messages) {
		t.Fatalf("chunked = %d messages, monolithic = %d", len(chunkedPage.Messages), len(baselinePage.Messages))
	}
	for index := range chunkedPage.Messages {
		if !reflect.DeepEqual(chunkedPage.Messages[index], baselinePage.Messages[index]) {
			t.Fatalf("message %d differs: chunked %#v monolithic %#v",
				index, chunkedPage.Messages[index], baselinePage.Messages[index])
		}
	}
	if chunkedPage.Coverage != baselinePage.Coverage {
		t.Fatalf("coverage differs: chunked %#v monolithic %#v", chunkedPage.Coverage, baselinePage.Coverage)
	}
	if chunkedPage.NextCursor != baselinePage.NextCursor {
		t.Fatalf("cursor differs: chunked %q monolithic %q", chunkedPage.NextCursor, baselinePage.NextCursor)
	}
}

// The byte-budget stop must survive chunking: with more candidates than
// one chunk (512), budget exhaustion after progress stops the WHOLE scan.
// Row 616 lives in chunk 2; if the outer chunk loop kept running, its
// missing source would be attempted and counted.
func TestBodySearchBudgetBreakStopsChunkLoop(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	// Remove a chunk-2 source: 600 extras occupy rowIDs 104..703, ordered
	// date_received DESC (newest extra first). Chunk 1 holds the newest
	// 512 (rows 104..615); chunk 2 starts at row 616.
	location, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	base, err := store.messageBasePath(location, 616)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.Remove(base + ".emlx"); err != nil {
		t.Fatalf("remove chunk-2 source: %v", err)
	}
	firstPage, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(firstPage.Messages) != 1 {
		t.Fatalf("ListMessages() returned %d candidates, want the newest candidate", len(firstPage.Messages))
	}
	_, firstSource, err := store.openMessageSource(context.Background(), firstPage.Messages[0].Ref)
	if err != nil {
		t.Fatalf("open first candidate source: %v", err)
	}
	maximumBytes := firstSource.length
	if err := firstSource.Close(); err != nil {
		t.Fatalf("close first candidate source: %v", err)
	}
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 25,
		MaxBytes: maximumBytes, MaxMessages: 100000,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if len(page.Messages) != 1 || page.Coverage.Complete || page.NextCursor == "" {
		t.Fatalf("budget-limited scan = %#v, want one classified candidate and continuation", page)
	}
	if page.Coverage.ScannedMessages != 1 || page.Coverage.ScannedBytes != maximumBytes {
		t.Fatalf("scanned coverage = %+v, want one candidate and %d bytes", page.Coverage, maximumBytes)
	}
	cursor, err := mail.DecodeSearchCursor(page.NextCursor, query.Fingerprint)
	if err != nil || !cursor.Inclusive {
		t.Fatalf("DecodeSearchCursor() = %+v, %v; want inclusive budget boundary", cursor, err)
	}
	if page.Coverage.MissingSources != 0 {
		t.Fatalf("missing sources = %d; the outer chunk loop reached chunk 2 after the budget break",
			page.Coverage.MissingSources)
	}
}

func TestBudgetLimitedBodySearchRetriesSameCursorWithLargerBudget(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 3,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	messageRef := messageRefWithSubject(t, page.Messages, "Quarterly Report")
	_, source, err := store.openMessageSource(context.Background(), messageRef)
	if err != nil {
		t.Fatalf("openMessageSource() error = %v", err)
	}
	maxBytes := source.length
	if err := source.Close(); err != nil {
		t.Fatalf("closeMessageSource() error = %v", err)
	}
	inboxLocation, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	basePath, err := store.messageBasePath(inboxLocation, 102)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	oversizeBody := "needle beta " + strings.Repeat("y", int(maxBytes))
	oversizeSource := []byte(fmt.Sprintf(
		"From: Alice <alice@example.com>\r\nTo: Christopher <christopher@example.com>\r\nSubject: Test\r\nMessage-ID: <102@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		oversizeBody,
	))
	framed := append([]byte(fmt.Sprintf("%-10d\n", len(oversizeSource))), oversizeSource...)
	framed = append(framed, validPlistTrailer()...)
	if err := os.WriteFile(basePath+".emlx", framed, 0o600); err != nil {
		t.Fatalf("rewrite oversize fixture source: %v", err)
	}
	sourceBytes := int64(len(oversizeSource))
	requiredBytes, ok := roundSearchBudgetBytes(sourceBytes)
	if !ok || sourceBytes <= maxBytes {
		t.Fatalf("oversize source = %d bytes, want more than budget %d and a representable rounded budget", sourceBytes, maxBytes)
	}
	first, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 10, MaxBytes: maxBytes, MaxMessages: 3,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	firstPage, err := store.SearchMessages(context.Background(), first)
	if err != nil {
		t.Fatalf("SearchMessages(first) error = %v", err)
	}
	if len(firstPage.Messages) != 1 || firstPage.Messages[0].Summary.Subject != "Quarterly Report" {
		t.Fatalf("first page = %#v, want only the first match", firstPage)
	}
	if firstPage.Coverage.Complete || firstPage.NextCursor == "" {
		t.Fatalf("first page = %#v, want incomplete continuation", firstPage)
	}
	cursor, err := mail.DecodeSearchCursor(firstPage.NextCursor, first.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor() error = %v", err)
	}
	if cursor.RowID != 102 || !cursor.Inclusive {
		t.Fatalf("cursor = %+v, want inclusive blocked row 102", cursor)
	}
	if firstPage.Coverage.ScannedMessages != 1 || firstPage.Coverage.Complete {
		t.Fatalf("first page coverage = %+v, want only row 101 classified", firstPage.Coverage)
	}
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 10, MaxBytes: maxBytes, MaxMessages: 3,
		Cursor: firstPage.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	nextPage, err := store.SearchMessages(context.Background(), next)
	var requiredByteError interface{ RequiredBytes() int64 }
	if errorCodeForTest(err) != "search_budget_too_small" ||
		!errors.As(err, &requiredByteError) || requiredByteError.RequiredBytes() != requiredBytes ||
		len(nextPage.Messages) != 0 || nextPage.NextCursor != "" {
		t.Fatalf("SearchMessages(next) = page %#v, error %v; want terminal budget error requiring %d bytes",
			nextPage, err, requiredBytes)
	}
	if !strings.Contains(err.Error(), "retry the same search page") || !strings.Contains(err.Error(), "--max-scan-bytes") || !strings.Contains(err.Error(), "retaining --cursor") {
		t.Fatalf("budget error guidance = %q", err)
	}

	cursorValue := firstPage.NextCursor
	subjects := []string{firstPage.Messages[0].Summary.Subject}
	firstRef, err := mailref.DecodeMessage(firstPage.Messages[0].Summary.Ref)
	if err != nil {
		t.Fatal(err)
	}
	rowIDs := []string{firstRef.LibraryID}
	var finalPage mail.SearchPage
	for pageNumber := range 4 {
		resumed, err := mail.PrepareQuery(mail.Query{
			MailboxRef: inboxRef, Text: "needle", Limit: 1,
			MaxBytes: requiredBytes, MaxMessages: 4, Cursor: cursorValue,
		})
		if err != nil {
			t.Fatalf("PrepareQuery(resume page %d) error = %v", pageNumber+1, err)
		}
		finalPage, err = store.SearchMessages(context.Background(), resumed)
		if err != nil {
			t.Fatalf("SearchMessages(resume page %d) error = %v", pageNumber+1, err)
		}
		for _, message := range finalPage.Messages {
			subjects = append(subjects, message.Summary.Subject)
			ref, err := mailref.DecodeMessage(message.Summary.Ref)
			if err != nil {
				t.Fatal(err)
			}
			rowIDs = append(rowIDs, ref.LibraryID)
		}
		cursorValue = finalPage.NextCursor
		if cursorValue == "" {
			break
		}
	}
	if cursorValue != "" || fmt.Sprint(subjects) != "[Quarterly Report Status Update]" || !finalPage.Coverage.Complete {
		t.Fatalf("resumed pagination subjects=%v cursor=%t coverage=%+v",
			subjects, cursorValue != "", finalPage.Coverage)
	}
	assertSearchRowIDs(t, rowIDs, []string{"101", "102"})
}

func TestCandidateLimitedBodySearchResumesWithoutMatches(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	first, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "does-not-exist", Limit: 10, MaxMessages: 2,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	firstPage, err := store.SearchMessages(context.Background(), first)
	if err != nil {
		t.Fatalf("SearchMessages(first) error = %v", err)
	}
	if len(firstPage.Messages) != 0 || firstPage.Coverage.Complete || firstPage.NextCursor == "" {
		t.Fatalf("first page = %#v, want incomplete cursor with zero matches", firstPage)
	}
	cursor, err := mail.DecodeSearchCursor(firstPage.NextCursor, first.Fingerprint)
	if err != nil {
		t.Fatalf("DecodeSearchCursor() error = %v", err)
	}
	if cursor.RowID != 102 {
		t.Fatalf("cursor row = %d, want candidate-limit boundary row 102", cursor.RowID)
	}
	next, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "does-not-exist", Limit: 10, MaxMessages: 2,
		Cursor: firstPage.NextCursor,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(next) error = %v", err)
	}
	nextPage, err := store.SearchMessages(context.Background(), next)
	if err != nil {
		t.Fatalf("SearchMessages(next) error = %v", err)
	}
	if len(nextPage.Messages) != 0 || !nextPage.Coverage.Complete || nextPage.NextCursor != "" {
		t.Fatalf("next page = %#v, want complete empty final page", nextPage)
	}
}

func TestByteLimitedBodySearchReturnsTerminalErrorForFirstCandidate(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	listed, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: inboxRef, Limit: 3,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	messageRef := messageRefWithSubject(t, listed.Messages, "Quarterly Report")
	_, source, err := store.openMessageSource(context.Background(), messageRef)
	if err != nil {
		t.Fatalf("openMessageSource() error = %v", err)
	}
	sourceBytes := source.length
	if err := source.Close(); err != nil {
		t.Fatalf("closeMessageSource() error = %v", err)
	}
	requiredBytes, ok := roundSearchBudgetBytes(sourceBytes)
	if !ok {
		t.Fatalf("source size %d cannot be rounded", sourceBytes)
	}
	first, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 10, MaxBytes: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(first) error = %v", err)
	}
	firstPage, err := store.SearchMessages(context.Background(), first)
	var requiredByteError interface{ RequiredBytes() int64 }
	if errorCodeForTest(err) != "search_budget_too_small" ||
		!errors.As(err, &requiredByteError) || requiredByteError.RequiredBytes() != requiredBytes ||
		len(firstPage.Messages) != 0 || firstPage.NextCursor != "" {
		t.Fatalf("SearchMessages(first) = page %#v, error %v; want terminal budget error requiring %d bytes",
			firstPage, err, requiredBytes)
	}
	if !strings.Contains(err.Error(), "retry the same search page") || !strings.Contains(err.Error(), "--max-scan-bytes") || !strings.Contains(err.Error(), "retaining --cursor when supplied") {
		t.Fatalf("budget error guidance = %q", err)
	}
}

func TestRoundSearchBudgetBytes(t *testing.T) {
	const binaryMiB = int64(1 << 20)
	const maxInt64 = int64(^uint64(0) >> 1)
	tests := []struct {
		name  string
		input int64
		want  int64
		ok    bool
	}{
		{name: "zero", input: 0, want: 0, ok: true},
		{name: "round up", input: 1, want: binaryMiB, ok: true},
		{name: "exact MiB", input: binaryMiB, want: binaryMiB, ok: true},
		{name: "next MiB", input: binaryMiB + 1, want: 2 * binaryMiB, ok: true},
		{name: "overflow", input: maxInt64, ok: false},
		{name: "negative", input: -1, ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := roundSearchBudgetBytes(test.input)
			if got != test.want || ok != test.ok {
				t.Fatalf("roundSearchBudgetBytes(%d) = %d, %t; want %d, %t", test.input, got, ok, test.want, test.ok)
			}
		})
	}
}

// The candidate stream yields strictly-descending (date_received, ROWID)
// tuples: a max-messages bound that cuts mid-corpus keeps the covered
// prefix and reports incomplete, while a one-row lookahead proves an exact
// boundary without running the optional candidate-count query.
func TestBodySearchChunkRespectsMaxMessagesBound(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	// Fixture corpus: 3 needle candidates. Bound at 3 == total: complete.
	exact, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 25, MaxMessages: 3,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), exact)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if page.Coverage.CandidateMessages != 3 || !page.Coverage.CandidateMessagesExact {
		t.Fatalf("candidates = %d, want 3", page.Coverage.CandidateMessages)
	}
	if !page.Coverage.Complete {
		t.Fatalf("exact boundary (total == max) must stay complete: %#v", page.Coverage)
	}

	// Bound at 2 < 3: truncated, incomplete.
	cut, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 25, MaxMessages: 2,
	})
	if err != nil {
		t.Fatalf("PrepareQuery(cut) error = %v", err)
	}
	cutPage, err := store.SearchMessages(context.Background(), cut)
	if err != nil {
		t.Fatalf("SearchMessages(cut) error = %v", err)
	}
	if cutPage.Coverage.CandidateMessages < cutPage.Coverage.ScannedMessages+cutPage.Coverage.CatalogProvenMessages {
		t.Fatalf("coverage counts exceed candidates: %#v", cutPage.Coverage)
	}
	if cutPage.Coverage.CandidateMessagesExact || cutPage.Coverage.Complete {
		t.Fatalf("bound of 2 over 3 candidates must be incomplete: %#v", cutPage.Coverage)
	}
}

func TestBodySearchCandidateCountIsExplicitAndBounded(t *testing.T) {
	tests := []struct {
		name           string
		exactCount     bool
		maxMessages    int
		wantCode       string
		wantQueries    int64
		wantCandidates int
		wantExact      bool
	}{
		{
			name: "default derives a lower bound", maxMessages: 2,
			wantCandidates: 3,
		},
		{
			name: "explicit exact count succeeds within bound", exactCount: true, maxMessages: 3,
			wantQueries: 1, wantCandidates: 3, wantExact: true,
		},
		{
			name: "explicit exact count fails above bound", exactCount: true, maxMessages: 2,
			wantCode: "search_count_limit_exceeded", wantQueries: 1,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, inboxRef := newSearchFixture(t)
			closeTestResource(t, store, "test store")
			prepared, err := mail.PrepareQuery(mail.Query{
				MailboxRef: inboxRef, Text: "needle", Limit: 25,
				MaxMessages: test.maxMessages, ExactCount: test.exactCount,
			})
			if err != nil {
				t.Fatalf("PrepareQuery() error = %v", err)
			}
			page, err := store.SearchMessages(context.Background(), prepared)
			if test.wantCode != "" {
				if errorCodeForTest(err) != test.wantCode {
					t.Fatalf("SearchMessages() error = %v, want %s", err, test.wantCode)
				}
			} else if err != nil {
				t.Fatalf("SearchMessages() error = %v", err)
			}
			if got := store.searchCandidateCountQueries.Load(); got != test.wantQueries {
				t.Fatalf("candidate count queries = %d, want %d", got, test.wantQueries)
			}
			if test.wantCode == "" &&
				(page.Coverage.CandidateMessages != test.wantCandidates ||
					page.Coverage.CandidateMessagesExact != test.wantExact) {
				t.Fatalf("coverage = %+v, want candidates=%d exact=%t", page.Coverage, test.wantCandidates, test.wantExact)
			}
		})
	}
}

func TestSnippetForDoesNotSplitUTF8(t *testing.T) {
	t.Parallel()
	value := strings.Repeat("ä", maximumSnippetRunes+20)
	got := snippetFor(value, "")
	if !utf8.ValidString(got) {
		t.Fatalf("snippetFor() returned invalid UTF-8: %q", got)
	}
	if want := strings.Repeat("ä", maximumSnippetRunes) + "…"; got != want {
		t.Fatalf("snippetFor() = %q, want %q", got, want)
	}
}

func TestSnippetForTracksUnicodeCaseFoldRuneOffsets(t *testing.T) {
	t.Parallel()
	value := strings.Repeat("K", 100) + " target " + strings.Repeat("z", 300)
	collapsed := collapseSearchText(value)
	runes := []rune(collapsed)
	start := 101 - maximumSnippetRunes/3
	want := "…" + string(runes[start:start+maximumSnippetRunes]) + "…"
	if got := snippetFor(value, "TARGET"); got != want {
		t.Fatalf("snippetFor() = %q, want %q", got, want)
	}
}

func TestBuildSearchTextIsDeterministicAndCollapsed(t *testing.T) {
	t.Parallel()
	item := messageRecord{
		Subject: "  Subject\tline ", SenderName: "Alice", SenderAddress: "alice@example.com",
		SummaryText: "summary\ntext",
	}
	document := mimeDocument{
		To:      []mail.Recipient{{Name: "Bob", Address: "bob@example.com"}},
		CC:      []mail.Recipient{{Address: "cc@example.com"}},
		Content: "body\u00a0 text",
		Parts: map[string]mimePart{
			"2": {Name: "zeta.pdf"},
			"1": {Name: "alpha.txt"},
		},
	}
	want := "Subject line Alice alice@example.com summary text Bob bob@example.com " +
		"cc@example.com alpha.txt zeta.pdf body text"
	if got := buildSearchText(item, document); got != want {
		t.Fatalf("buildSearchText() = %q, want %q", got, want)
	}
}

func TestSearchTextDropsInvisibleFormatCharacters(t *testing.T) {
	t.Parallel()
	soft, zeroWidth, joiner, wordJoiner, bom, grapheme := string(rune(0x00AD)), string(rune(0x200B)), string(rune(0x200C))+string(rune(0x200D)), string(rune(0x2060)), string(rune(0xFEFF)), string(rune(0x034F))
	invisible := "in" + soft + "voice " + zeroWidth + "pre" + joiner + "header" + wordJoiner + " " + bom + "end" + grapheme
	item := messageRecord{SummaryText: invisible}
	document := mimeDocument{Content: "body in" + soft + "voice text"}
	got := buildSearchText(item, document)
	if strings.ContainsAny(got, soft+zeroWidth+joiner+wordJoiner+bom+grapheme) {
		t.Fatalf("buildSearchText() kept invisible characters: %q", got)
	}
	if want := "invoice preheader end body invoice text"; got != want {
		t.Fatalf("buildSearchText() = %q, want %q", got, want)
	}
	if got := collapseSearchText("a" + soft + "b " + zeroWidth + "c"); got != "ab c" {
		t.Fatalf("collapseSearchText() = %q, want %q", got, "ab c")
	}
	representations := buildSearchTextRepresentations(item, document)
	if matched, _ := containsAllFoldedSearchTerms(representations.folded, []string{"invoice"}); !matched {
		t.Fatal("a word split by a soft hyphen must match its plain spelling")
	}
}

func TestSnippetPrefersBodyContextOverHeaderText(t *testing.T) {
	t.Parallel()
	item := messageRecord{Subject: "Receipt", SenderName: "Billing", SenderAddress: "invoice+statements@example.com"}
	document := mimeDocument{Content: "Thanks for your order. The invoice number is 42 and it is paid."}
	representations := buildSearchTextRepresentations(item, document)
	got := snippetForMatch(&representations, "invoice")
	if !strings.Contains(got, "invoice number is 42") || strings.Contains(got, "Billing") {
		t.Fatalf("snippet = %q, want body context", got)
	}
	headerOnly := snippetForMatch(&representations, "statements")
	if !strings.Contains(headerOnly, "statements@example.com") {
		t.Fatalf("header-only hit snippet = %q, want the header text", headerOnly)
	}
}

func TestSearchAndFilterAcceptMailboxRolesLikeList(t *testing.T) {
	t.Parallel()
	fixture := createSearchFixtureData(t, 0, true)
	store, err := Open(context.Background(), Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs})
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, store, "role selector fixture store")
	byRef, err := store.SearchMessages(context.Background(), mustPrepareQuery(t, mail.Query{MailboxRef: fixture.inboxRef, Limit: 10}))
	if err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{"inbox", "INBOX"} {
		byRole, err := store.SearchMessages(context.Background(), mustPrepareQuery(t,
			mail.Query{MailboxRef: selector, AccountRef: fixture.accountRef, Limit: 10}))
		if err != nil {
			t.Fatalf("selector %q: %v", selector, err)
		}
		if len(byRole.Messages) == 0 || len(byRole.Messages) != len(byRef.Messages) {
			t.Fatalf("selector %q returned %d rows, ref returned %d", selector, len(byRole.Messages), len(byRef.Messages))
		}
		// Without --account the role covers the inbox of every account.
		acrossAccounts, err := store.SearchMessages(context.Background(), mustPrepareQuery(t, mail.Query{MailboxRef: selector, Limit: 10}))
		if err != nil {
			t.Fatalf("selector %q across accounts: %v", selector, err)
		}
		unified, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(acrossAccounts.Messages) != len(unified.Messages) || len(acrossAccounts.Messages) < len(byRole.Messages) {
			t.Fatalf("selector %q across accounts returned %d rows, the unified inbox has %d, one account has %d",
				selector, len(acrossAccounts.Messages), len(unified.Messages), len(byRole.Messages))
		}
	}
	if _, err := store.SearchMessages(context.Background(), mustPrepareQuery(t, mail.Query{MailboxRef: "No/Such/Folder", Limit: 10})); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown selector error = %v, want not_found", err)
	}
}

func TestUnifiedSearchBindsResultsToTheSelectedMailboxLikeList(t *testing.T) {
	t.Parallel()
	// Message 101 lives physically in Archive and carries an INBOX label; a
	// second account makes "inbox" a multi-account selection.
	fixture := createSearchFixtureData(t, 0, true)
	store, err := Open(context.Background(), Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs})
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, store, "unified search binding fixture store")
	// Across accounts, list shows the unified inbox (no selector).
	listed, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	// Subjects are unique in this fixture.
	listedBySubject := make(map[string]mail.MessageSummary, len(listed.Messages))
	for _, message := range listed.Messages {
		listedBySubject[message.Subject] = message
	}
	withAttachment := true
	for name, query := range map[string]mail.Query{
		"metadata":    {MailboxRef: "inbox", Limit: 10},
		"source scan": {MailboxRef: "inbox", HasAttachment: &withAttachment, Limit: 10},
	} {
		page, err := store.SearchMessages(context.Background(), mustPrepareQuery(t, query))
		if err != nil {
			t.Fatalf("%s search: %v", name, err)
		}
		labeled := false
		for _, result := range page.Messages {
			want, found := listedBySubject[result.Summary.Subject]
			if !found || result.Summary.Ref != want.Ref || result.Summary.MailboxRef != want.MailboxRef {
				t.Fatalf("%s search bound %q to %s/%s, list bound it to %s/%s",
					name, result.Summary.Subject, result.Summary.Ref, result.Summary.MailboxRef, want.Ref, want.MailboxRef)
			}
			if result.Summary.MailboxRef != fixture.inboxRef {
				continue
			}
			labeled = labeled || result.Summary.Subject == "Quarterly Report"
			message, err := store.GetMessage(context.Background(), result.Summary.Ref)
			if err != nil || message.Summary.MailboxRef != fixture.inboxRef {
				t.Fatalf("%s follow-up read of %s = %s, %v; want the selected inbox", name, result.Summary.Ref, message.Summary.MailboxRef, err)
			}
		}
		if !labeled {
			t.Fatalf("%s search did not return the Archive message labeled INBOX in the inbox binding: %+v", name, page.Messages)
		}
	}
}

func mustPrepareQuery(t *testing.T, query mail.Query) mail.PreparedQuery {
	t.Helper()
	prepared, err := mail.PrepareQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func TestNormalizedSearchTermsDeduplicates(t *testing.T) {
	t.Parallel()
	got := normalizedSearchTerms(" Alpha beta ALPHA beta gamma ")
	want := []string{"alpha", "beta", "gamma"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("normalizedSearchTerms() = %v, want %v", got, want)
	}
}

func TestNormalizedSearchTermsOnePassTokenization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "ascii lowercase", input: "Hello WORLD", want: []string{"hello", "world"}},
		{name: "unicode lowercase", input: "Café Ünïcode", want: []string{"café", "ünïcode"}},
		{name: "decomposed accent", input: "Cafe\u0301", want: []string{"café"}},
		{name: "german casing", input: "ÜBERTRAGUNG", want: []string{"übertragung"}},
		{name: "greek casing", input: "ΜΗΝΥΜΑ", want: []string{"μηνυμα"}},
		{name: "non-latin text", input: "ПРИВЕТ 世界", want: []string{"привет", "世界"}},
		{name: "tabs and newlines", input: "alpha\tbeta\ngamma", want: []string{"alpha", "beta", "gamma"}},
		{name: "multiple whitespace", input: "  a   b  ", want: []string{"a", "b"}},
		{name: "empty", input: "", want: []string{}},
		{name: "only whitespace", input: "   \t\n  ", want: []string{}},
		{name: "single token", input: "solo", want: []string{"solo"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := normalizedSearchTerms(test.input)
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("normalizedSearchTerms(%q) = %v, want %v", test.input, got, test.want)
			}
		})
	}
}

func TestBuildLoweredSearchTextMatchesCaseInsensitive(t *testing.T) {
	t.Parallel()
	item := messageRecord{
		Subject: "Cafe\u0301 Übertragung Quarterly REPORT", SenderName: "Alice", SenderAddress: "ALICE@EXAMPLE.COM",
	}
	document := mimeDocument{
		Content: "Body TEXT Here",
		Parts: map[string]mimePart{
			"1": {Name: "ÜBER.PDF"},
		},
	}
	lowered := buildLoweredSearchText(item, document)
	if !strings.Contains(lowered, "café übertragung") {
		t.Fatalf("lowered text missing normalized accent: %q", lowered)
	}
	if !strings.Contains(lowered, "übertragung quarterly report") {
		t.Fatalf("lowered text missing Unicode-folded subject: %q", lowered)
	}
	if !strings.Contains(lowered, "quarterly report") {
		t.Fatalf("lowered text missing folded subject: %q", lowered)
	}
	if !strings.Contains(lowered, "alice@example.com") {
		t.Fatalf("lowered text missing folded address: %q", lowered)
	}
	if !strings.Contains(lowered, "body text here") {
		t.Fatalf("lowered text missing folded body: %q", lowered)
	}
	if !strings.Contains(lowered, "über.pdf") {
		t.Fatalf("lowered text missing Unicode-folded attachment name: %q", lowered)
	}
	// Verify it's actually lowered, not original case.
	if strings.Contains(lowered, "REPORT") || strings.Contains(lowered, "ALICE") {
		t.Fatalf("lowered text still contains uppercase: %q", lowered)
	}
}

func TestSearchTextRepresentationsShareAttachmentOrderAndOffsets(t *testing.T) {
	t.Parallel()
	item := messageRecord{}
	document := mimeDocument{
		Parts: map[string]mimePart{
			"2": {Name: "zeta.txt"},
			"1": {Name: "alpha.txt"},
		},
	}
	representations := buildSearchTextRepresentations(item, document)
	if representations.original != "alpha.txt zeta.txt" {
		t.Fatalf("original search text = %q, want sorted attachment names", representations.original)
	}
	if representations.folded != representations.original {
		t.Fatalf("folded search text = %q, want same order as original", representations.folded)
	}
	matched, term := containsAllFoldedSearchTerms(representations.folded, []string{"zeta"})
	if !matched || term != "zeta" {
		t.Fatalf("containsAllFoldedSearchTerms() = %v, %q; want true, zeta", matched, term)
	}
	if got := snippetForSearchText(&representations, term); got != representations.original {
		t.Fatalf("attachment snippet = %q, want %q", got, representations.original)
	}
}

func TestSearchTextRepresentationsUseImplicitIdentityOffsets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		original string
		folded   string
	}{
		{name: "unchanged ascii", original: "alpha target omega", folded: "alpha target omega"},
		{name: "simple lowercase", original: "ÄBC target", folded: "äbc target"},
		{name: "sharp s", original: "Straße target", folded: "straße target"},
		{name: "non-BMP", original: "😀 TARGET", folded: "😀 target"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			representations := newSearchTextRepresentations(test.original)
			if representations.folded != test.folded {
				t.Fatalf("folded text = %q, want %q", representations.folded, test.folded)
			}
			if representations.foldedRuneBoundaries != nil {
				t.Fatalf("identity boundary map = %#v, want nil", representations.foldedRuneBoundaries)
			}
			for _, boundary := range []int{0, 1, utf8.RuneCountInString(test.folded)} {
				if got := originalRuneBoundary(representations.foldedRuneBoundaries, boundary); got != boundary {
					t.Fatalf("originalRuneBoundary(%d) = %d, want identity", boundary, got)
				}
			}
		})
	}
}

func TestSearchTextRepresentationsRetainChangedOffsets(t *testing.T) {
	t.Parallel()
	representations := newSearchTextRepresentations("prefix Cafe\u0301 target suffix")
	if representations.foldedRuneBoundaries != nil {
		t.Fatal("changed normalization eagerly built a boundary map")
	}
	if got := snippetForSearchText(&representations, "TARGET"); !strings.Contains(got, "Cafe\u0301 target") && !strings.Contains(got, "Café target") {
		t.Fatalf("snippetForSearchText() = %q, want target context", got)
	}
	if representations.foldedRuneBoundaries == nil {
		t.Fatal("changed normalization did not build a boundary map for the snippet")
	}
}

func TestSnippetForMapsNormalizedRuneOffsets(t *testing.T) {
	t.Parallel()
	value := strings.Repeat("x", 100) + " Cafe\u0301 target " + strings.Repeat("z", 300)
	got := snippetFor(value, "TARGET")
	if !strings.Contains(got, "Cafe\u0301 target") && !strings.Contains(got, "Café target") {
		t.Fatalf("snippetFor() = %q, want normalized target context", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("snippetFor() returned invalid UTF-8: %q", got)
	}
}

func TestSearchPlanUsesUnicodeFoldFunction(t *testing.T) {
	t.Parallel()
	store, _ := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	prepared, err := mail.PrepareQuery(mail.Query{
		Subject: "ÜBER", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	plan, empty, err := store.prepareSearchPlan(context.Background(), prepared)
	if err != nil || empty {
		t.Fatalf("prepareSearchPlan() = empty %v, error %v", empty, err)
	}
	if !strings.Contains(plan.fromWhereSQL, searchFoldSQLName) {
		t.Fatalf("search plan = %q, want %s SQL function", plan.fromWhereSQL, searchFoldSQLName)
	}
	var matched bool
	err = store.database.QueryRowContext(
		context.Background(),
		"SELECT "+searchFoldSQL("?")+" LIKE "+searchFoldSQL("?")+" ESCAPE '\\'",
		"%über%", "%ÜBER%",
	).Scan(&matched)
	if err != nil {
		t.Fatalf("Unicode fold SQL query error = %v", err)
	}
	if !matched {
		t.Fatal("Unicode fold SQL query = false, want true")
	}
}

func TestBodySearchUsesUnicodeFoldedMetadataAndContent(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	writeFixtureEMLX(t, store, 101, "imap://"+testAccountID+"/%5BGmail%5D/All", []byte(
		"From: Alice <alice@example.com>\r\n"+
			"Subject: Cafe\u0301\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nÜbertragung\r\n",
	))
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "ÜBER", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil {
		t.Fatalf("SearchMessages() error = %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Summary.Subject != "Quarterly Report" {
		t.Fatalf("SearchMessages() = %#v, want message 101", page)
	}
}

func TestBodySearchDoesNotOpenCandidatesBeyondSmallResultWindow(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 12)
	closeTestResource(t, store, "test store")
	location, err := parseMailboxURL("imap://" + testAccountID + "/INBOX")
	if err != nil {
		t.Fatalf("parseMailboxURL() error = %v", err)
	}
	unsafeBase, err := store.messageBasePath(location, 106)
	if err != nil {
		t.Fatalf("messageBasePath() error = %v", err)
	}
	if err := os.Remove(unsafeBase + ".emlx"); err != nil {
		t.Fatalf("remove fixture source: %v", err)
	}
	if err := os.Symlink("missing.emlx", unsafeBase+".emlx"); err != nil {
		t.Fatalf("create unsafe fixture source: %v", err)
	}
	query, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), query)
	if err != nil || len(page.Messages) != 1 || page.NextCursor == "" {
		t.Fatalf("SearchMessages() = %#v, error = %v", page, err)
	}
}

func TestBodySearchStopsLoadingAfterFullPage(t *testing.T) {
	t.Parallel()
	// The newest candidate matches, while the fixture contains 603 rows.
	// Only the small initial prefix should be loaded for a one-result page.
	const firstChunk = 32
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	prepared, err := mail.PrepareQuery(mail.Query{
		MailboxRef: inboxRef, Text: "needle", Limit: 1,
	})
	if err != nil {
		t.Fatalf("PrepareQuery() error = %v", err)
	}
	page, err := store.SearchMessages(context.Background(), prepared)
	if err != nil || len(page.Messages) != 1 || page.NextCursor == "" {
		t.Fatalf("SearchMessages() = %#v, error = %v", page, err)
	}
	if got := store.searchCandidateRowsLoaded.Load(); got != firstChunk {
		t.Fatalf("candidate rows loaded = %d, want first chunk size %d", got, firstChunk)
	}
	if page.Coverage.CandidateMessages != firstChunk || page.Coverage.CandidateMessagesExact || page.Coverage.Complete {
		t.Fatalf("coverage = %#v, want the loaded lower-bound prefix", page.Coverage)
	}
}

func TestBodySearchPaginationPreservesSparseChunkBoundaryMatches(t *testing.T) {
	t.Parallel()
	// With limit 1, rows 135 and 136 straddle the first 32-row chunk.
	// The earlier hit exercises the one-row lookahead at the boundary.
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	for _, rowID := range []int64{135, 136, 703} {
		writeFixtureEMLX(t, store, rowID, "imap://"+testAccountID+"/INBOX", sentFixtureSource(rowID, sentMessageFixture{
			Body: "needle sparse",
		}))
	}
	paginated := collectBodySearchRowIDs(t, store, inboxRef, "needle sparse", 1)
	complete := collectBodySearchRowIDs(t, store, inboxRef, "needle sparse", 25)
	want := []string{"135", "136", "703"}
	assertSearchRowIDs(t, paginated, want)
	assertSearchRowIDs(t, complete, want)
}

func TestBodySearchDensePaginationPreservesOrder(t *testing.T) {
	t.Parallel()
	store, inboxRef := newSearchFixture(t, 600)
	closeTestResource(t, store, "test store")
	got := collectBodySearchRowIDs(t, store, inboxRef, "needle", 25)
	want := make([]string, 0, 602)
	for rowID := int64(104); rowID <= 703; rowID++ {
		want = append(want, fmt.Sprintf("%d", rowID))
	}
	want = append(want, "101", "102")
	assertSearchRowIDs(t, got, want)
}

func collectBodySearchRowIDs(t testing.TB, store *Store, mailboxRef, text string, limit int) []string {
	t.Helper()
	var rowIDs []string
	cursor := ""
	for pageNumber := range 1000 {
		prepared, err := mail.PrepareQuery(mail.Query{
			MailboxRef: mailboxRef, Text: text, Limit: limit, Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("PrepareQuery(page %d) error = %v", pageNumber, err)
		}
		page, err := store.SearchMessages(context.Background(), prepared)
		if err != nil {
			t.Fatalf("SearchMessages(page %d) error = %v", pageNumber, err)
		}
		for _, message := range page.Messages {
			ref, err := mailref.DecodeMessage(message.Summary.Ref)
			if err != nil {
				t.Fatalf("DecodeMessage(page %d) error = %v", pageNumber, err)
			}
			rowIDs = append(rowIDs, ref.LibraryID)
		}
		if page.NextCursor == "" {
			if !page.Coverage.Complete {
				t.Fatalf("final page %d coverage = %#v, want complete", pageNumber, page.Coverage)
			}
			return rowIDs
		}
		if page.NextCursor == cursor {
			t.Fatalf("page %d repeated cursor %q", pageNumber, cursor)
		}
		cursor = page.NextCursor
	}
	t.Fatal("body search pagination did not terminate")
	return nil
}

func assertSearchRowIDs(t testing.TB, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("search rows = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("search row %d = %q, want %q (all rows: %v)", index, got[index], want[index], got)
		}
	}
}

func newSearchFixture(t testing.TB, extraMessages ...int) (*Store, string) {
	t.Helper()
	extraCount := 0
	if len(extraMessages) > 1 || len(extraMessages) == 1 && extraMessages[0] < 0 {
		t.Fatal("newSearchFixture() accepts at most one non-negative extra-message count")
	}
	if len(extraMessages) == 1 {
		extraCount = extraMessages[0]
	}
	fixture := createSearchFixtureData(t, extraCount, false)
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	return store, fixture.inboxRef
}

type searchFixtureData struct {
	mailRoot          string
	activeAccountURLs []string
	accountRef        string
	inboxRef          string
	messageCount      int
	indexBytes        int64
	sourceBytes       int64
}

const generatedStoreFixtureMessageCount = 600

func createSearchFixtureData(t testing.TB, extraCount int, includeSecondAccount bool) searchFixtureData {
	t.Helper()
	if extraCount < 0 {
		t.Fatal("createSearchFixtureData() requires a non-negative extra-message count")
	}
	root := t.TempDir()
	mailRoot := filepath.Join(root, "Mail")
	versionRoot := filepath.Join(mailRoot, "V10")
	mailData := filepath.Join(versionRoot, "MailData")
	if err := os.MkdirAll(mailData, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	databasePath := filepath.Join(mailData, envelopeIndexName)
	writer := openTestWriter(t, databasePath)
	createTestSchema(t, writer, "")
	archiveURL := "imap://" + testAccountID + "/%5BGmail%5D/All"
	inboxCount := 3
	if includeSecondAccount {
		archiveURL = "imap://" + testAccountID + "/Archive"
		inboxCount = extraCount + 2
	}
	statements := []string{
		fmt.Sprintf(`INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source) VALUES (1,'imap://%s/INBOX',%d,0,0,1)`, testAccountID, inboxCount),
		fmt.Sprintf(`INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source) VALUES (2,'%s',1,0,0,1)`, archiveURL),
		`INSERT INTO addresses(ROWID,address,comment) VALUES (1,'alice@example.com','Alice')`,
		`INSERT INTO addresses(ROWID,address,comment) VALUES (2,'christopher@example.com','Christopher')`,
		`INSERT INTO subjects(ROWID,subject) VALUES (1,'Quarterly Report'),(2,'Status Update'),(3,'Noise')`,
		`INSERT INTO summaries(ROWID,summary) VALUES (1,'report summary'),(2,'status summary'),(3,'noise summary')`,
		`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (101,1001,2001,1,1,1,300,300,2,0,0,1,0,100,1,0,300,0)`,
		`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (102,1002,2002,1,2,2,200,200,1,0,1,0,0,100,2,0,200,0)`,
		`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (103,1003,2003,1,3,3,100,100,1,0,1,0,0,100,3,0,100,0)`,
		`INSERT INTO labels(message_id,mailbox_id) VALUES (101,1)`,
		`INSERT INTO recipients(message,address,type,position) VALUES (101,2,0,0),(102,2,0,0),(103,2,0,0)`,
		`INSERT INTO attachments(message,attachment_id,name) VALUES (101,'2','invoice.pdf')`,
	}
	if includeSecondAccount {
		statements = append(statements, fmt.Sprintf(
			`INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source) VALUES (3,'imap://%s/INBOX',0,0,0,1)`,
			secondaryCatalogAccountID,
		))
	}
	for _, statement := range statements {
		if _, err := writer.Exec(statement); err != nil {
			closeTestResourceNow(t, writer, "fixture database")
			t.Fatalf("execute fixture statement: %v", err)
		}
	}
	for index := range extraCount {
		rowID := int64(104 + index)
		received := int64(1000 - index)
		_, err := writer.Exec(
			`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			rowID, 1000+rowID, 2000+rowID, 1, 2, 2, received, received, 1,
			0, 1, 0, 0, 100, rowID, 0, received, 0,
		)
		if err != nil {
			closeTestResourceNow(t, writer, "fixture database")
			t.Fatalf("insert extra fixture message: %v", err)
		}
		if _, err := writer.Exec(
			`INSERT INTO recipients(message,address,type,position) VALUES (?,2,0,0)`, rowID,
		); err != nil {
			closeTestResourceNow(t, writer, "fixture database")
			t.Fatalf("insert extra fixture recipient: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close fixture database: %v", err)
	}
	if includeSecondAccount {
		accountCaches := []struct {
			accountID string
			cache     string
		}{
			{
				accountID: testAccountID,
				cache: `<?xml version="1.0"?><plist version="1.0"><dict><key>mboxes</key><dict>` +
					`<key>INBOX</key><dict><key>MailboxPathComponent</key><string>INBOX</string><key>IMAPMailboxChildren</key><dict/></dict>` +
					`<key>Archive</key><dict><key>MailboxPathComponent</key><string>Archive</string><key>IMAPMailboxChildren</key><dict/></dict>` +
					`</dict></dict></plist>`,
			},
			{
				accountID: secondaryCatalogAccountID,
				cache: `<?xml version="1.0"?><plist version="1.0"><dict><key>mboxes</key><dict>` +
					`<key>INBOX</key><dict><key>MailboxPathComponent</key><string>INBOX</string><key>IMAPMailboxChildren</key><dict/></dict>` +
					`</dict></dict></plist>`,
			},
		}
		for _, account := range accountCaches {
			accountRoot := filepath.Join(versionRoot, account.accountID)
			if err := os.MkdirAll(accountRoot, 0o700); err != nil {
				t.Fatalf("create mailbox cache directory: %v", err)
			}
			if err := os.WriteFile(filepath.Join(accountRoot, ".mboxCache.plist"), []byte(account.cache), 0o600); err != nil {
				t.Fatalf("write mailbox cache: %v", err)
			}
		}
	}
	pathStore := &Store{versionRoot: versionRoot, storeUUID: testAccountID}
	locations := map[int64]string{101: "imap://" + testAccountID + "/%5BGmail%5D/All", 102: "imap://" + testAccountID + "/INBOX", 103: "imap://" + testAccountID + "/INBOX"}
	if includeSecondAccount {
		locations[101] = archiveURL
	}
	var sourceBytes int64
	bodies := map[int64]string{
		101: "needle alpha " + strings.Repeat("x", 512),
		102: "needle beta",
		103: "ordinary content",
	}
	for index := range extraCount {
		rowID := int64(104 + index)
		locations[rowID] = "imap://" + testAccountID + "/INBOX"
		bodies[rowID] = fmt.Sprintf("needle extra %d", index)
	}
	for rowID, mailboxURL := range locations {
		location, err := parseMailboxURL(mailboxURL)
		if err != nil {
			t.Fatalf("parseMailboxURL() error = %v", err)
		}
		base, err := pathStore.messageBasePath(location, rowID)
		if err != nil {
			t.Fatalf("messageBasePath() error = %v", err)
		}
		if err := os.MkdirAll(filepath.Dir(base), 0o700); err != nil {
			t.Fatalf("MkdirAll(message) error = %v", err)
		}
		source := []byte(fmt.Sprintf(
			"From: Alice <alice@example.com>\r\nTo: Christopher <christopher@example.com>\r\nSubject: Test\r\nMessage-ID: <%d@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
			rowID, bodies[rowID],
		))
		framed := append([]byte(fmt.Sprintf("%-10d\n", len(source))), source...)
		framed = append(framed, validPlistTrailer()...)
		if err := os.WriteFile(base+".emlx", framed, 0o600); err != nil {
			t.Fatalf("WriteFile(message) error = %v", err)
		}
		sourceBytes += int64(len(framed))
	}
	inboxRef, err := mailref.EncodeMailbox(testAccountID, []string{"INBOX"})
	if err != nil {
		t.Fatalf("EncodeMailbox() error = %v", err)
	}
	accountRef, err := mailref.EncodeAccount(testAccountID)
	if err != nil {
		t.Fatalf("EncodeAccount() error = %v", err)
	}
	indexInfo, err := os.Stat(databasePath)
	if err != nil {
		t.Fatalf("stat fixture database: %v", err)
	}
	activeAccountURLs := []string{"imap://" + testAccountID + "/"}
	if includeSecondAccount {
		activeAccountURLs = append(activeAccountURLs, "imap://"+secondaryCatalogAccountID+"/")
	}
	return searchFixtureData{
		mailRoot: mailRoot, activeAccountURLs: activeAccountURLs,
		accountRef: accountRef, inboxRef: inboxRef,
		messageCount: 3 + extraCount, indexBytes: indexInfo.Size(), sourceBytes: sourceBytes,
	}
}

func TestGeneratedStoreLifecycleFixture(t *testing.T) {
	fixture := createSearchFixtureData(t, generatedStoreFixtureMessageCount-3, true)
	if fixture.messageCount != generatedStoreFixtureMessageCount || fixture.indexBytes == 0 || fixture.sourceBytes == 0 {
		t.Fatalf("generated fixture metrics = messages:%d index:%d source:%d", fixture.messageCount, fixture.indexBytes, fixture.sourceBytes)
	}
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs,
	})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer closeTestResource(t, store, "generated lifecycle fixture store")
	var indexedMessages int
	if err := store.database.QueryRowContext(context.Background(), `SELECT count(*) FROM messages`).Scan(&indexedMessages); err != nil {
		t.Fatalf("count generated messages: %v", err)
	}
	if indexedMessages != generatedStoreFixtureMessageCount {
		t.Fatalf("generated database contains %d messages, want %d", indexedMessages, generatedStoreFixtureMessageCount)
	}

	accounts, err := store.ListAccounts(context.Background())
	if err != nil || len(accounts) != 2 {
		t.Fatalf("ListAccounts() returned %d accounts, error = %v; want 2", len(accounts), err)
	}
	if accounts[0].Ref != fixture.accountRef {
		t.Fatalf("first generated account ref = %q, want %q", accounts[0].Ref, fixture.accountRef)
	}
	secondAccount, err := mailref.DecodeAccount(accounts[1].Ref)
	if err != nil || secondAccount.AccountID != secondaryCatalogAccountID {
		t.Fatalf("second generated account ref = %+v, error = %v; want %s", secondAccount, err, secondaryCatalogAccountID)
	}
	mailboxes, err := store.ListMailboxes(context.Background(), mail.ListMailboxesRequest{AccountRef: fixture.accountRef})
	if err != nil || len(mailboxes) != 2 {
		t.Fatalf("ListMailboxes() returned %d mailboxes, error = %v; want 2", len(mailboxes), err)
	}
	page, err := store.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: fixture.inboxRef, Limit: 25,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	messageRef := assertGeneratedStorePage(t, fixture, page)
	message, err := store.GetMessage(context.Background(), messageRef)
	if err != nil {
		t.Fatalf("GetMessage() error = %v", err)
	}
	assertGeneratedFullMessage(t, message)
}

func assertGeneratedStorePage(t testing.TB, fixture searchFixtureData, page mail.MessagePage) string {
	t.Helper()
	if len(page.Messages) != 25 || page.NextCursor == "" {
		t.Fatalf("generated message page has %d messages and cursor %t, want 25 and more results", len(page.Messages), page.NextCursor != "")
	}
	for index, summary := range page.Messages {
		if summary.MailboxRef != fixture.inboxRef {
			t.Fatalf("generated page message %d mailbox ref = %q, want %q", index, summary.MailboxRef, fixture.inboxRef)
		}
		ref, err := mailref.DecodeMessage(summary.Ref)
		if err != nil {
			t.Fatalf("DecodeMessage(page item %d) error = %v", index, err)
		}
		if ref.AccountID != testAccountID || ref.LibraryID != fmt.Sprintf("%d", 104+index) ||
			len(ref.MailboxPath) != 1 || ref.MailboxPath[0] != "INBOX" {
			t.Fatalf("generated page message %d ref = %+v, want mailbox INBOX row %d", index, ref, 104+index)
		}
	}
	return page.Messages[0].Ref
}

func assertGeneratedFullMessage(t testing.TB, message mail.Message) {
	t.Helper()
	if message.ContentSource != "emlx_full" || !message.ContentComplete || !strings.Contains(message.Content, "needle extra 0") {
		t.Fatalf("generated full read content source=%q complete=%t body=%q", message.ContentSource, message.ContentComplete, message.Content)
	}
}

// NFC contractions before the hit and expansions after it give equal rune
// counts without an identity mapping; the excerpt still shows the hit.
func TestSnippetMapsCompensatingNormalizationChanges(t *testing.T) {
	t.Parallel()
	contractions := strings.Repeat("é", 200)
	expansions := strings.Repeat("क़", 200)
	value := contractions + " target " + expansions
	representations := newSearchTextRepresentations(value)
	if utf8.RuneCountInString(representations.original) != utf8.RuneCountInString(representations.folded) {
		t.Fatal("fixture must keep equal rune counts")
	}
	got := snippetForSearchText(&representations, "TARGET")
	if !strings.Contains(got, "target") || !utf8.ValidString(got) {
		t.Fatalf("snippet = %q, want the hit", got)
	}
	if representations.foldedRuneBoundaries == nil {
		t.Fatal("normalization-changing text used the identity mapping")
	}
}
