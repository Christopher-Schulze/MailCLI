package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The macOS installer hashes skill trees with its own shell function; this
// fixture pins the shared value. Its names sort differently in C and UTF-8.
func TestManagedSkillDigestMatchesInstallerFixture(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "managed-skill-digest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	// managedSkillDigest accepts only privately owned modes, which a checkout
	// does not guarantee; the digest covers names and bytes, not modes.
	source := filepath.Join("testdata", "managed-skill-digest")
	directory := filepath.Join(t.TempDir(), "skill")
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		target := filepath.Join(directory, strings.TrimPrefix(path, source))
		if entry.IsDir() {
			return os.Mkdir(target, 0o700)
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := managedSkillDigest(directory, "")
	if err != nil || got != strings.TrimSpace(string(want)) {
		t.Fatalf("managedSkillDigest() = %q, %v; want %q", got, err, strings.TrimSpace(string(want)))
	}
}
