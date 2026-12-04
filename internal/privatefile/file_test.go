package privatefile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func privateTestRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "state")
}

func TestPrivateDocumentPublication(t *testing.T) {
	for _, test := range []struct {
		name string
		fail bool
	}{
		{name: "replacement"},
		{name: "failed transform", fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := privateTestRoot(t)
			ctx := context.Background()
			if _, err := Read(ctx, root, "state.json", 32); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing state: %v", err)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("read created its missing directory")
			}
			if err := Update(ctx, root, "state.json", 32, func([]byte) ([]byte, error) { return []byte("original"), nil }); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("transform rejected")
			err := Update(ctx, root, "state.json", 32, func(old []byte) ([]byte, error) {
				if string(old) != "original" {
					t.Fatalf("transform received %q", old)
				}
				if test.fail {
					return nil, failure
				}
				return []byte("replacement"), nil
			})
			if (test.fail && !errors.Is(err, failure)) || (!test.fail && err != nil) {
				t.Fatal(err)
			}
			want := "replacement"
			if test.fail {
				want = "original"
			}
			content, err := Read(ctx, root, "state.json", 32)
			if err != nil || string(content) != want {
				t.Fatalf("content=%q error=%v", content, err)
			}
			for _, path := range []string{root, filepath.Join(root, "state.json"), filepath.Join(root, "state.json.lock")} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				wantMode := os.FileMode(0o600)
				if path == root {
					wantMode = 0o700
				}
				if info.Mode().Perm() != wantMode {
					t.Fatalf("mode=%o want=%o", info.Mode().Perm(), wantMode)
				}
			}
		})
	}
}

func TestPrivateDocumentRejectsUnsafeState(t *testing.T) {
	for _, test := range []struct {
		name string
		kind string
	}{
		{name: "public directory", kind: "directory"},
		{name: "public file", kind: "file"},
		{name: "file symlink", kind: "symlink"},
		{name: "file hardlink", kind: "hardlink"},
		{name: "named pipe", kind: "pipe"},
		{name: "oversized file", kind: "oversized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := privateTestRoot(t)
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "document")
			if err := os.WriteFile(path, []byte("private"), 0o600); err != nil {
				t.Fatal(err)
			}
			switch test.kind {
			case "directory":
				if err := os.Chmod(root, 0o755); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink(path, filepath.Join(root, "link")); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(root, "link")
			case "hardlink":
				if err := os.Link(path, filepath.Join(root, "link")); err != nil {
					t.Fatal(err)
				}
			case "pipe":
				path = filepath.Join(root, "pipe")
				if err := unix.Mkfifo(path, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			maximum := int64(32)
			if test.kind == "oversized" {
				maximum = 3
			}
			if _, err := Read(context.Background(), root, filepath.Base(path), maximum); err == nil {
				t.Fatal("unsafe state accepted")
			}
		})
	}
}

func TestPrivateDocumentRejectsReplacedRoot(t *testing.T) {
	root := privateTestRoot(t)
	ctx := context.Background()
	if err := Update(ctx, root, "document", 32, func([]byte) ([]byte, error) { return []byte("original"), nil }); err != nil {
		t.Fatal(err)
	}
	moved := root + "-moved"
	err := Update(ctx, root, "document", 32, func([]byte) ([]byte, error) {
		if err := os.Rename(root, moved); err != nil {
			return nil, err
		}
		if err := os.Mkdir(root, 0o700); err != nil {
			return nil, err
		}
		return []byte("must not publish"), nil
	})
	if !errors.Is(err, ErrChanged) {
		t.Fatalf("replaced root update: %v", err)
	}
	content, err := Read(ctx, moved, "document", 32)
	if err != nil || string(content) != "original" {
		t.Fatalf("moved document changed: %q, %v", content, err)
	}
	if _, err := Read(ctx, root, "document", 32); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("data published into new root: %v", err)
	}
}

