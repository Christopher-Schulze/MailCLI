package mailstore

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/mail"
)

func TestExcerptCacheRequiresTypedFieldsAndRuneBound(t *testing.T) {
	for _, test := range []struct {
		name, payload string
		want          bool
	}{
		{"version only", `{"v":4}`, false},
		{"missing excerpt", `{"v":4,"complete":true}`, false},
		{"missing complete", `{"v":4,"excerpt":"x"}`, false},
		{"null excerpt", `{"v":4,"excerpt":null,"complete":true}`, false},
		{"null complete", `{"v":4,"excerpt":"x","complete":null}`, false},
		{"number excerpt", `{"v":4,"excerpt":12,"complete":true}`, false},
		{"string complete", `{"v":4,"excerpt":"x","complete":"false"}`, false},
		{"array excerpt", `{"v":4,"excerpt":[],"complete":true}`, false},
		{"empty incomplete", `{"v":4,"excerpt":"","complete":false}`, true},
		{"empty complete", `{"v":4,"excerpt":"","complete":true}`, true},
		{"exact Unicode bound", `{"v":4,"excerpt":"` + strings.Repeat("界", mail.MaximumExcerptLength) + `","complete":false}`, true},
		{"over Unicode bound", `{"v":4,"excerpt":"` + strings.Repeat("界", mail.MaximumExcerptLength+1) + `","complete":true}`, false},
		{"over ASCII bound", `{"v":4,"excerpt":"` + strings.Repeat("x", mail.MaximumExcerptLength+1) + `","complete":true}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := excerptCache{dir: t.TempDir()}
			if err := os.WriteFile(cache.path("entry"), []byte(test.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			entry, hit := cache.load("entry")
			if hit != test.want {
				t.Fatalf("load=%+v hit=%t want=%t", entry, hit, test.want)
			}
			if hit && (entry.Version != excerptCacheVersion || strings.Contains(test.name, "incomplete") && entry.Complete || test.name == "exact Unicode bound" && (entry.Complete || entry.Excerpt != strings.Repeat("界", mail.MaximumExcerptLength))) {
				t.Fatalf("cache values changed: %+v", entry)
			}
		})
	}
}

func TestExcerptCacheRequiresOneBoundedDocument(t *testing.T) {
	t.Parallel()
	const valid = `{"v":4,"excerpt":"hello","complete":true}`
	for _, test := range []struct {
		name, payload string
		want          bool
		expired       bool
	}{
		{name: "valid", payload: valid, want: true},
		{name: "whitespace", payload: valid + "\n\t ", want: true},
		{name: "trailing garbage", payload: valid + "garbage"},
		{name: "second document", payload: valid + `{}`},
		{name: "missing version", payload: `{}`},
		{name: "previous text policy", payload: `{"v":3,"excerpt":"hello","complete":true}`},
		{name: "unsupported version", payload: `{"v":999,"excerpt":"hello","complete":true}`},
		{name: "oversized", payload: valid + strings.Repeat(" ", maximumExcerptCacheEntryBytes)},
		{name: "expired", payload: valid, expired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := excerptCache{dir: t.TempDir()}
			path := cache.path("entry")
			if err := os.WriteFile(path, []byte(test.payload), 0o600); err != nil {
				t.Fatal(err)
			}
			if test.expired {
				old := time.Now().Add(-excerptCacheTTL - time.Hour)
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			entry, ok := cache.load("entry")
			if ok != test.want || (ok && (entry.Excerpt != "hello" || !entry.Complete)) {
				t.Fatalf("load = %+v, %t; want hit=%t", entry, ok, test.want)
			}
		})
	}
}

func TestExcerptCacheRejectsSymlink(t *testing.T) {
	t.Parallel()
	cache := excerptCache{dir: t.TempDir()}
	target := filepath.Join(t.TempDir(), "outside.json")
	const payload = `{"v":4,"excerpt":"outside","complete":true}`
	if err := os.WriteFile(target, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cache.path("entry")); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.load("entry"); ok {
		t.Fatal("followed a cache-entry symlink")
	}
	retained, err := os.ReadFile(target)
	if err != nil || string(retained) != payload {
		t.Fatalf("symlink target changed: %q, %v", retained, err)
	}
}

func TestExcerptCacheRejectsFIFOWithoutWaiting(t *testing.T) {
	t.Parallel()
	cache := excerptCache{dir: t.TempDir()}
	path := cache.path("entry")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	var hit bool
	assertFIFOReadReturnsPromptly(t, path, func() { _, hit = cache.load("entry") })
	if hit {
		t.Fatal("FIFO became a cache hit")
	}
}

// A broken blocking opener is unblocked and joined before the test ends.
func assertFIFOReadReturnsPromptly(t *testing.T, path string, read func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		read()
	}()
	select {
	case <-done:
		return
	case <-time.After(time.Second):
		t.Error("FIFO open waited for a writer instead of rejecting the file")
	}
	writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("FIFO reader did not exit after being unblocked")
	}
}

// Pruning removes only expired names the cache itself writes; foreign files,
// directories and symlinks with matching suffixes survive, and the claimed
// marker skips a second prune.
func TestExcerptCachePruneRemovesOnlyOwnExpiredEntries(t *testing.T) {
	directory := t.TempDir()
	cache := excerptCache{dir: directory}
	old := time.Now().Add(-excerptCacheTTL - time.Hour)
	ownKey := strings.Repeat("a", 64)
	otherKey := strings.Repeat("b", 64)
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	age := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	expiredEntry := write(ownKey + ".json")
	age(expiredEntry)
	expiredTemporary := write("." + ownKey + ".123456")
	age(expiredTemporary)
	expiredMarkerTemporary := write(".marker.987")
	age(expiredMarkerTemporary)
	freshEntry := write(otherKey + ".json")
	survivors := []string{freshEntry}
	for _, name := range []string{"manual.json", strings.Repeat("F", 64) + ".json", "." + ownKey + ".tmp", "notes.txt"} {
		path := write(name)
		age(path)
		survivors = append(survivors, path)
	}
	foreignDirectory := filepath.Join(directory, strings.Repeat("c", 64)+".json")
	if err := os.Mkdir(foreignDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	age(foreignDirectory)
	target := write("target")
	age(target)
	link := filepath.Join(directory, strings.Repeat("d", 64)+".json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	linkTimes := []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, link, linkTimes, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	survivors = append(survivors, foreignDirectory, target, link)

	if err := cache.pruneDaily(); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{expiredEntry, expiredTemporary, expiredMarkerTemporary} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Fatalf("expired own file %s survived: %v", filepath.Base(removed), err)
		}
	}
	for _, kept := range survivors {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("prune touched foreign or fresh %s: %v", filepath.Base(kept), err)
		}
	}
	second := write(strings.Repeat("e", 64) + ".json")
	age(second)
	if err := cache.pruneDaily(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(second); err != nil {
		t.Fatalf("fresh marker did not skip the second prune: %v", err)
	}
}
