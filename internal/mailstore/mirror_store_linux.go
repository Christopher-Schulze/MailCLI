//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

var (
	ErrLinuxMirrorSchema     = errors.New("unsupported Linux mail database schema")
	ErrLinuxMirrorIdentity   = errors.New("the Linux mail database does not match its private store identity")
	ErrLinuxMirrorFilesystem = errors.New("the Linux mail database requires a local filesystem with SQLite locking")
	ErrLinuxMirrorReadOnly   = errors.New("the Linux mail database is read-only")
	ErrLinuxMirrorBusy       = errors.New("the Linux mail database writer is busy")
	ErrLinuxMirrorSpace      = errors.New("the Linux mail store has insufficient disk space")
	ErrLinuxMirrorPermission = errors.New("access to the Linux mail store was denied")
	ErrLinuxMirrorIO         = errors.New("the Linux mail store encountered an I/O failure")
)

const (
	CodeLinuxMirrorDiskSpace = "disk_space"
	CodeLinuxMirrorChanged   = "mailbox_observation_changed"
	CodeLinuxMirrorStore     = "linux_mail_store_unavailable"
)

const (
	mirrorDatabaseName   = "mail.sqlite3"
	mirrorWriteDeadline  = 5 * time.Second
	mirrorBusyRetryDelay = 20 * time.Millisecond
	mirrorMinimumSQLite  = 3051003
)

type LinuxMirrorOpenMode uint8

const (
	LinuxMirrorOpenExisting LinuxMirrorOpenMode = iota
	LinuxMirrorCreate
	LinuxMirrorReadOnly
)

type LinuxMirror struct {
	database           *sql.DB
	root               *os.File
	directory          string
	databaseStat       unix.Stat_t
	readOnly           bool
	hasSearchDocuments bool
	storeID            string
	restoreEpoch       string
	// catalog shares the decoded account catalog between the profile
	// verifications of this handle.
	catalog accounts.CatalogSnapshot
}

// OpenLinuxMirror opens only this installation's Linux-owned mutable store.
// A read-only open never creates the store or runs migrations.
func OpenLinuxMirror(ctx context.Context, paths statepaths.Paths, mode LinuxMirrorOpenMode) (_ *LinuxMirror, resultErr error) {
	if mode > LinuxMirrorReadOnly {
		return nil, errors.New("invalid Linux mail database open mode")
	}
	if _, version, _ := sqlite3.Version(); version < mirrorMinimumSQLite {
		return nil, fmt.Errorf("%w: embedded SQLite requires the WAL-reset fix", ErrLinuxMirrorSchema)
	}
	directory := filepath.Join(paths.Data, "mirror")
	root, err := privatefile.OpenDirectory(ctx, directory, mode == LinuxMirrorCreate)
	if err != nil {
		return nil, fmt.Errorf("open Linux mail database directory: %w", err)
	}
	store := &LinuxMirror{root: root, directory: directory, readOnly: mode == LinuxMirrorReadOnly}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, store.Close())
		}
	}()
	if err := verifyMirrorFilesystem(root); err != nil {
		return nil, err
	}
	initial, err := mirrorFileIdentity(root, mirrorDatabaseName)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	storeID, err := paths.ReadStoreID(ctx)
	if errors.Is(err, statepaths.ErrStoreIdentityMissing) && mode == LinuxMirrorCreate && initial.Ino == 0 {
		storeID, err = paths.EnsureStoreID(ctx)
	}
	if err != nil {
		return nil, errors.Join(ErrLinuxMirrorIdentity, err)
	}
	store.storeID = storeID
	store.restoreEpoch, err = paths.RestoreEpoch(ctx)
	if err != nil {
		return nil, err
	}
	if initial.Ino == 0 && mode == LinuxMirrorCreate {
		if err := createMirrorDatabaseFile(root); err != nil {
			return nil, err
		}
	}
	store.databaseStat, err = mirrorFileIdentity(root, mirrorDatabaseName)
	if err != nil {
		return nil, err
	}
	if err := store.verifyFiles(ctx); err != nil {
		return nil, classifyMirrorError(err)
	}
	uri := &url.URL{Scheme: "file", Path: filepath.Join("/proc/self/fd", strconv.FormatUint(uint64(root.Fd()), 10), mirrorDatabaseName)}
	query := uri.Query()
	query.Set("mode", "rw")
	if store.readOnly {
		query.Set("mode", "ro")
		query.Set("_query_only", "1")
	} else {
		query.Set("_txlock", "immediate")
	}
	query.Set("cache", "private")
	query.Set("_busy_timeout", "100")
	query.Set("_foreign_keys", "1")
	query.Set("_synchronous", "FULL")
	uri.RawQuery = query.Encode()
	store.database = sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{
		ConnectHook: func(connection *sqlite3.SQLiteConn) error {
			if err := connection.RegisterFunc(mirrorThreadIdentityFunction, mirrorHeaderThreadIdentity, true); err != nil {
				return err
			}
			if err := connection.RegisterFunc(mirrorThreadParentFunction, mirrorHeaderThreadParent, true); err != nil {
				return err
			}
			if err := connection.RegisterFunc(mirrorSearchFieldsSQL, mirrorSearchFields, true); err != nil {
				return err
			}
			return connection.RegisterFunc(mirrorSearchHeadersSQL, filterMirrorSearchHeaders, true)
		},
	}, dsn: uri.String()})
	store.database.SetMaxOpenConns(4)
	store.database.SetMaxIdleConns(2)
	var fts5 bool
	if err := store.database.QueryRowContext(ctx, "SELECT sqlite_compileoption_used('ENABLE_FTS5')").Scan(&fts5); err != nil {
		return nil, classifyMirrorError(err)
	}
	if !fts5 {
		return nil, fmt.Errorf("%w: embedded SQLite requires FTS5", ErrLinuxMirrorSchema)
	}
	if mode == LinuxMirrorCreate {
		wait, cancel := context.WithTimeout(ctx, mirrorWriteDeadline)
		defer cancel()
		err = store.retryWrite(ctx, wait, func(ctx context.Context, transaction *sql.Tx) error {
			if err := initializeLinuxMirror(ctx, transaction, storeID); err != nil || store.restoreEpoch == "" {
				return err
			}
			epoch, err := paths.RestoreEpoch(ctx)
			if err != nil || epoch != store.restoreEpoch {
				return errors.Join(statepaths.ErrRestoreMarker, err)
			}
			_, err = transaction.ExecContext(ctx, `UPDATE mirror_identity SET reference_epoch = ?
WHERE singleton = 1 AND reference_epoch <> ?`, epoch, epoch)
			return err
		})
	} else {
		_, err = readMirrorIdentity(ctx, store.database, storeID)
	}
	if err != nil {
		return nil, err
	}
	var schemaVersion int
	if err := store.database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); err != nil {
		return nil, classifyMirrorError(err)
	}
	store.hasSearchDocuments = schemaVersion >= 4
	wal := "PRAGMA journal_mode"
	if !store.readOnly {
		wal = "PRAGMA journal_mode = WAL"
	}
	var journal string
	if err := store.database.QueryRowContext(ctx, wal).Scan(&journal); err != nil {
		return nil, classifyMirrorError(err)
	}
	if journal != "wal" {
		return nil, ErrLinuxMirrorFilesystem
	}
	if !store.readOnly && mode == LinuxMirrorCreate {
		if err := store.root.Sync(); err != nil {
			return nil, &privatefile.PublicationError{Err: err}
		}
	}
	if err := store.verifyFiles(ctx); err != nil {
		return nil, err
	}
	return store, nil
}

