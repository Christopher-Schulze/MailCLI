package privatefile

import (
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const lockWait = 2 * time.Second

// WithLock serializes operations that publish through a backend other than a
// private file. It does not open or modify a document with the same name.
func WithLock(ctx context.Context, directory, name string, operation func() error) (resultErr error) {
	return WithLockWait(ctx, directory, name, lockWait, operation)
}

// WithLockWait caps acquisition only. An acquired operation retains its caller's context.
func WithLockWait(ctx context.Context, directory, name string, wait time.Duration, operation func() error) (resultErr error) {
	if !validRequest(name, 1) || wait <= 0 || operation == nil {
		return errors.New("invalid private operation lock")
	}
	root, err := OpenDirectory(ctx, directory, true)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	lock, err := acquireLock(ctx, root, name, wait)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	if err := verifyDirectory(ctx, directory, root); err != nil {
		return err
	}
	if err := sameEntry(int(root.Fd()), name+".lock", lock); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return operation()
}

func acquireLock(ctx context.Context, directory *os.File, name string, wait time.Duration) (*os.File, error) {
	file, err := openPrivate(directory, name+".lock", unix.O_RDWR|unix.O_CREAT)
	if err != nil {
		return nil, err
	}
	if err := waitLock(ctx, file, wait); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	if err := sameEntry(int(directory.Fd()), name+".lock", file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func waitLock(ctx context.Context, file *os.File, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	// One retry timer serves the whole wait; it exists only after the first
	// contended attempt.
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		if timer == nil {
			timer = time.NewTimer(lockRetryInterval)
		} else {
			timer.Reset(lockRetryInterval)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

const lockRetryInterval = 10 * time.Millisecond

func openPrivate(directory *os.File, name string, flags int) (*os.File, error) {
	fd, err := unix.Openat(int(directory.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	if err := validatePrivate(file, false); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
