package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteExclusiveContentReturnsVerifiedProof(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "message.txt")
	payload := []byte("complete message body\n")
	result, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		_, err := writer.Write(payload)
		return err
	})
	if err != nil {
		t.Fatalf("WriteExclusiveContent() error = %v", err)
	}
	digest := sha256.Sum256(payload)
	if result.Path != path || result.Size != int64(len(payload)) || result.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("result = %+v", result)
	}
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !bytes.Equal(actual, payload) {
		t.Fatalf("content = %q, want %q", actual, payload)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWriteExclusiveContentRefusesExistingPath(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "existing.txt")
	if err := os.WriteFile(path, []byte("original"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	_, err := WriteExclusiveContent(context.Background(), path, func(io.Writer) error { return nil })
	var validation *ValidationError
	if err == nil || !errors.As(err, &validation) {
		t.Fatalf("error = %v, want validation error", err)
	}
	actual, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("ReadFile() error = %v", readErr)
	}
	if string(actual) != "original" {
		t.Fatalf("existing content changed to %q", actual)
	}
}

func TestWriteExclusiveContentRemovesOwnedPartialFileOnWriteFailure(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "partial.txt")
	wantErr := errors.New("write failed")
	_, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		if _, writeErr := writer.Write([]byte("partial")); writeErr != nil {
			return writeErr
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("partial path stat error = %v, want not-exist", statErr)
	}
}

func TestExportCountingWriterRejectsBytesAboveLimit(t *testing.T) {
	writer := &exportCountingWriter{ctx: context.Background(), writer: io.Discard, written: MaximumRawSourceBytes}
	_, err := writer.Write([]byte("overflow"))
	var operation *OperationError
	if err == nil || !errors.As(err, &operation) || operation.Code != "content_export_too_large" {
		t.Fatalf("Write() error = %v, want content_export_too_large", err)
	}
}

func TestContentExportCancellationRemovesOnlyOwnedFile(t *testing.T) {
	for _, beforeWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("before_write=%t", beforeWrite), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			path := filepath.Join(t.TempDir(), "canceled.txt")
			if beforeWrite {
				cancel()
			}
			called := false
			_, err := WriteExclusiveContent(ctx, path, func(writer io.Writer) error {
				called = true
				if _, err := writer.Write([]byte("first chunk")); err != nil {
					return err
				}
				cancel()
				_, err := writer.Write([]byte("must not be written"))
				return err
			})
			if !errors.Is(err, context.Canceled) || called == beforeWrite {
				t.Fatalf("error=%v callback=%t", err, called)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("canceled export remains: %v", err)
			}
		})
	}
}

func TestContentExportKeepsThePublishedFileAfterTheLink(t *testing.T) {
	for _, test := range []struct {
		name      string
		afterLink func(root *os.Root, temporaryName string, cancel context.CancelFunc) error
	}{
		{name: "cancellation after the link", afterLink: func(_ *os.Root, _ string, cancel context.CancelFunc) error {
			cancel()
			return nil
		}},
		{name: "temporary name already gone", afterLink: func(root *os.Root, temporaryName string, _ context.CancelFunc) error {
			return root.Remove(temporaryName)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			previous := linkWithoutReplace
			t.Cleanup(func() { linkWithoutReplace = previous })
			linkWithoutReplace = func(root *os.Root, oldName, newName string) error {
				if err := previous(root, oldName, newName); err != nil {
					return err
				}
				return test.afterLink(root, oldName, cancel)
			}
			path := filepath.Join(t.TempDir(), "published.txt")
			payload := []byte("published body\n")
			result, err := WriteExclusiveContent(ctx, path, func(writer io.Writer) error {
				_, err := writer.Write(payload)
				return err
			})
			if err != nil || result.Path != path || result.Size != int64(len(payload)) {
				t.Fatalf("WriteExclusiveContent() = %+v, %v; want the published export", result, err)
			}
			if actual, err := os.ReadFile(path); err != nil || !bytes.Equal(actual, payload) {
				t.Fatalf("published file = %q, %v", actual, err)
			}
			entries, err := os.ReadDir(filepath.Dir(path))
			if err != nil || len(entries) != 1 {
				t.Fatalf("export directory entries = %v, %v; want only the published file", entries, err)
			}
		})
	}
}