func (store *LinuxMirror) Close() error {
	if store == nil {
		return nil
	}
	var databaseErr error
	if store.database != nil {
		databaseErr = store.database.Close()
	}
	return errors.Join(databaseErr, store.root.Close())
}

// OpenLinuxMirrorForCommand returns an empty read-only view before the first
// synchronization. A writable command initializes or migrates the mirror.
func OpenLinuxMirrorForCommand(ctx context.Context, paths statepaths.Paths, write bool) (*LinuxMirror, error) {
	mode := LinuxMirrorReadOnly
	if write {
		mode = LinuxMirrorCreate
	}
	store, err := OpenLinuxMirror(ctx, paths, mode)
	if !write && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if !write && err != nil {
		return nil, mirrorDiagnosticError(ctx, "open local mirror", err)
	}
	return store, err
}

func LinuxMirrorErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrLinuxMirrorSourceQuota):
		return "account_source_budget"
	case errors.Is(err, ErrLinuxMirrorSpace):
		return CodeLinuxMirrorDiskSpace
	case errors.Is(err, ErrLinuxMirrorStale):
		return CodeLinuxMirrorChanged
	case errors.Is(err, ErrLinuxMirrorNotFound):
		return "not_found"
	case errors.Is(err, ErrLinuxMirrorSchema), errors.Is(err, ErrLinuxMirrorFilesystem),
		errors.Is(err, ErrLinuxMirrorIdentity), errors.Is(err, ErrLinuxMirrorPermission), errors.Is(err, privatefile.ErrUnsafe):
		return CodeLinuxMirrorStore
	}
	return ""
}

func (store *LinuxMirror) Identity(ctx context.Context) (LinuxMirrorIdentity, error) {
	if err := store.verifyFiles(ctx); err != nil {
		return LinuxMirrorIdentity{}, classifyMirrorError(err)
	}
	identity, err := readMirrorIdentity(ctx, store.database, store.storeID)
	if err == nil && store.restoreEpoch != "" {
		identity.ReferenceEpoch = store.restoreEpoch
	}
	return identity, classifyMirrorError(err)
}