func TestPrivateDocumentSerializesAndCancelsUpdates(t *testing.T) {
	root := privateTestRoot(t)
	ctx := context.Background()
	if err := Update(ctx, root, "counter", 32, func([]byte) ([]byte, error) { return []byte("0"), nil }); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	errorsFound := make(chan error, 8)
	for range 8 {
		workers.Go(func() {
			errorsFound <- Update(ctx, root, "counter", 32, func(old []byte) ([]byte, error) {
				value, err := strconv.Atoi(string(old))
				if err != nil {
					return nil, err
				}
				return []byte(strconv.Itoa(value + 1)), nil
			})
		})
	}
	workers.Wait()
	close(errorsFound)
	for err := range errorsFound {
		if err != nil {
			t.Fatal(err)
		}
	}
	value, err := Read(ctx, root, "counter", 32)
	if err != nil || string(value) != "8" {
		t.Fatalf("counter=%q error=%v", value, err)
	}
	assertCanceledLock(t, root)
}

func assertCanceledLock(t *testing.T, root string) {
	t.Helper()
	entered, finish := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Update(context.Background(), root, "counter", 32, func(old []byte) ([]byte, error) {
			close(entered)
			<-finish
			return old, nil
		})
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := Update(ctx, root, "counter", 32, func([]byte) ([]byte, error) { return nil, fmt.Errorf("canceled transform was called") })
	close(finish)
	if workerErr := <-done; workerErr != nil {
		t.Fatal(workerErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock cancellation=%v", err)
	}
}

func TestPrivateDocumentRejectsChangedTargetAndIncompletePublication(t *testing.T) {
	for _, test := range []struct{ name string }{
		{name: "canceled"}, {name: "oversized"}, {name: "target changed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := privateTestRoot(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := Update(ctx, root, "document", 32, func([]byte) ([]byte, error) { return []byte("original"), nil }); err != nil {
				t.Fatal(err)
			}
			want := "original"
			err := Update(ctx, root, "document", 32, func([]byte) ([]byte, error) {
				switch test.name {
				case "canceled":
					cancel()
				case "oversized":
					return make([]byte, 33), nil
				case "target changed":
					want = "concurrent owner change"
					path := filepath.Join(root, "replacement")
					if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
						return nil, err
					}
					if err := os.Rename(path, filepath.Join(root, "document")); err != nil {
						return nil, err
					}
				}
				return []byte("must not publish"), nil
			})
			if err == nil {
				t.Fatal("failed update unexpectedly published")
			}
			payload, err := Read(context.Background(), root, "document", 32)
			if err != nil || string(payload) != want {
				t.Fatalf("retained content=%q error=%v", payload, err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 2 {
				t.Fatalf("temporary state leaked: entries=%v error=%v", entries, err)
			}
		})
	}
}

func TestPrivateDocumentProcessUpdate(t *testing.T) {
	root := os.Getenv("MAILCLI_PRIVATE_FILE_TEST_ROOT")
	if root == "" {
		return
	}
	for range 5 {
		if err := Update(context.Background(), root, "counter", 32, func(payload []byte) ([]byte, error) {
			value, err := strconv.Atoi(string(payload))
			if err != nil {
				return nil, err
			}
			return []byte(strconv.Itoa(value + 1)), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPrivateDocumentSerializesIndependentProcesses(t *testing.T) {
	root := privateTestRoot(t)
	if err := Update(context.Background(), root, "counter", 32, func([]byte) ([]byte, error) { return []byte("0"), nil }); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errorsFound := make(chan error, 2)
	for range 2 {
		go func() {
			command := exec.CommandContext(ctx, executable, "-test.run=^TestPrivateDocumentProcessUpdate$")
			command.Env = append(os.Environ(), "MAILCLI_PRIVATE_FILE_TEST_ROOT="+root)
			output, err := command.CombinedOutput()
			if err != nil {
				err = fmt.Errorf("independent updater: %w: %s", err, output)
			}
			errorsFound <- err
		}()
	}
	for range 2 {
		if err := <-errorsFound; err != nil {
			t.Error(err)
		}
	}
	value, err := Read(ctx, root, "counter", 32)
	if err != nil || string(value) != "10" {
		t.Fatalf("process updates lost: counter=%q error=%v", value, err)
	}
}

func BenchmarkReadPrivateDocument64KiB(b *testing.B) {
	base, err := filepath.EvalSymlinks(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	root, ctx := filepath.Join(base, "state"), context.Background()
	document := make([]byte, 64<<10)
	if err := Update(ctx, root, "state.json", 1<<20, func([]byte) ([]byte, error) { return document, nil }); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if payload, err := Read(ctx, root, "state.json", 1<<20); err != nil || len(payload) != len(document) {
			b.Fatalf("read %d bytes: %v", len(payload), err)
		}
	}
}
