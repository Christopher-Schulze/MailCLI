package mailstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/mattn/go-sqlite3"
)

type sqliteConnector struct {
	driver driver.Driver
	dsn    string
}

type sqlitePathIdentity struct {
	root           *os.Root
	parentIdentity os.FileInfo
	identity       os.FileInfo
}

func (c *sqliteConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(c.dsn)
}

func (c *sqliteConnector) Driver() driver.Driver {
	return c.driver
}

func openReadOnlyDatabase(ctx context.Context, path string) (*sql.DB, error) {
	if err := ensureSecureOpenSupported(); err != nil {
		return nil, err
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve Envelope Index path: %w", err)
	}
	pinned, err := pinSQLitePath(absolutePath)
	if err != nil {
		return nil, err
	}
	uri := &url.URL{Scheme: "file", Path: absolutePath}
	query := uri.Query()
	query.Set("mode", "ro")
	query.Set("cache", "private")
	query.Set("_query_only", "1")
	query.Set("_busy_timeout", "1000")
	query.Set("_txlock", "deferred")
	uri.RawQuery = query.Encode()
	verifier, err := newReadConnectionVerifier(absolutePath, pinned)
	if err != nil {
		return nil, errors.Join(err, pinned.root.Close())
	}
	database := sql.OpenDB(&sqliteConnector{
		driver: &sqlite3.SQLiteDriver{
			// Every pooled connection is configured and verified here, so a
			// connection opened later for a search worker holds the same
			// read-only, WAL and file-identity guarantees as the first.
			ConnectHook: func(connection *sqlite3.SQLiteConn) error {
				if err := connection.RegisterFunc(mailboxAccountRootSQLName, mailboxAccountRoot, true); err != nil {
					return err
				}
				if err := connection.RegisterFunc(searchFoldSQLName, foldSearchText, true); err != nil {
					return err
				}
				return verifier.verify(connection)
			},
		},
		dsn: uri.String(),
	})
	database.SetMaxOpenConns(envelopeIndexConnections)
	database.SetMaxIdleConns(envelopeIndexConnections)
	if err := openFirstReadConnection(ctx, database); err != nil {
		resultErr := err
		joinCloseError(&resultErr, database, "Envelope Index database")
		joinCloseError(&resultErr, pinned.root, "Envelope Index parent directory")
		return nil, resultErr
	}
	if err := pinned.root.Close(); err != nil {
		resultErr := fmt.Errorf("close Envelope Index parent directory: %w", err)
		joinCloseError(&resultErr, database, "Envelope Index database")
		return nil, resultErr
	}
	return database, nil
}

func pinSQLitePath(path string) (sqlitePathIdentity, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return sqlitePathIdentity{}, fmt.Errorf("open Envelope Index parent directory: %w", err)
	}
	parentIdentity, err := root.Stat(".")
	if err != nil {
		closeErr := root.Close()
		return sqlitePathIdentity{}, errors.Join(
			fmt.Errorf("inspect Envelope Index parent directory: %w", err), closeErr,
		)
	}
	name := filepath.Base(path)
	file, err := root.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		closeErr := root.Close()
		return sqlitePathIdentity{}, errors.Join(
			fmt.Errorf("open Envelope Index file: %w", err), closeErr,
		)
	}
	identity, err := file.Stat()
	closeErr := file.Close()
	if err != nil {
		return sqlitePathIdentity{}, errors.Join(
			fmt.Errorf("inspect Envelope Index file: %w", err), closeErr, root.Close(),
		)
	}
	if closeErr != nil {
		return sqlitePathIdentity{}, errors.Join(
			fmt.Errorf("close Envelope Index file: %w", closeErr), root.Close(),
		)
	}
	if !identity.Mode().IsRegular() {
		return sqlitePathIdentity{}, errors.Join(
			operationError("unsafe_message_source", "Envelope Index is not a regular file"), root.Close(),
		)
	}
	return sqlitePathIdentity{root: root, parentIdentity: parentIdentity, identity: identity}, nil
}

// readConnectionVerifier configures one Envelope Index connection and proves
// it is query-only, in WAL mode and bound to the pinned database file.
type readConnectionVerifier struct {
	expectedPath          string
	canonicalExpectedPath string
	pinned                sqlitePathIdentity
}

func newReadConnectionVerifier(expectedPath string, pinned sqlitePathIdentity) (readConnectionVerifier, error) {
	canonicalExpectedPath, err := filepath.EvalSymlinks(expectedPath)
	if err != nil {
		return readConnectionVerifier{}, fmt.Errorf("resolve Envelope Index identity: %w", err)
	}
	return readConnectionVerifier{
		expectedPath: expectedPath, canonicalExpectedPath: canonicalExpectedPath, pinned: pinned,
	}, nil
}

// readConnection is the part of a raw driver connection the verifier uses.
// It is asserted at run time because the driver's cgo-free build declares
// SQLiteConn without statement methods.
type readConnection interface {
	driver.ExecerContext
	driver.QueryerContext
}

