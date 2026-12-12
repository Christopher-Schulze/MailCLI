package privatefile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A contended wait ends at its deadline, and a lock released during a wait is
// taken over within one retry interval.
func TestWaitLockDeadlineAndTakeover(t *testing.T) {
	root := privateTestRoot(t)
	directory, err := OpenDirectory(t.Context(), root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := directory.Close(); err != nil {
			t.Error(err)
		}
	}()
	holder, err := os.OpenFile(filepath.Join(root, "probe.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := holder.Close(); err != nil {
			t.Error(err)
		}
	}()
	// The unlocking goroutine below uses this descriptor number and never reads
	// holder, whose fields the deferred Close changes.
	holderFD := int(holder.Fd())
	if err := unix.Flock(holderFD, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if _, err := acquireLock(t.Context(), directory, "probe", 60*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held lock: %v", err)
	}
	if waited := time.Since(started); waited < 60*time.Millisecond {
		t.Fatalf("contended wait returned after %v", waited)
	}
	released := make(chan time.Time, 1)
	go func() {
		time.Sleep(45 * time.Millisecond)
		released <- time.Now()
		_ = unix.Flock(holderFD, unix.LOCK_UN)
	}()
	lock, err := acquireLock(t.Context(), directory, "probe", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if takeover := time.Since(<-released); takeover > 5*lockRetryInterval {
		t.Errorf("takeover took %v after release", takeover)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}
