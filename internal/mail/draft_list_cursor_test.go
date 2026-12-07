package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// The streamed revision input is byte-identical to encoding/json's Encoder
// output, including HTML and line-separator escapes, control characters,
// invalid UTF-8 and large values.
func TestDraftRevisionStreamMatchesEncoder(t *testing.T) {
	random := rand.New(rand.NewPCG(1060, 1))
	alphabet := []string{"a", "<", ">", "&", " ", " ", "\x00", "\b", "\f", "\n", "\r", "\t", "\"", "\\",
		"\x7f", "\xff", "\xed\xa0\x80", "\xc3", "é", "\U0001F600", "�", "/", " "}
	cases := [][]string{{}, {""}, {"draft-review-v1", "draft_x", strings.Repeat("body <&>  ", 1<<17)}}
	for range 200 {
		parts := make([]string, random.IntN(12))
		for index := range parts {
			var builder strings.Builder
			for range random.IntN(40) {
				builder.WriteString(alphabet[random.IntN(len(alphabet))])
			}
			parts[index] = builder.String()
		}
		cases = append(cases, parts)
	}
	for index, parts := range cases {
		var want, got bytes.Buffer
		if err := json.NewEncoder(&want).Encode(parts); err != nil {
			t.Fatal(err)
		}
		if err := writeDraftRevisionParts(&got, parts); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatalf("case %d: streamed %q, encoder %q", index, truncateForTest(got.String()), truncateForTest(want.String()))
		}
	}
}

func truncateForTest(value string) string {
	if len(value) > 200 {
		return value[:200] + "..."
	}
	return value
}

// Revisions of a fixed draft set keep the values computed before the hash
// input was streamed.
func TestDraftRevisionGolden(t *testing.T) {
	for _, test := range []struct {
		name  string
		draft Draft
		want  string
	}{
		{"minimal", Draft{Ref: "draft_AAAAAAAAAAAAAAAAAAAAAAAA", Kind: DraftKindNew, BodyFormat: DraftBodyPlain, Body: "Hello"},
			"draft-review-v1:195878935bc6c205b77753c3a2736fbab8bd0a59c7f78c346ea833ebe5624436"},
		{"full", Draft{
			Ref: "draft_BBBBBBBBBBBBBBBBBBBBBBBB", Kind: DraftKindReply, AccountRef: "acct_1", From: "Me <me@example.com>",
			SourceRef: "msg_1", ReplyAll: true, SourceMessageID: "<id@example.com>", SourceReferences: "<a@x> <b@x>",
			Subject: "Re: <&>  ", BodyFormat: DraftBodyMarkdown, BodySource: "# T\n\x00", Body: "T", BodyHTML: "<h1>T</h1>",
			To: []Recipient{{Name: "A", Address: "a@example.com"}}, CC: []Recipient{{Address: "c@example.com"}},
			BCC: []Recipient{{Name: "Bé", Address: "b@example.com"}},
			Attachments: []DraftAttachment{{Path: "/tmp/a.pdf", Size: 12, SHA256: strings.Repeat("ab", 32)},
				{Path: "/tmp/b.txt", Size: 3, SHA256: strings.Repeat("cd", 32), Filename: "renamed.txt"}},
			quote:     &DraftQuoteSnapshot{From: "x@example.com", Date: "Mon", Subject: "S", To: "y", CC: "z", Format: DraftBodyPlain, Body: "> q"},
			signature: &DraftSignatureSnapshot{AccountID: "acct", From: "me@example.com", Format: DraftBodyPlain, Body: "-- \nMe"},
		}, "draft-review-v1:c44064ea85ca31ae4491103c83ae835320ced8cab302b7eb027de857c517f300"},
	} {
		draft := test.draft
		if err := refreshDraftRevision(&draft); err != nil {
			t.Fatal(err)
		}
		if draft.Revision != test.want {
			t.Fatalf("%s: revision %s, want %s", test.name, draft.Revision, test.want)
		}
	}
}