// verify takes the connect hook's *sqlite3.SQLiteConn as any for the same
// reason as readConnection.
func (v readConnectionVerifier) verify(rawConnection any) error {
	connection, ok := rawConnection.(readConnection)
	if !ok {
		return fmt.Errorf("configure read-only Envelope Index: driver connection %T cannot run statements", rawConnection)
	}
	for _, statement := range []string{
		"PRAGMA trusted_schema=OFF", "PRAGMA temp_store=MEMORY",
	} {
		if _, err := connection.ExecContext(context.Background(), statement, nil); err != nil {
			return fmt.Errorf("configure read-only Envelope Index: %w", err)
		}
	}
	queryOnly, err := readConnectionRows(connection, "PRAGMA query_only")
	if err != nil {
		return fmt.Errorf("read Envelope Index query_only state: %w", err)
	}
	if len(queryOnly) != 1 || len(queryOnly[0]) != 1 || queryOnly[0][0] != int64(1) {
		return operationError("mail_store_not_read_only", "Envelope Index connection is not query-only")
	}
	journal, err := readConnectionRows(connection, "PRAGMA journal_mode")
	if err != nil {
		return fmt.Errorf("read Envelope Index journal mode: %w", err)
	}
	journalMode := ""
	if len(journal) == 1 && len(journal[0]) == 1 {
		journalMode, _ = journal[0][0].(string)
	}
	if journalMode != "wal" {
		return operationError(
			"unsupported_mail_store_schema",
			fmt.Sprintf("Envelope Index journal mode is %q, want WAL", journalMode),
		)
	}
	databases, err := readConnectionRows(connection, "PRAGMA database_list")
	if err != nil {
		return fmt.Errorf("read Envelope Index database list: %w", err)
	}
	for _, row := range databases {
		if len(row) < 3 {
			return fmt.Errorf("scan Envelope Index database list: %d columns, want 3", len(row))
		}
		name, nameOK := row[1].(string)
		actualPath, pathOK := row[2].(string)
		if !nameOK || !pathOK {
			return fmt.Errorf("scan Envelope Index database list: unexpected column types %T, %T", row[1], row[2])
		}
		if name != "main" {
			continue
		}
		canonicalActualPath, err := filepath.EvalSymlinks(actualPath)
		if err != nil {
			return fmt.Errorf("resolve opened Envelope Index identity: %w", err)
		}
		if filepath.Clean(canonicalActualPath) != filepath.Clean(v.canonicalExpectedPath) {
			return operationError(
				"mail_store_path_mismatch",
				fmt.Sprintf("SQLite opened %q, expected Envelope Index %q", actualPath, v.expectedPath),
			)
		}
		if err := verifySQLiteIdentity(v.expectedPath, actualPath, v.pinned); err != nil {
			return err
		}
	}
	return nil
}

// readConnectionRows reads every row of a small pragma result on a raw
// driver connection; the connect hook has no caller context.
func readConnectionRows(connection readConnection, query string) (result [][]driver.Value, resultErr error) {
	rows, err := connection.QueryContext(context.Background(), query, nil)
	if err != nil {
		return nil, err
	}
	defer joinCloseError(&resultErr, rows, "Envelope Index pragma rows")
	columns := len(rows.Columns())
	for {
		row := make([]driver.Value, columns)
		if err := rows.Next(row); err != nil {
			if errors.Is(err, io.EOF) {
				return result, nil
			}
			return nil, err
		}
		result = append(result, row)
	}
}

// openFirstReadConnection opens one pooled connection so the connect hook
// verifies the database before the store is used, keeping a typed refusal
// from the hook, naming a damaged database and classifying any other failure
// as unavailable.
func openFirstReadConnection(ctx context.Context, database *sql.DB) error {
	connection, err := database.Conn(ctx)
	if err != nil {
		if _, ok := errors.AsType[interface {
			ErrorCode() string
			error
		}](err); ok {
			return err
		}
		if damaged := damagedStoreError(err); damaged != nil {
			return damaged
		}
		return operationError("mail_store_unavailable", fmt.Sprintf("open Envelope Index read-only: %v", err))
	}
	if err := connection.Close(); err != nil {
		return fmt.Errorf("close Envelope Index connection: %w", err)
	}
	return nil
}

func verifySQLiteIdentity(expectedPath string, actualPath string, expected sqlitePathIdentity) error {
	actualInfo, err := os.Stat(actualPath)
	if err != nil {
		return fmt.Errorf("inspect opened Envelope Index identity: %w", err)
	}
	parentInfo, err := os.Stat(filepath.Dir(actualPath))
	if err != nil {
		return fmt.Errorf("inspect opened Envelope Index parent identity: %w", err)
	}
	if !actualInfo.Mode().IsRegular() || !os.SameFile(expected.identity, actualInfo) ||
		!parentInfo.IsDir() || !os.SameFile(expected.parentIdentity, parentInfo) {
		return operationError(
			"mail_store_path_mismatch",
			fmt.Sprintf("SQLite opened a different Envelope Index file at %q, expected %q", actualPath, expectedPath),
		)
	}
	return nil
}
