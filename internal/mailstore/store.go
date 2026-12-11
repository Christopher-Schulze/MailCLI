package mailstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"mailcli/internal/mail"
)

type Store struct {
	database                *sql.DB
	versionRoot             string
	databasePath            string
	versionDirectory        *os.File
	storeUUID               string
	activeAccounts          []mailboxLocation
	activeAccountKeys       map[string]struct{}
	accountBindings         mail.AccountBindingStore
	capability              schemaCapability
	senderIdentityScanLimit int

	// The mailbox catalog is memoized for the Store's read-only lifetime (one
	// CLI invocation). Freshness of individual message membership lives in the
	// per-message SQL checks, not here. Only a successful catalog is kept, so
	// a canceled or failed first query is retried. The counter is a test hook.
	mailboxCatalogMu      sync.Mutex
	mailboxCatalogLoaded  bool
	mailboxCatalog        []mailboxRecord
	mailboxCatalogQueries int

	// searchCandidateCountQueries is per-store test instrumentation. Normal
	// searches never touch it; bounded explicit exact-count requests increment it.
	searchCandidateCountQueries atomic.Int64
	// searchCandidateRowsLoaded is per-store test instrumentation. It counts
	// candidate records returned by body-search stream queries, including
	// bounded lookahead rows.
	searchCandidateRowsLoaded atomic.Int64
	// searchMetadataRowsLoaded is per-store test instrumentation. It counts
	// candidate records returned by metadata page queries, including the
	// bounded continuation row.
	searchMetadataRowsLoaded atomic.Int64
	// searchProbeObserved is a per-store test hook that runs after the
	// dangling-metadata probe of a search page; nil in normal use.
	searchProbeObserved func()

	// readMetrics is enabled only by tests that measure message-read work.
	readMetrics *readMetrics

	// mailboxCacheMemo keeps each account's parsed .mboxCache.plist with the
	// identity of the file it came from; mailboxCacheParses counts parses for
	// tests.
	mailboxCacheMemoMu sync.Mutex
	mailboxCacheMemo   map[string]mailboxCacheMemoEntry
	mailboxCacheParses int
}

type mailboxCacheMemoEntry struct {
	cache mailboxCache
	info  os.FileInfo
}

func Open(ctx context.Context, config Config) (*Store, error) {
	senderIdentityScanLimit, err := normalizeSenderIdentityScanLimit(config.SenderIdentityScanLimit)
	if err != nil {
		return nil, err
	}
	versionRoot, err := selectVersionRoot(config)
	if err != nil {
		return nil, err
	}
	accountURLs, err := loadActiveAccountURLs(ctx, config)
	if err != nil {
		return nil, err
	}
	activeKeys := make(map[string]struct{}, len(accountURLs))
	activeAccounts := make([]mailboxLocation, 0, len(accountURLs))
	for _, value := range accountURLs {
		location, err := parseAccountRoot(value)
		if err != nil {
			return nil, operationError(
				"mail_store_preferences_invalid",
				fmt.Sprintf("Mail AccountOrdering contains an unsafe account URL: %v", err),
			)
		}
		key := location.rootKey()
		if _, exists := activeKeys[key]; exists {
			continue
		}
		activeKeys[key] = struct{}{}
		activeAccounts = append(activeAccounts, location)
	}
	versionDirectory, err := openVersionDirectory(versionRoot)
	if err != nil {
		return nil, err
	}
	databasePath := filepath.Join(versionRoot, "MailData", envelopeIndexName)
	database, err := openReadOnlyDatabase(ctx, databasePath)
	if err != nil {
		resultErr := err
		joinCloseError(&resultErr, versionDirectory, "Mail store root")
		return nil, resultErr
	}
	capability, err := validateSchema(ctx, database)
	if err != nil {
		resultErr := err
		if damaged := damagedStoreError(err); damaged != nil {
			resultErr = damaged
		}
		joinCloseError(&resultErr, database, "Envelope Index database")
		joinCloseError(&resultErr, versionDirectory, "Mail store root")
		return nil, resultErr
	}
	accountBindings := config.AccountBindings
	if accountBindings == nil {
		accountBindings = mail.DefaultAccountBindingStore()
	}
	return &Store{
		database: database, versionRoot: versionRoot, databasePath: databasePath, storeUUID: capability.StoreUUID,
		versionDirectory: versionDirectory,
		activeAccounts:   activeAccounts, activeAccountKeys: activeKeys, accountBindings: accountBindings,
		capability:              capability,
		senderIdentityScanLimit: senderIdentityScanLimit,
	}, nil
}

func (s *Store) Close() error {
	return errors.Join(s.database.Close(), s.versionDirectory.Close())
}

func (s *Store) SchemaFingerprint() string {
	return s.capability.Fingerprint
}

func openVersionDirectory(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect Mail store root: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, operationError("unsafe_message_source", "Mail store root is not a regular directory")
	}
	directory, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open Mail store root: %w", err)
	}
	opened, err := directory.Stat()
	if err != nil || !os.SameFile(info, opened) {
		resultErr := error(operationError("store_changed", "Mail store root changed while opening"))
		if err != nil {
			resultErr = fmt.Errorf("inspect opened Mail store root: %w", err)
		}
		joinCloseError(&resultErr, directory, "Mail store root")
		return nil, resultErr
	}
	return directory, nil
}
