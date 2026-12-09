package privatefile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// PublishBlob stores whatever count of bytes the source delivers up to the
// maximum; one byte more fails with ErrBlobLength and leaves neither a
// temporary nor a published file behind.
func TestPublishBlobBoundsDeliveredBytesByMaximum(t *testing.T) {
	const namespace = "0123ABCD-0123-4567-89AB-0123456789AB"
	for _, test := range []struct {
		name    string
		source  string
		maximum int64
		wantErr error
	}{
		{"empty source below the maximum", "", 5, nil},
		{"source at the maximum", "abcde", 5, nil},
		{"source one byte over the maximum", "abcdef", 5, ErrBlobLength},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			root, err := os.Open(directory)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			}()
			published, err := PublishBlob(t.Context(), root, namespace, strings.NewReader(test.source), test.maximum)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("PublishBlob() error = %v, want %v", err, test.wantErr)
			}
			account := filepath.Join(directory, "objects", namespace)
			var files []string
			if err := filepath.WalkDir(account, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() {
					return err
				}
				relative, err := filepath.Rel(account, path)
				files = append(files, relative)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if test.wantErr != nil {
				if len(files) != 0 || published != (BlobPublication{}) {
					t.Fatalf("rejected publication returned %+v and left %v", published, files)
				}
				return
			}
			sum := sha256.Sum256([]byte(test.source))
			digest := hex.EncodeToString(sum[:])
			if want := []string{filepath.Join(digest[:2], digest)}; !slices.Equal(files, want) ||
				published.Digest != digest || published.Length != int64(len(test.source)) {
				t.Fatalf("publication %+v left %v, want digest %s of %d bytes as %v", published, files, digest, len(test.source), want)
			}
			stored, err := os.ReadFile(filepath.Join(account, digest[:2], digest))
			if err != nil || string(stored) != test.source {
				t.Fatalf("published blob holds %q, %v; want %q", stored, err, test.source)
			}
		})
	}
}
