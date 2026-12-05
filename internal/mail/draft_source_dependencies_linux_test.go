package mail

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"mailcli/internal/privatefile"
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

// changeDraftsOnFirstRead adds a file to directory once the scan opens its
// first draft record, so the change lands inside the scan. The returned
// function waits for that change.
func changeDraftsOnFirstRead(t *testing.T, directory string) func() {
	t.Helper()
	watch, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unix.InotifyAddWatch(watch, directory, unix.IN_OPEN); err != nil {
		_ = unix.Close(watch)
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer func() { _ = unix.Close(watch) }()
		buffer := make([]byte, 64<<10)
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := unix.Poll([]unix.PollFd{{Fd: int32(watch), Events: unix.POLLIN}}, 100); err != nil && !errors.Is(err, unix.EINTR) {
				done <- err
				return
			}
			count, err := unix.Read(watch, buffer)
			if errors.Is(err, unix.EAGAIN) {
				continue
			}
			if err != nil {
				done <- err
				return
			}
			for offset := 0; offset+unix.SizeofInotifyEvent <= count; {
				event := (*unix.InotifyEvent)(unsafe.Pointer(&buffer[offset]))
				name := string(bytes.TrimRight(buffer[offset+unix.SizeofInotifyEvent:offset+unix.SizeofInotifyEvent+int(event.Len)], "\x00"))
				if strings.HasPrefix(name, "draft_") {
					done <- os.WriteFile(filepath.Join(directory, "concurrent-change"), nil, 0o600)
					return
				}
				offset += unix.SizeofInotifyEvent + int(event.Len)
			}
		}
		done <- errors.New("the scan opened no draft record")
	}()
	return func() {
		t.Helper()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// A directory change during the scan is an incomplete scan, not an
// unreadable store; the single pass reads every draft of a stable directory.
func TestReadDraftSourceDependenciesReportsConcurrentChange(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "drafts")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDependencyDrafts(t, directory, 3000)
	waitForChange := changeDraftsOnFirstRead(t, directory)
	_, err := ReadDraftSourceDependencies(t.Context(), directory)
	waitForChange()
	if !errors.Is(err, privatefile.ErrChanged) || errors.Is(err, ErrDraftDependenciesUnreadable) {
		t.Fatalf("scan across a directory change = %v, want privatefile.ErrChanged", err)
	}
	if err := os.Remove(filepath.Join(directory, "concurrent-change")); err != nil {
		t.Fatal(err)
	}
	dependencies, err := ReadDraftSourceDependencies(t.Context(), directory)
	if err != nil || len(dependencies.SourceRefs) != 3000 || len(dependencies.AttachmentSums) != 3000 {
		t.Fatalf("stable scan = %d sources, %d digests, %v", len(dependencies.SourceRefs), len(dependencies.AttachmentSums), err)
	}
}