func TestContentExportChangedParentPreservesUnknownEffect(t *testing.T) {
	base := t.TempDir()
	parent, moved := filepath.Join(base, "parent"), filepath.Join(base, "moved")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "export.txt")
	_, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		if _, err := writer.Write([]byte("owned")); err != nil {
			return err
		}
		if err := os.Rename(parent, moved); err != nil {
			return err
		}
		if err := os.Mkdir(parent, 0700); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("replacement"), 0600)
	})
	var outcome *ContentExportOutcomeError
	if !errors.As(err, &outcome) || outcome.EffectCertainty != EffectUnknown {
		t.Fatalf("outcome=%+v error=%v", outcome, err)
	}
	guidance := GuidanceForError("messages.raw", err)
	if guidance.EffectCertainty != EffectUnknown || guidance.ReplayAllowed || guidance.Retryability != RetryObserveRequired {
		t.Fatalf("guidance=%+v", guidance)
	}
	// The owned bytes stay in the moved directory under their hidden
	// temporary name; the final name was never published there.
	temporaries, err := filepath.Glob(filepath.Join(moved, ".mailcli-export-*.partial"))
	if err != nil || len(temporaries) != 1 {
		t.Fatalf("moved temporaries = %v, %v", temporaries, err)
	}
	for _, file := range []struct{ path, want string }{{path, "replacement"}, {temporaries[0], "owned"}} {
		actual, err := os.ReadFile(file.path)
		if err != nil || string(actual) != file.want {
			t.Fatalf("preserved file %s=%q error=%v", file.path, actual, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(moved, "export.txt")); !os.IsNotExist(err) {
		t.Fatalf("unpublished export name exists in the moved directory: %v", err)
	}
}

// exportDirectoryNames lists a directory, failing the test on error.
func exportDirectoryNames(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// A killed process stops at an arbitrary write; the final name must not
// exist at any of those moments, and no reader may see a partial file.
func TestContentExportFinalNameAppearsOnlyComplete(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "export.txt")
	chunk := bytes.Repeat([]byte("x"), 4096)
	const chunks = 64
	stop := make(chan struct{})
	observed := make(chan int64, 1)
	go func() {
		smallest := int64(-1)
		defer func() { observed <- smallest }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if info, err := os.Stat(path); err == nil && (smallest < 0 || info.Size() < smallest) {
				smallest = info.Size()
			}
		}
	}()
	result, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		for index := range chunks {
			if _, err := writer.Write(chunk); err != nil {
				return err
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				return fmt.Errorf("final name exists after chunk %d: %v", index, err)
			}
			names := exportDirectoryNames(t, directory)
			if len(names) != 1 || !strings.HasPrefix(names[0], ".mailcli-export-") || !strings.HasSuffix(names[0], ".partial") {
				return fmt.Errorf("directory during write = %v, want one hidden temporary file", names)
			}
		}
		return nil
	})
	close(stop)
	smallest := <-observed
	if err != nil || result.Size != chunks*int64(len(chunk)) {
		t.Fatalf("WriteExclusiveContent() = %+v, %v", result, err)
	}
	if smallest != -1 && smallest != result.Size {
		t.Fatalf("a reader observed %d bytes under the final name, want only %d", smallest, result.Size)
	}
	if names := exportDirectoryNames(t, directory); len(names) != 1 || names[0] != "export.txt" {
		t.Fatalf("directory after export = %v, want only the published file", names)
	}
}

func TestContentExportAbortLeavesNoFinalName(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "export.txt")
	wantErr := errors.New("aborted after partial write")
	_, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		if _, err := writer.Write([]byte("partial")); err != nil {
			return err
		}
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
	if names := exportDirectoryNames(t, directory); len(names) != 0 {
		t.Fatalf("directory after abort = %v, want empty", names)
	}
}

// A file created under the final name while the export is written is never
// replaced; the export fails as for an existing path and removes its bytes.
func TestContentExportNeverReplacesAConcurrentFile(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "export.txt")
	_, err := WriteExclusiveContent(context.Background(), path, func(writer io.Writer) error {
		if _, err := writer.Write([]byte("export bytes")); err != nil {
			return err
		}
		return os.WriteFile(path, []byte("concurrent"), 0o600)
	})
	var validation *ValidationError
	if !errors.As(err, &validation) || validation.Error() != "content export path already exists" {
		t.Fatalf("error = %v, want the existing-path validation error", err)
	}
	if actual, err := os.ReadFile(path); err != nil || string(actual) != "concurrent" {
		t.Fatalf("concurrent file = %q, %v", actual, err)
	}
	if names := exportDirectoryNames(t, directory); len(names) != 1 || names[0] != "export.txt" {
		t.Fatalf("directory = %v, want only the concurrent file", names)
	}
}

type cancelDuringExportHash struct {
	context.Context
	cancel context.CancelFunc
	checks int
}

func (c *cancelDuringExportHash) Err() error {
	c.checks++
	if c.checks == 3 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestExportDigestObservesCancellationBetweenRealFileReads(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "hash.txt")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 128<<10), 0600); err != nil {
		t.Fatal(err)
	}
	identity, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := &cancelDuringExportHash{Context: ctx, cancel: cancel}
	size, digest, err := verifyExportBytes(observed, root, "hash.txt", identity)
	if !errors.Is(err, context.Canceled) || size != 0 || digest != "" || observed.checks < 3 {
		t.Fatalf("size=%d digest=%q checks=%d error=%v", size, digest, observed.checks, err)
	}
}
