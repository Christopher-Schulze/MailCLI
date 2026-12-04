package mail

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeDependencyDrafts stores count minimal draft records, each naming one
// source ref and one attachment digest.
func writeDependencyDrafts(t *testing.T, directory string, count int) {
	t.Helper()
	for index := range count {
		ref := fmt.Sprintf("draft_%024d", index)
		payload := fmt.Sprintf(`{"ref":%q,"source_ref":"msg_source_%05d","attachments":[{"sha256":"%064x"}]}`, ref, index, index)
		if err := os.WriteFile(filepath.Join(directory, ref+".json"), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// Dependencies are read completely in keyset pages, far beyond one page and
// the former 4,096-draft limit; an unreadable record is a typed failure.
func TestReadDraftSourceDependenciesPagesEveryDraft(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "drafts")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	const count = 5000
	writeDependencyDrafts(t, directory, count)
	dependencies, err := ReadDraftSourceDependencies(t.Context(), directory)
	if err != nil {
		t.Fatal(err)
	}
	sources := slices.Compact(slices.Sorted(slices.Values(dependencies.SourceRefs)))
	sums := slices.Compact(slices.Sorted(slices.Values(dependencies.AttachmentSums)))
	if len(dependencies.SourceRefs) != count || len(sources) != count || len(sums) != count ||
		sources[0] != "msg_source_00000" || sources[count-1] != fmt.Sprintf("msg_source_%05d", count-1) {
		t.Fatalf("dependencies = %d source refs (%d distinct), %d distinct attachment digests", len(dependencies.SourceRefs), len(sources), len(sums))
	}
	if err := os.WriteFile(filepath.Join(directory, fmt.Sprintf("draft_%024d.json", count)), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDraftSourceDependencies(t.Context(), directory); !errors.Is(err, ErrDraftDependenciesUnreadable) {
		t.Fatalf("unreadable draft = %v, want ErrDraftDependenciesUnreadable", err)
	}
	missing, err := ReadDraftSourceDependencies(t.Context(), filepath.Join(t.TempDir(), "absent"))
	if err != nil || len(missing.SourceRefs) != 0 {
		t.Fatalf("missing draft storage = %+v, %v", missing, err)
	}
}