// Drafts created and discarded between pages keep the cursor valid: the union
// of the pages holds every pre-existing draft exactly once.
func TestDraftListCursorSurvivesUnrelatedChanges(t *testing.T) {
	service, refs := createDraftListFixture(t, 6, 32)
	first, err := service.ListDrafts(context.Background(), ListDraftsRequest{Limit: 2})
	if err != nil || first.Pagination.NextCursor == "" || len(first.Drafts) != 2 {
		t.Fatalf("first page = %+v, error = %v", first, err)
	}
	seen := map[string]int{}
	for _, draft := range first.Drafts {
		seen[draft.Ref]++
	}
	created := make([]string, 0, 3)
	for range 3 {
		draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
			To: []Recipient{{Address: "other@example.com"}}, Body: "added during paging"}})
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, draft.Ref)
	}
	if err := service.DiscardDraftContext(context.Background(), created[0]); err != nil {
		t.Fatal(err)
	}
	removed := ""
	for _, ref := range refs {
		if seen[ref] == 0 {
			removed = ref
			break
		}
	}
	if err := service.DiscardDraftContext(context.Background(), removed); err != nil {
		t.Fatal(err)
	}
	cursor := first.Pagination.NextCursor
	for cursor != "" {
		page, err := service.ListDrafts(context.Background(), ListDraftsRequest{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("continuation after unrelated changes = %v", err)
		}
		if page.Pagination.Revision != first.Pagination.Revision {
			t.Fatalf("page revision %s, first %s", page.Pagination.Revision, first.Pagination.Revision)
		}
		for _, draft := range page.Drafts {
			seen[draft.Ref]++
		}
		cursor = page.Pagination.NextCursor
	}
	for ref, count := range seen {
		if count != 1 {
			t.Fatalf("%s returned %d times", ref, count)
		}
		if ref == removed || ref == created[0] {
			t.Fatalf("removed draft %s returned", ref)
		}
	}
	for _, ref := range refs {
		if ref != removed && seen[ref] != 1 {
			t.Fatalf("pre-existing draft %s missing from the pages", ref)
		}
	}
}

// Cursors of another or a replaced directory, and cursors of the earlier
// mtime-bound format, are rejected with invalid_cursor.
func TestDraftListCursorRejectsOtherRootsAndOldFormat(t *testing.T) {
	service, _ := createDraftListFixture(t, 3, 32)
	first, err := service.ListDrafts(context.Background(), ListDraftsRequest{Limit: 1})
	if err != nil || first.Pagination.NextCursor == "" {
		t.Fatalf("first page = %+v, error = %v", first, err)
	}
	other, _ := createDraftListFixture(t, 3, 32)
	if page, err := other.ListDrafts(context.Background(), ListDraftsRequest{Cursor: first.Pagination.NextCursor}); errorCode(err) != "invalid_cursor" {
		t.Fatalf("cursor of another root = %+v, %v; want invalid_cursor", page, err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(first.Pagination.NextCursor)
	if err != nil || !bytes.HasPrefix(payload, []byte(draftListCursorVersion)) {
		t.Fatalf("cursor payload %q, %v", payload, err)
	}
	old := base64.RawURLEncoding.EncodeToString(slices.Concat([]byte("dl1\n"), payload[len(draftListCursorVersion):]))
	if page, err := service.ListDrafts(context.Background(), ListDraftsRequest{Cursor: old}); errorCode(err) != "invalid_cursor" {
		t.Fatalf("old-format cursor = %+v, %v; want invalid_cursor", page, err)
	}
}

func FuzzDecodeDraftListCursor(f *testing.F) {
	for _, seed := range []string{"", "x", base64.RawURLEncoding.EncodeToString([]byte(draftListCursorVersion + strings.Repeat("a", 64) + "\ndraft_test")),
		base64.RawURLEncoding.EncodeToString([]byte("dl1\n" + strings.Repeat("a", 64) + "\ndraft_test")),
		base64.RawURLEncoding.EncodeToString([]byte(draftListCursorVersion + strings.Repeat("a", 64) + "\ndraft_../x"))} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, cursor string) {
		revision, after, err := decodeDraftListCursor(cursor)
		if err != nil || cursor == "" {
			return
		}
		if len(revision) != 64 || !strings.HasPrefix(after, "draft_") || strings.ContainsAny(after, "/\\\x00") {
			t.Fatalf("accepted cursor %q as %q, %q", cursor, revision, after)
		}
	})
}
