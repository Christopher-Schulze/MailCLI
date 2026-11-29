// Package privatefile persists bounded private documents through pinned Unix descriptors.
package privatefile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenDirectory pins an owner-private directory after checking every path
// component without following symlinks. The caller owns the returned handle.
func OpenDirectory(ctx context.Context, path string, create bool) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) == "/" || strings.ContainsRune(path, 0) {
		return nil, errors.New("private directory must have an absolute non-root path")
	}
	directory, err := walkDirectory(ctx, path, create)
	if err != nil {
		return nil, err
	}
	if err := validatePrivate(directory, true); err != nil {
		return nil, errors.Join(err, directory.Close())
	}
	return directory, nil
}

func walkDirectory(ctx context.Context, path string, create bool) (directory *os.File, resultErr error) {
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	current := os.NewFile(uintptr(fd), "/")
	defer func() {
		if current != nil {
			resultErr = errors.Join(resultErr, current.Close())
		}
	}()
	protected := false
	for _, component := range strings.Split(strings.TrimPrefix(filepath.Clean(path), "/"), "/") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next, err := openChildDirectory(int(current.Fd()), component, create)
		if err != nil {
			return nil, fmt.Errorf("open private directory component: %w", err)
		}
		if runtime.GOOS == "linux" {
			var status unix.Stat_t
			if err := unix.Fstat(int(next.Fd()), &status); err != nil {
				return nil, errors.Join(err, next.Close())
			}
			protected, err = checkPrivateAncestor(&status, protected)
			if err != nil {
				return nil, errors.Join(err, next.Close())
			}
		}
		if err := current.Close(); err != nil {
			current = nil
			return nil, errors.Join(err, next.Close())
		}
		current = next
	}
	directory, current = current, nil
	return directory, nil
}

func openChildDirectory(parent int, name string, create bool) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parent, name, flags, 0)
	if errors.Is(err, unix.ENOENT) && create {
		if err := unix.Mkdirat(parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, err
		}
		if err := unix.Fsync(parent); err != nil {
			return nil, err
		}
		fd, err = unix.Openat(parent, name, flags, 0)
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func validatePrivate(file *os.File, directory bool) error {
	var status unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &status); err != nil {
		return err
	}
	wantType, wantMode := uint32(unix.S_IFREG), uint32(0o600)
	kind := "regular file"
	if directory {
		wantType, wantMode = unix.S_IFDIR, 0o700
		kind = "directory"
	}
	mode := uint32(status.Mode) & 0o7777
	if runtime.GOOS == "linux" && directory {
		mode &^= unix.S_ISGID
	}
	if uint32(status.Mode)&unix.S_IFMT != wantType || mode != wantMode || status.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("%w: expected an owner-controlled %04o %s", ErrUnsafe, wantMode, kind)
	}
	if !directory && status.Nlink != 1 {
		return fmt.Errorf("%w: private file must not have hard links", ErrUnsafe)
	}
	return nil
}

func trustedPathOwner(uid uint32) bool {
	return uid == 0 || uid == uint32(os.Geteuid())
}

func checkPrivateAncestor(status *unix.Stat_t, protected bool) (bool, error) {
	mode := uint32(status.Mode)
	if !trustedPathOwner(status.Uid) ||
		(!protected && mode&0o022 != 0 && mode&unix.S_ISVTX == 0) {
		return false, fmt.Errorf("%w: private directory ancestry has an untrusted owner or writer", ErrUnsafe)
	}
	// An owner-only ancestor prevents other users from traversing otherwise
	// permissive intermediate directories beneath it.
	return protected || status.Uid == uint32(os.Geteuid()) && mode&0o077 == 0, nil
}

func sameEntry(parent int, name string, file *os.File) error {
	var opened, current unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &opened); err != nil {
		return err
	}
	if err := unix.Fstatat(parent, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return errors.Join(ErrChanged, err)
	}
	if opened.Dev != current.Dev || opened.Ino != current.Ino {
		return ErrChanged
	}
	return nil
}

func documentIdentity(root *os.File, name string) (*unix.Stat_t, error) {
	var current unix.Stat_t
	if err := unix.Fstatat(int(root.Fd()), name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, err
	}
	return &current, nil
}

func verifyDocumentIdentity(root *os.File, name string, expected *unix.Stat_t) error {
	current, err := documentIdentity(root, name)
	if err != nil {
		return err
	}
	if expected == nil && current == nil {
		return nil
	}
	if expected == nil || current == nil || !sameDocumentIdentity(expected, current) {
		return ErrChanged
	}
	return nil
}

func sameDocumentIdentity(expected, current *unix.Stat_t) bool {
	return expected.Dev == current.Dev && expected.Ino == current.Ino &&
		expected.Mode == current.Mode && expected.Uid == current.Uid && expected.Nlink == current.Nlink &&
		expected.Size == current.Size && expected.Mtim == current.Mtim && expected.Ctim == current.Ctim
}

func verifyDirectory(ctx context.Context, path string, pinned *os.File) error {
	current, err := OpenDirectory(ctx, path, false)
	if err != nil {
		return errors.Join(ErrChanged, err)
	}
	wanted, wantedErr := pinned.Stat()
	observed, observedErr := current.Stat()
	closeErr := current.Close()
	if err := errors.Join(wantedErr, observedErr, closeErr); err != nil {
		return err
	}
	if !os.SameFile(wanted, observed) {
		return ErrChanged
	}
	return nil
}
