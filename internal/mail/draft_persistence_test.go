package mail

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readDraftFile and validateStoredDraftContent are test conveniences for the
// canonical, context-bound read and validation paths.
func readDraftFile(root string, ref string, storage ...*draftStorage) (Draft, error) {
	return readDraftFileWithObserver(context.Background(), root, ref, nil, storage...)
}

func validateStoredDraftContent(draft Draft) error {
	return validateStoredDraftContentWithObserver(context.Background(), &draft, nil)
}

func createSizedDraft(t *testing.T, format DraftBodyFormat, body string) (*Service, string, Draft) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Sized draft", Body: body, BodyFormat: format,
	}})
	if err != nil {
		t.Fatalf("CreateDraft(%s, %d bytes) error = %v", format, len(body), err)
	}
	return service, filepath.Join(root, draft.Ref+".json"), draft
}

func TestDraftStateSizeDependsOnSizeNotCharacterClass(t *testing.T) {
	for _, character := range []string{"&", "<", ">"} {
		_, path, draft := createSizedDraft(t, DraftBodyPlain, strings.Repeat(character, MaximumDraftBodyBytes))
		info, err := os.Stat(path)
		if err != nil || info.Size() > int64(MaximumDraftBodyBytes)+64*1024 || len(draft.Body) != MaximumDraftBodyBytes {
			t.Fatalf("%q draft file = %v, %v", character, info, err)
		}
	}
	// Worst case: an HTML draft stores body, body_source and body_html at the
	// 4 MiB limit, all made of a character JSON still escapes to six bytes.
	service, path, draft := createSizedDraft(t, DraftBodyHTML, strings.Repeat("\x01", MaximumDraftBodyBytes))
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 3*6*int64(MaximumDraftBodyBytes) || info.Size() > maximumDraftStateBytes {
		t.Fatalf("worst-case draft file = %v, %v", info, err)
	}
	loaded, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil || loaded.Revision != draft.Revision || loaded.BodySource != draft.BodySource {
		t.Fatalf("worst-case draft reload revision %q/%q error = %v", loaded.Revision, draft.Revision, err)
	}
}

// The stored document keeps the strictness of a v1 Decoder with
// DisallowUnknownFields: v1 name matching and whitespace, one object only.
func TestDraftDocumentDecodeKeepsV1Strictness(t *testing.T) {
	service, path, draft := createSizedDraft(t, DraftBodyPlain, "strict")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stored := strings.TrimSpace(string(payload))
	for _, test := range []struct {
		name     string
		document string
		valid    bool
	}{
		{name: "stored", document: stored, valid: true},
		{name: "surrounding whitespace", document: "\n " + stored + " \n\n", valid: true},
		{name: "v1 case-insensitive member name", document: strings.Replace(stored, `"subject":`, `"Subject":`, 1), valid: true},
		{name: "unknown member", document: strings.Replace(stored, `{`, `{"unexpected":1,`, 1)},
		{name: "second object", document: stored + "\n{}"},
		{name: "trailing garbage", document: stored + "x"},
		{name: "truncated", document: stored[:len(stored)-1]},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(test.document), 0o600); err != nil {
				t.Fatal(err)
			}
			loaded, err := service.GetDraftContext(context.Background(), draft.Ref)
			if test.valid && (err != nil || loaded.Revision != draft.Revision) {
				t.Fatalf("GetDraft() revision %q (want %q), error = %v", loaded.Revision, draft.Revision, err)
			}
			if !test.valid && err == nil {
				t.Fatalf("GetDraft() accepted %q", test.name)
			}
		})
	}
}

func TestDraftStateKeepsHTMLCharactersRawAndReadsLegacyEscapes(t *testing.T) {
	service, path, draft := createSizedDraft(t, DraftBodyPlain, "Tom & Jerry <tom@example.com> -> done")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(payload, []byte(`Tom & Jerry <tom@example.com> -> done`)) || bytes.Contains(payload, []byte("\\u00")) {
		t.Fatalf("stored draft escapes HTML characters: %s", payload)
	}
	// Files written before this encoding escaped `&`, `<` and `>`; they read
	// back to the same content and revision.
	legacy := strings.NewReplacer("&", "\\u0026", "<", "\\u003c", ">", "\\u003e").Replace(string(payload))
	if !strings.Contains(legacy, "Tom \\u0026 Jerry \\u003ctom@example.com\\u003e") {
		t.Fatalf("legacy fixture not escaped: %s", legacy)
	}
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil || loaded.Body != draft.Body || loaded.Revision != draft.Revision {
		t.Fatalf("legacy draft = body %q revision %q (want %q), error = %v", loaded.Body, loaded.Revision, draft.Revision, err)
	}
}