// linuxReferenceIdentity is the one reference identity every Linux
// server-ref issuer and reader uses: the mirror's identity (with its restore
// epoch) when a mirror exists, else the restore epoch of a valid restore
// marker, else the store ID.
func linuxReferenceIdentity(ctx context.Context, paths statepaths.Paths, store *LinuxMirror, storeID string) (LinuxMirrorIdentity, error) {
	if store != nil {
		identity, err := store.Identity(ctx)
		if err != nil {
			return LinuxMirrorIdentity{}, err
		}
		if identity.StoreID != storeID {
			return LinuxMirrorIdentity{}, ErrLinuxMirrorIdentity
		}
		return identity, nil
	}
	identity := LinuxMirrorIdentity{StoreID: storeID, ReferenceEpoch: storeID}
	epoch, err := paths.RestoreEpoch(ctx)
	if err != nil {
		return LinuxMirrorIdentity{}, err
	}
	if epoch != "" {
		identity.ReferenceEpoch = epoch
	}
	return identity, nil
}

func verifyMirrorFilesystem(directory *os.File) error {
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(directory.Fd()), &filesystem); err != nil {
		return errors.Join(ErrLinuxMirrorFilesystem, err)
	}
	switch filesystem.Type {
	case unix.NFS_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC, unix.V9FS_MAGIC, unix.AFS_SUPER_MAGIC:
		return ErrLinuxMirrorFilesystem
	}
	return nil
}

func createMirrorDatabaseFile(root *os.File) error {
	fd, err := unix.Openat(int(root.Fd()), mirrorDatabaseName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.EEXIST) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(unix.Close(fd), root.Sync())
}

func mirrorFileIdentity(root *os.File, name string) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(root.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return stat, err
	}
	if stat.Mode != unix.S_IFREG|0o600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return stat, fmt.Errorf("%w: unsafe SQLite file %s", privatefile.ErrUnsafe, name)
	}
	return stat, nil
}

func (store *LinuxMirror) verifyFiles(ctx context.Context) error {
	current, err := privatefile.OpenDirectory(ctx, store.directory, false)
	if err != nil {
		return errors.Join(privatefile.ErrChanged, err)
	}
	wanted, rootErr := store.root.Stat()
	observed, statErr := current.Stat()
	if err := errors.Join(rootErr, statErr, current.Close()); err != nil {
		return err
	}
	if !os.SameFile(wanted, observed) {
		return privatefile.ErrChanged
	}
	observedFile, err := mirrorFileIdentity(store.root, mirrorDatabaseName)
	if err != nil {
		return err
	}
	if observedFile.Ino != store.databaseStat.Ino || observedFile.Dev != store.databaseStat.Dev {
		return privatefile.ErrChanged
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := mirrorFileIdentity(store.root, mirrorDatabaseName+suffix); err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	return nil
}

func (store *LinuxMirror) write(ctx context.Context, apply func(context.Context, *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, mirrorWriteDeadline)
	defer cancel()
	return store.retryWrite(ctx, ctx, apply)
}

// Schema construction owns the writer once it starts and uses the caller's context.
// Lock contention still uses the ordinary write budget.
func (store *LinuxMirror) retryWrite(ctx, wait context.Context, apply func(context.Context, *sql.Tx) error) error {
	if store.readOnly {
		return ErrLinuxMirrorReadOnly
	}
	var busy error
	for {
		err := classifyMirrorError(store.writeTransaction(ctx, apply))
		if !errors.Is(err, ErrLinuxMirrorBusy) {
			if err != nil && busy != nil && ctx.Err() != nil {
				return errors.Join(busy, err)
			}
			return err
		}
		busy = err
		timer := time.NewTimer(mirrorBusyRetryDelay)
		select {
		case <-wait.Done():
			timer.Stop()
			return errors.Join(err, wait.Err())
		case <-timer.C:
		}
	}
}

func (store *LinuxMirror) writeTransaction(ctx context.Context, apply func(context.Context, *sql.Tx) error) (resultErr error) {
	if err := store.verifyFiles(ctx); err != nil {
		return err
	}
	transaction, err := store.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if err := apply(ctx, transaction); err != nil {
		return err
	}
	if err := store.verifyFiles(ctx); err != nil {
		return err
	}
	return transaction.Commit()
}

func classifyMirrorError(err error) error {
	switch {
	case errors.Is(err, privatefile.ErrBlobFilesystem):
		return errors.Join(ErrLinuxMirrorFilesystem, err)
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return errors.Join(ErrLinuxMirrorSpace, err)
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return errors.Join(ErrLinuxMirrorPermission, err)
	case errors.Is(err, unix.EROFS):
		return errors.Join(ErrLinuxMirrorReadOnly, err)
	case errors.Is(err, unix.EIO):
		return errors.Join(ErrLinuxMirrorIO, err)
	}
	if sqliteError, ok := errors.AsType[sqlite3.Error](err); ok {
		switch sqliteError.Code {
		case sqlite3.ErrBusy, sqlite3.ErrLocked:
			return errors.Join(ErrLinuxMirrorBusy, err)
		case sqlite3.ErrReadonly:
			return errors.Join(ErrLinuxMirrorReadOnly, err)
		case sqlite3.ErrFull:
			return errors.Join(ErrLinuxMirrorSpace, err)
		case sqlite3.ErrPerm, sqlite3.ErrAuth:
			return errors.Join(ErrLinuxMirrorPermission, err)
		case sqlite3.ErrIoErr:
			return errors.Join(ErrLinuxMirrorIO, err)
		}
	}
	return err
}
