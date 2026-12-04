package privatefile

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	ErrUnsafe  = errors.New("unsafe private state")
	ErrChanged = errors.New("private state identity changed during operation")
)

// PublicationError means the namespace changed but completion needs observation.
// Callers must inspect the retained document before retrying an external effect.
type PublicationError struct{ Err error }

func (e *PublicationError) Error() string { return "private document publication requires observation" }
func (e *PublicationError) Unwrap() error { return e.Err }

func validRequest(name string, maximum int64) bool {
	return name != "" && len(name) <= 180 && name != "." && name != ".." && filepath.Base(name) == name &&
		!strings.HasSuffix(name, ".lock") &&
		!strings.ContainsAny(name, "/\\\x00") && maximum > 0 && maximum <= 16<<20
}

// Read returns os.ErrNotExist for absent state and never creates directories.
func Read(ctx context.Context, directory, name string, maximum int64) (payload []byte, resultErr error) {
	if !validRequest(name, maximum) {
		return nil, errors.New("invalid private document name or bound")
	}
	root, err := OpenDirectory(ctx, directory, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, root.Close())
		if resultErr != nil {
			payload = nil
		}
	}()
	payload, err = readDocument(ctx, root, name, maximum)
	if err != nil {
		return nil, err
	}
	if err := verifyDirectory(ctx, directory, root); err != nil {
		return nil, err
	}
	return payload, nil
}

func readDocument(ctx context.Context, root *os.File, name string, maximum int64) (payload []byte, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := openPrivate(root, name, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
		if resultErr != nil {
			payload = nil
		}
	}()
	expected, err := documentIdentity(root, name)
	if err != nil {
		return nil, err
	}
	if expected == nil {
		return nil, ErrChanged
	}
	// Presize to the observed size; MinRead spare room lets the EOF read
	// finish without growing. A changed size still fails the identity check.
	var buffer bytes.Buffer
	buffer.Grow(int(min(max(expected.Size, 0), maximum)) + bytes.MinRead)
	if _, err := buffer.ReadFrom(io.LimitReader(file, maximum+1)); err != nil {
		return nil, err
	}
	payload = buffer.Bytes()
	if int64(len(payload)) > maximum {
		return nil, errors.New("private document exceeds its size bound")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := sameEntry(int(root.Fd()), name, file); err != nil {
		return nil, err
	}
	if err := verifyDocumentIdentity(root, name, expected); err != nil {
		return nil, err
	}
	return payload, nil
}

// Update serializes read/transform/atomic publication across processes.
// Missing state is passed to transform as nil; transform must validate existing bytes.
func Update(ctx context.Context, directory, name string, maximum int64, transform func([]byte) ([]byte, error)) (resultErr error) {
	if !validRequest(name, maximum) || transform == nil {
		return errors.New("invalid private document update")
	}
	root, err := OpenDirectory(ctx, directory, true)
	if err != nil {
		return err
	}
	lock, err := acquireLock(ctx, root, name, lockWait)
	if err != nil {
		return errors.Join(err, root.Close())
	}
	published := false
	defer func() {
		if err := errors.Join(lock.Close(), root.Close()); err != nil {
			if published {
				err = &PublicationError{Err: err}
			}
			resultErr = errors.Join(resultErr, err)
		}
	}()
	expected, err := documentIdentity(root, name)
	if err != nil {
		return err
	}
	payload, err := readDocument(ctx, root, name, maximum)
	if err != nil && (!errors.Is(err, os.ErrNotExist) || expected != nil) {
		return err
	}
	next, err := transform(payload)
	if err != nil {
		return err
	}
	if len(next) == 0 || int64(len(next)) > maximum {
		return errors.New("updated private document is empty or exceeds its size bound")
	}
	verify := func() error {
		if err := verifyDirectory(ctx, directory, root); err != nil {
			return err
		}
		if err := sameEntry(int(root.Fd()), name+".lock", lock); err != nil {
			return err
		}
		return verifyDocumentIdentity(root, name, expected)
	}
	if bytes.Equal(payload, next) {
		return verify()
	}
	if err := publish(ctx, root, name, next, verify); err != nil {
		return err
	}
	published = true
	if err := verifyDirectory(ctx, directory, root); err != nil {
		return &PublicationError{Err: err}
	}
	return nil
}

func publish(ctx context.Context, root *os.File, name string, payload []byte, verify func() error) (resultErr error) {
	temporary := "." + name + "." + rand.Text()
	file, err := openPrivate(root, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			resultErr = errors.Join(resultErr, unix.Unlinkat(int(root.Fd()), temporary, 0))
		}
	}()
	_, writeErr := file.Write(payload)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr, ctx.Err()); err != nil {
		return err
	}
	if err := verify(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(int(root.Fd()), temporary, int(root.Fd()), name); err != nil {
		return err
	}
	published = true
	if err := root.Sync(); err != nil {
		return &PublicationError{Err: err}
	}
	return nil
}
