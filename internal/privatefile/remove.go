package privatefile

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Remove deletes the exact private document after a successful conditional
// check, serialized against publication. It leaves the canonical lock intact.
func Remove(ctx context.Context, directory, name string, maximum int64, check func([]byte) error) (resultErr error) {
	if !validRequest(name, maximum) || check == nil {
		return errors.New("invalid private document removal")
	}
	root, err := OpenDirectory(ctx, directory, false)
	if err != nil {
		return err
	}
	lock, err := acquireLock(ctx, root, name, lockWait)
	if err != nil {
		return errors.Join(err, root.Close())
	}
	removed := false
	defer func() {
		if err := errors.Join(lock.Close(), root.Close()); err != nil {
			if removed {
				err = &PublicationError{Err: err}
			}
			resultErr = errors.Join(resultErr, err)
		}
	}()
	expected, err := documentIdentity(root, name)
	if err != nil {
		return err
	}
	if expected == nil {
		return os.ErrNotExist
	}
	data, err := readDocument(ctx, root, name, maximum)
	if err != nil {
		return err
	}
	if err := check(data); err != nil {
		return err
	}
	if err := verifyDirectory(ctx, directory, root); err != nil {
		return err
	}
	if err := sameEntry(int(root.Fd()), name+".lock", lock); err != nil {
		return err
	}
	if err := verifyDocumentIdentity(root, name, expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(root.Fd()), name, 0); err != nil {
		return err
	}
	removed = true
	if err := root.Sync(); err != nil {
		return &PublicationError{Err: err}
	}
	if err := verifyDirectory(ctx, directory, root); err != nil {
		return &PublicationError{Err: err}
	}
	return nil
}
