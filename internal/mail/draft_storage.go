package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// draftStorage is the filesystem boundary for one draft operation. An empty
// root uses ordinary path operations for unlocked reads; a non-empty root is
// descriptor-backed so a renamed or replaced pathname cannot redirect a
// locked operation.
type draftStorage struct {
	rootName  string
	root      *os.Root
	directory *os.File
	// syncs counts file and directory flushes when set; tests use it to
	// prove the flush count of a write path.
	syncs *draftStorageSyncCounts
}

// draftCleanupBudget bounds draft state writes and cleanup that must finish
// after the caller is canceled, such as terminal claim cleanup under a held
// lease. It bounds waiting between steps and never skips a sync.
const draftCleanupBudget = 30 * time.Second

// draftCleanupContext keeps the caller's values, detaches its cancellation and
// applies draftCleanupBudget.
func draftCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), draftCleanupBudget)
}

type draftStorageSyncCounts struct {
	files       int
	directories int
}

// syncDraftStorageDirectory persists the directory entries of storage.
func syncDraftStorageDirectory(storage *draftStorage) error {
	if storage.syncs != nil {
		storage.syncs.directories++
	}
	if storage.root == nil {
		return syncDirectory(storage.rootName)
	}
	return storage.apply(draftStorageSync, "", "", 0)
}

func (s *draftStorage) absolute(name string) string { return filepath.Join(s.rootName, name) }

func (s *draftStorage) lstat(name string) (os.FileInfo, error) {
	if s.root != nil {
		return s.root.Lstat(name)
	}
	return os.Lstat(s.absolute(name))
}

func (s *draftStorage) openFile(name string, expected os.FileInfo, flag int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	var (
		file *os.File
		err  error
	)
	if s.root != nil {
		file, err = s.root.OpenFile(name, flag, perm)
	} else {
		file, err = os.OpenFile(s.absolute(name), flag, perm)
	}
	if err != nil {
		return nil, nil, err
	}
	identity, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if expected != nil && !os.SameFile(expected, identity) {
		return nil, nil, errors.Join(errors.New("file identity changed while opening"), file.Close())
	}
	return file, identity, nil
}

const (
	draftStorageRename = iota
	draftStorageRemove
	draftStorageLink
	draftStorageMkdir
	draftStorageSync
)

func removeDraftStorageFile(storage *draftStorage, name string, expected os.FileInfo, object string) error {
	if expected != nil {
		current, err := storage.lstat(name)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect draft file for cleanup: %w", err)
		}
		if !current.Mode().IsRegular() || !os.SameFile(expected, current) {
			return draftLockChangedError("draft file changed before cleanup")
		}
	}
	var removeErr error
	if storage.root == nil {
		removeErr = os.Remove(storage.absolute(name))
	} else {
		removeErr = storage.apply(draftStorageRemove, name, "", 0)
	}
	if removeErr != nil && !os.IsNotExist(removeErr) {
		if object != "" {
			return fmt.Errorf("remove %s: %w", object, removeErr)
		}
		return fmt.Errorf("remove draft file: %w", removeErr)
	}
	if object != "" {
		return syncDraftStorageDirectory(storage)
	}
	return nil
}

func draftStorageFor(root string, storage ...*draftStorage) *draftStorage {
	if len(storage) == 1 {
		return storage[0]
	}
	return &draftStorage{rootName: root}
}

func replacePrivateDraftFile(
	ctx context.Context,
	storage *draftStorage,
	name string,
	payload []byte,
	writeMessage string,
	publishMessage string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	temporaryPath, err := attachmentTemporaryPath(storage.absolute(name))
	if err != nil {
		return err
	}
	temporary := filepath.Base(temporaryPath)
	temporaryIdentity, err := writePrivateTemporaryFile(storage, temporary, payload)
	if err != nil {
		return fmt.Errorf("%s: %w", writeMessage, err)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, removeDraftStorageFile(storage, temporary, temporaryIdentity, ""))
	}
	var publishErr error
	if storage.root == nil {
		publishErr = os.Rename(storage.absolute(temporary), storage.absolute(name))
	} else {
		publishErr = storage.apply(draftStorageRename, temporary, name, 0)
	}
	if publishErr != nil {
		return fmt.Errorf("%s: %w", publishMessage, errors.Join(publishErr, removeDraftStorageFile(storage, temporary, temporaryIdentity, "")))
	}
	return syncDraftStorageDirectory(storage)
}

// createPrivateDraftFile creates a final private file and persists both its
// content and its directory entry.
func createPrivateDraftFile(storage *draftStorage, name string, payload []byte) (os.FileInfo, error) {
	identity, err := writePrivateTemporaryFile(storage, name, payload)
	if err != nil {
		return nil, err
	}
	if err := syncDraftStorageDirectory(storage); err != nil {
		return nil, errors.Join(err, removeDraftStorageFile(storage, name, identity, ""))
	}
	return identity, nil
}

// writePrivateTemporaryFile creates a private file and flushes its content
// but not its directory entry: its caller renames it and then syncs the
// directory once, which persists the final name. A crash before that sync
// leaves at most an orphan temporary file and the old target.
func writePrivateTemporaryFile(storage *draftStorage, name string, payload []byte) (os.FileInfo, error) {
	file, identity, err := storage.openFile(name, nil, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create private draft file: %w", err)
	}
	var operationErr error
	if !identity.Mode().IsRegular() || identity.Mode().Perm() != 0o600 {
		operationErr = draftLockUnsafeError("private draft file is not a regular mode-0600 file")
	} else if written, writeErr := file.Write(payload); writeErr != nil {
		operationErr = fmt.Errorf("write private draft file: %w", writeErr)
	} else if written != len(payload) {
		operationErr = fmt.Errorf("write private draft file: %w", io.ErrShortWrite)
	} else if syncErr := syncPrivateDraftFile(storage, file); syncErr != nil {
		operationErr = fmt.Errorf("sync private draft file: %w", syncErr)
	}
	if operationErr == nil {
		if err := file.Close(); err != nil {
			operationErr = fmt.Errorf("close private draft file: %w", err)
		}
	} else {
		operationErr = errors.Join(operationErr, file.Close())
	}
	if operationErr != nil {
		return nil, errors.Join(operationErr, removeDraftStorageFile(storage, name, identity, ""))
	}
	return identity, nil
}

func syncPrivateDraftFile(storage *draftStorage, file *os.File) error {
	if storage.syncs != nil {
		storage.syncs.files++
	}
	return file.Sync()
}
