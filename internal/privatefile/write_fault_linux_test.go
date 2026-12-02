package privatefile

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxShortWriteKeepsCommittedPrivateDocument(t *testing.T) {
	root := privateTestRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := Update(ctx, root, "profile", 64, func([]byte) ([]byte, error) { return []byte("original"), nil }); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxPrivateWriteLimitProcess$")
	child.Env = append(os.Environ(), "MAILCLI_PRIVATE_FILE_LIMIT_TEST_ROOT="+root)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("write fault process: %v\n%s", err, output)
	}
	after, err := Read(ctx, root, "profile", 64)
	if err != nil || string(after) != "original" {
		t.Fatalf("private document after partial write: %q, error=%v", after, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 2 {
		t.Fatalf("private staging survived failed write: %v, error=%v", entries, err)
	}
}

func TestLinuxPrivateWriteLimitProcess(t *testing.T) {
	root := os.Getenv("MAILCLI_PRIVATE_FILE_LIMIT_TEST_ROOT")
	if root == "" {
		return
	}
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	originalLimit := limit
	limit.Cur = 1
	if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &originalLimit); err != nil {
			t.Errorf("restore file size limit: %v", err)
		}
	})
	signal.Ignore(unix.SIGXFSZ)
	err := Update(context.Background(), root, "profile", 64, func([]byte) ([]byte, error) {
		return []byte("replacement larger than the hard write boundary"), nil
	})
	if !errors.Is(err, unix.EFBIG) {
		t.Fatalf("bounded process returned %v instead of the filesystem write error", err)
	}
}
