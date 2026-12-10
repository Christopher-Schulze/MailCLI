//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"mailcli/internal/mailref"
)

const (
	mirrorThreadSchemaVersion   = 7
	mirrorScopedSearchVersion   = 8
	mirrorDeferredCursorVersion = 9
	mirrorAccessPathVersion     = 10
	mirrorTriggerCleanupVersion = 11
	mirrorSearchColumnsVersion  = 12
	mirrorFlagTriggerVersion    = 13
	mirrorSearchMarkerVersion   = 14
	mirrorSearchPairsVersion    = 15
	mirrorSearchTailVersion     = 16
	mirrorPairsDropVersion      = 17
	mirrorSchemaVersion         = mirrorPairsDropVersion
	mirrorApplicationID         = 0x4d434c49
	// mirrorSearchFoldVersion marks rows whose stored search columns hold the
	// current fold; rows with another value are refolded by the backfill.
	mirrorSearchFoldVersion = 1
)

const mirrorSchemaSQL = `
CREATE TABLE mirror_identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    store_id TEXT NOT NULL,
    reference_epoch TEXT NOT NULL,
    index_generation INTEGER NOT NULL CHECK (index_generation > 0)
) STRICT;
CREATE TABLE mirror_accounts (
    id TEXT PRIMARY KEY,
    source_bytes INTEGER NOT NULL DEFAULT 0 CHECK (source_bytes >= 0)
) STRICT;
CREATE TABLE mirror_mailboxes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL REFERENCES mirror_accounts(id),
    server_name TEXT NOT NULL,
    delimiter TEXT NOT NULL,
    roles TEXT NOT NULL,
    selectable INTEGER NOT NULL CHECK (selectable IN (0, 1)),
    uid_validity INTEGER NOT NULL CHECK (uid_validity BETWEEN 0 AND 4294967295),
    revision INTEGER NOT NULL CHECK (revision > 0),
    observed_at INTEGER,
    checkpoint_uid INTEGER CHECK (checkpoint_uid BETWEEN 1 AND 4294967295),
    inventory_complete INTEGER NOT NULL DEFAULT 0 CHECK (inventory_complete IN (0, 1)),
    UNIQUE (account_id, id),
    UNIQUE (account_id, server_name)
) STRICT;
CREATE TABLE mirror_mailbox_generations (
    account_id TEXT NOT NULL,
    mailbox_id INTEGER NOT NULL,
    uid_validity INTEGER NOT NULL CHECK (uid_validity BETWEEN 1 AND 4294967295),
    PRIMARY KEY (account_id, mailbox_id, uid_validity),
    FOREIGN KEY (account_id, mailbox_id) REFERENCES mirror_mailboxes(account_id, id)
) STRICT;
CREATE TABLE mirror_sources (
    account_id TEXT NOT NULL REFERENCES mirror_accounts(id),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    octet_length INTEGER NOT NULL CHECK (octet_length BETWEEN 0 AND 1073741824),
    PRIMARY KEY (account_id, sha256)
) STRICT;
CREATE TABLE mirror_memberships (
    account_id TEXT NOT NULL,
    mailbox_id INTEGER NOT NULL,
    uid_validity INTEGER NOT NULL CHECK (uid_validity BETWEEN 1 AND 4294967295),
    uid INTEGER NOT NULL CHECK (uid BETWEEN 1 AND 4294967295),
    internal_date INTEGER,
    flags TEXT NOT NULL,
    message_id TEXT NOT NULL,
    provider_object_id TEXT,
    headers BLOB NOT NULL CHECK (length(headers) <= 65536),
    observed_revision INTEGER NOT NULL CHECK (observed_revision > 0),
    source_hash TEXT,
    raw_state TEXT NOT NULL DEFAULT 'missing' CHECK (raw_state IN ('missing', 'complete', 'oversize', 'deferred', 'unavailable')),
    parse_state TEXT NOT NULL DEFAULT 'pending' CHECK (parse_state IN ('pending', 'complete', 'partial', 'invalid')),
    index_generation INTEGER NOT NULL DEFAULT 0 CHECK (index_generation >= 0),
    CHECK ((raw_state = 'complete') = (source_hash IS NOT NULL)),
    CHECK (parse_state = 'pending' OR source_hash IS NOT NULL),
    CHECK (index_generation = 0 OR parse_state = 'complete'),
    PRIMARY KEY (account_id, mailbox_id, uid_validity, uid),
    FOREIGN KEY (account_id, mailbox_id, uid_validity) REFERENCES mirror_mailbox_generations(account_id, mailbox_id, uid_validity),
    FOREIGN KEY (account_id, source_hash) REFERENCES mirror_sources(account_id, sha256)
) STRICT;
CREATE INDEX mirror_memberships_mailbox_date
    ON mirror_memberships(account_id, mailbox_id, uid_validity, internal_date DESC, uid DESC);
CREATE INDEX mirror_memberships_account_date
    ON mirror_memberships(account_id, internal_date DESC, mailbox_id, uid_validity, uid);
CREATE TABLE mirror_relations (
    account_id TEXT NOT NULL,
    mailbox_id INTEGER NOT NULL,
    uid_validity INTEGER NOT NULL,
    uid INTEGER NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    kind TEXT NOT NULL CHECK (kind IN ('reference', 'in_reply_to')),
    message_id TEXT NOT NULL,
    evidence_state TEXT NOT NULL CHECK (evidence_state IN ('observed', 'partial', 'unresolved')),
    PRIMARY KEY (account_id, mailbox_id, uid_validity, uid, kind, ordinal),
    FOREIGN KEY (account_id, mailbox_id, uid_validity, uid)
        REFERENCES mirror_memberships(account_id, mailbox_id, uid_validity, uid) ON DELETE CASCADE
) STRICT;
CREATE TABLE mirror_attachments (
    account_id TEXT NOT NULL,
    mailbox_id INTEGER NOT NULL,
    uid_validity INTEGER NOT NULL,
    uid INTEGER NOT NULL,
    part TEXT NOT NULL,
    filename TEXT NOT NULL,
    evidence_state TEXT NOT NULL CHECK (evidence_state IN ('observed', 'partial', 'unresolved')),
    PRIMARY KEY (account_id, mailbox_id, uid_validity, uid, part),
    FOREIGN KEY (account_id, mailbox_id, uid_validity, uid)
        REFERENCES mirror_memberships(account_id, mailbox_id, uid_validity, uid) ON DELETE CASCADE
) STRICT;
CREATE TABLE mirror_effects (
    account_id TEXT NOT NULL REFERENCES mirror_accounts(id),
    operation_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    phase TEXT NOT NULL,
    certainty TEXT NOT NULL CHECK (certainty IN ('none', 'complete', 'partial', 'unknown')),
    evidence BLOB NOT NULL CHECK (length(evidence) <= 1048576),
    PRIMARY KEY (account_id, operation_id)
) STRICT;`

const mirrorSyncSchemaSQL = `
ALTER TABLE mirror_mailboxes ADD COLUMN display_path TEXT NOT NULL DEFAULT '[]';
ALTER TABLE mirror_mailboxes ADD COLUMN server_object_id TEXT NOT NULL DEFAULT '';
ALTER TABLE mirror_mailboxes ADD COLUMN catalog_state TEXT NOT NULL DEFAULT 'listed' CHECK (catalog_state IN ('listed', 'missing'));
CREATE INDEX mirror_mailboxes_server_object ON mirror_mailboxes(account_id, server_object_id) WHERE server_object_id <> '';
ALTER TABLE mirror_memberships ADD COLUMN present INTEGER NOT NULL DEFAULT 1 CHECK (present IN (0, 1));
ALTER TABLE mirror_memberships ADD COLUMN declared_octets INTEGER CHECK (declared_octets >= 0);
ALTER TABLE mirror_memberships ADD COLUMN header_partial INTEGER NOT NULL DEFAULT 0 CHECK (header_partial IN (0, 1));
ALTER TABLE mirror_sources ADD COLUMN file_stamp TEXT NOT NULL DEFAULT '';
ALTER TABLE mirror_sources ADD COLUMN health TEXT NOT NULL DEFAULT 'verified' CHECK (health IN ('verified', 'missing', 'corrupt', 'inaccessible'));
CREATE INDEX mirror_memberships_current_source
    ON mirror_memberships(account_id, mailbox_id, uid_validity, uid DESC)
    WHERE present = 1 AND raw_state IN ('missing', 'deferred', 'unavailable');
CREATE TABLE mirror_sync_catalog (
    account_id TEXT PRIMARY KEY REFERENCES mirror_accounts(id),
    observed_at INTEGER NOT NULL,
    include_paths TEXT NOT NULL,
    exclude_paths TEXT NOT NULL,
    entries TEXT NOT NULL,
    listed_mailboxes INTEGER NOT NULL CHECK (listed_mailboxes >= 0),
    selected_mailboxes INTEGER NOT NULL CHECK (selected_mailboxes BETWEEN 0 AND listed_mailboxes)
) STRICT;
CREATE TABLE mirror_sync_progress (
    account_id TEXT NOT NULL,
    mailbox_id INTEGER NOT NULL,
    uid_validity INTEGER NOT NULL,
    covered_uid_next INTEGER NOT NULL CHECK (covered_uid_next BETWEEN 1 AND 4294967295),
    prefix_target INTEGER NOT NULL DEFAULT 0 CHECK (prefix_target BETWEEN 0 AND 4294967295),
    prefix_before INTEGER NOT NULL DEFAULT 0 CHECK (prefix_before BETWEEN 0 AND 4294967295),
    history_before INTEGER NOT NULL DEFAULT 0 CHECK (history_before BETWEEN 0 AND 4294967295),
    history_complete INTEGER NOT NULL DEFAULT 0 CHECK (history_complete IN (0, 1)),
    highest_mod_sequence TEXT NOT NULL DEFAULT '0',
    audit_after_digest TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (account_id, mailbox_id, uid_validity),
    FOREIGN KEY (account_id, mailbox_id, uid_validity) REFERENCES mirror_mailbox_generations(account_id, mailbox_id, uid_validity)
) STRICT;`

const mirrorReadSchemaSQL = `
ALTER TABLE mirror_sync_catalog ADD COLUMN endpoint_scope BLOB NOT NULL DEFAULT X''
    CHECK (length(endpoint_scope) IN (0, 32));`

const mirrorVerificationSchemaSQL = `
ALTER TABLE mirror_sync_progress ADD COLUMN verify_before INTEGER NOT NULL DEFAULT 0
    CHECK (verify_before BETWEEN 0 AND 4294967295);
ALTER TABLE mirror_sync_progress ADD COLUMN verify_target INTEGER NOT NULL DEFAULT 0
    CHECK (verify_target BETWEEN 0 AND 4294967295);
ALTER TABLE mirror_sync_progress ADD COLUMN verify_mod_sequence TEXT NOT NULL DEFAULT '0';
UPDATE mirror_sync_progress SET highest_mod_sequence = '0' WHERE highest_mod_sequence <> '0';
PRAGMA user_version = 5;`

const mirrorCollectionSchemaSQL = `
CREATE INDEX mirror_memberships_retired_source ON mirror_memberships(account_id, source_hash)
    WHERE present = 0 AND source_hash IS NOT NULL;
PRAGMA user_version = 6;`

// Rebuild these indexes in a schema migration if the thread parser semantics change.
const (
	mirrorThreadIdentityFunction = "mailcli_mirror_thread_identity_v1"
	mirrorThreadParentFunction   = "mailcli_mirror_thread_parent_v1"
)

const mirrorThreadSchemaSQL = `
CREATE INDEX mirror_memberships_thread_identity ON mirror_memberships(account_id, ` + mirrorThreadIdentityFunction + `(headers))
    WHERE present = 1 AND header_partial = 0 AND message_id <> '';
CREATE INDEX mirror_memberships_thread_parent ON mirror_memberships(account_id, ` + mirrorThreadParentFunction + `(headers))
    WHERE present = 1 AND header_partial = 0 AND message_id <> '';
PRAGMA user_version = 7;`

// The deferred source retry pass resumes after this (declared_octets, uid)
// position; zero means the start. A new UIDVALIDITY row starts at zero.
const mirrorDeferredCursorSchemaSQL = `
ALTER TABLE mirror_sync_progress ADD COLUMN deferred_after_octets INTEGER NOT NULL DEFAULT 0
    CHECK (deferred_after_octets >= 0);
ALTER TABLE mirror_sync_progress ADD COLUMN deferred_after_uid INTEGER NOT NULL DEFAULT 0
    CHECK (deferred_after_uid BETWEEN 0 AND 4294967295);
` + mirrorSourceStampTriggerSQL + `
PRAGMA user_version = 9;`

// Each raw source queue gets the partial index that matches its filter and
// order: missing and unavailable sources newest first, deferred sources by
// declared size and then newest first. A full quota probes verified sources
// by exact size.
const mirrorAccessPathSchemaSQL = `
DROP INDEX mirror_memberships_current_source;
CREATE INDEX mirror_memberships_raw_queue
    ON mirror_memberships(account_id, mailbox_id, uid_validity, uid DESC)
    WHERE present = 1 AND declared_octets IS NOT NULL AND raw_state IN ('missing', 'unavailable');
CREATE INDEX mirror_memberships_deferred_queue
    ON mirror_memberships(account_id, mailbox_id, uid_validity, declared_octets, uid DESC)
    WHERE present = 1 AND declared_octets IS NOT NULL AND raw_state = 'deferred';
CREATE INDEX mirror_sources_verified_length ON mirror_sources(account_id, octet_length) WHERE health = 'verified';
PRAGMA user_version = 10;`

// Since schema 8 search tokens and sync --check bind per-account and
// per-mailbox revisions, so the schema 4 triggers that advance the global
// mirror_identity.search_revision on every write only cost write time. The
// column stays for read-only opens of stores below schema 8.
const mirrorTriggerCleanupSchemaSQL = `
DROP TRIGGER IF EXISTS mirror_memberships_search_INSERT;
DROP TRIGGER IF EXISTS mirror_memberships_search_UPDATE;
DROP TRIGGER IF EXISTS mirror_memberships_search_DELETE;
DROP TRIGGER IF EXISTS mirror_mailboxes_search_INSERT;
DROP TRIGGER IF EXISTS mirror_mailboxes_search_UPDATE;
DROP TRIGGER IF EXISTS mirror_mailboxes_search_DELETE;
DROP TRIGGER IF EXISTS mirror_sync_catalog_search_INSERT;
DROP TRIGGER IF EXISTS mirror_sync_catalog_search_UPDATE;
DROP TRIGGER IF EXISTS mirror_sync_catalog_search_DELETE;
DROP TRIGGER IF EXISTS mirror_sources_search_INSERT;
DROP TRIGGER IF EXISTS mirror_sources_search_UPDATE;
DROP TRIGGER IF EXISTS mirror_sources_search_DELETE;
DROP TRIGGER IF EXISTS mirror_search_documents_search_INSERT;
DROP TRIGGER IF EXISTS mirror_search_documents_search_UPDATE;
DROP TRIGGER IF EXISTS mirror_search_documents_search_DELETE;
PRAGMA user_version = 11;`

// Schema 12 stores what search and list evaluated per row: the folded header
// fields and their parse state (mailcli_mirror_search_fields) and the bits of
// \Seen (1), \Flagged (2) and \Deleted (4). Triggers fill them on every write
// of headers or flags; rows from before are filled by the bounded backfill,
// and queries use the old per-row path for a row without the current fold.
var mirrorSearchColumnsSchemaSQL = fmt.Sprintf(`
ALTER TABLE mirror_memberships ADD COLUMN search_version INTEGER;
ALTER TABLE mirror_memberships ADD COLUMN search_state INTEGER;
ALTER TABLE mirror_memberships ADD COLUMN search_sender TEXT;
ALTER TABLE mirror_memberships ADD COLUMN search_subject TEXT;
ALTER TABLE mirror_memberships ADD COLUMN search_recipients TEXT;
ALTER TABLE mirror_memberships ADD COLUMN flag_bits INTEGER;
CREATE INDEX mirror_memberships_search_backfill ON mirror_memberships(account_id) WHERE search_version IS NOT %[1]d;
CREATE TRIGGER mirror_memberships_search_columns_INSERT AFTER INSERT ON mirror_memberships BEGIN %[2]s END;
CREATE TRIGGER mirror_memberships_search_columns_UPDATE AFTER UPDATE OF headers, flags ON mirror_memberships BEGIN %[2]s END;
PRAGMA user_version = 12;`, mirrorSearchFoldVersion, mirrorSearchColumnsUpdateSQL)

// mirrorSearchColumnsUpdateSQL refolds the header fields of NEW and renews
// its flag bits.
var mirrorSearchColumnsUpdateSQL = fmt.Sprintf(`
UPDATE mirror_memberships SET search_version = %d,
(search_state, search_sender, search_subject, search_recipients) = (SELECT json_extract(v, '$[0]'), json_extract(v, '$[1]'),
    json_extract(v, '$[2]'), json_extract(v, '$[3]') FROM (SELECT %s(NEW.headers) AS v)),
flag_bits = %s
WHERE account_id = NEW.account_id AND mailbox_id = NEW.mailbox_id AND uid_validity = NEW.uid_validity AND uid = NEW.uid;`,
	mirrorSearchFoldVersion, mirrorSearchFieldsSQL, mirrorFlagBitsSQL)

const mirrorFlagBitsSQL = `(SELECT COALESCE(max(lower(f.value) = '\seen'), 0) | (COALESCE(max(lower(f.value) = '\flagged'), 0) << 1)
    | (COALESCE(max(lower(f.value) = '\deleted'), 0) << 2) FROM json_each(NEW.flags) f)`

// Schema 13 splits the update trigger: a flag verification window rewrites
// every message's flags, and a changed flag list now renews only the flag
// bits instead of refolding the headers. The flag trigger runs only when the
// flags changed. The header trigger runs when the headers changed or the row
// lacks the current fold, which the backfill's rewrite of unchanged headers
// relies on; it keeps renewing the bits, so a row that gains the current fold
// always has them.
var mirrorFlagTriggerSchemaSQL = fmt.Sprintf(`
DROP TRIGGER mirror_memberships_search_columns_UPDATE;
CREATE TRIGGER mirror_memberships_search_columns_UPDATE AFTER UPDATE OF headers ON mirror_memberships
WHEN OLD.headers IS NOT NEW.headers OR NEW.search_version IS NOT %d BEGIN %s END;
CREATE TRIGGER mirror_memberships_flag_bits_UPDATE AFTER UPDATE OF flags ON mirror_memberships
WHEN OLD.flags IS NOT NEW.flags BEGIN
UPDATE mirror_memberships SET flag_bits = %s
WHERE account_id = NEW.account_id AND mailbox_id = NEW.mailbox_id AND uid_validity = NEW.uid_validity AND uid = NEW.uid; END;
PRAGMA user_version = 13;`, mirrorSearchFoldVersion, mirrorSearchColumnsUpdateSQL, mirrorFlagBitsSQL)

// Schema 14 keeps the search marker exact: a membership whose
// index_generation is the current generation is qualified for the index.
// Every statement that renews an original's file stamp or changes its health
// resets the marker of its memberships in the same statement, unless the
// original stays verified with a document of the new stamp. A membership
// never changes its original (a different digest is a source conflict), and
// collection detaches it together with its marker. The migration
// resets every marker that is set without a qualified document once. A search
// then finds every membership without a current document through
// mirror_memberships_search_marker, and the memberships of an index hit
// through mirror_memberships_source, which also serves the indexer, the
// foreign-key check of a deleted original and the collection of removed
// memberships; it covers both partial source indexes it replaces.
//
// A reset alone no longer advances the account's search revision: it only
// follows a change that already ended the qualification (a renewed stamp, a
// health change that advances the revision itself) or comes with other
// changed columns, so a stamp renewal still keeps search cursors valid.
const mirrorSearchMarkerSchemaSQL = `
DROP INDEX mirror_memberships_retired_source;
DROP INDEX mirror_memberships_search_source;
CREATE INDEX mirror_memberships_source ON mirror_memberships(account_id, source_hash)
    WHERE source_hash IS NOT NULL;
CREATE INDEX mirror_memberships_search_marker ON mirror_memberships(account_id, index_generation)
    WHERE present = 1;
DROP TRIGGER mirror_memberships_page_UPDATE;
CREATE TRIGGER mirror_memberships_page_UPDATE AFTER UPDATE ON mirror_memberships
WHEN OLD.mailbox_id IS NOT NEW.mailbox_id OR OLD.uid_validity IS NOT NEW.uid_validity OR OLD.uid IS NOT NEW.uid
OR OLD.internal_date IS NOT NEW.internal_date OR OLD.flags IS NOT NEW.flags OR OLD.message_id IS NOT NEW.message_id
OR OLD.provider_object_id IS NOT NEW.provider_object_id OR OLD.headers IS NOT NEW.headers
OR OLD.source_hash IS NOT NEW.source_hash OR OLD.raw_state IS NOT NEW.raw_state OR OLD.parse_state IS NOT NEW.parse_state
OR OLD.index_generation IS NOT NEW.index_generation AND NEW.index_generation <> 0
OR OLD.present IS NOT NEW.present OR OLD.declared_octets IS NOT NEW.declared_octets OR OLD.header_partial IS NOT NEW.header_partial
BEGIN UPDATE mirror_accounts SET search_revision=search_revision+1 WHERE id=NEW.account_id; END;
CREATE TRIGGER mirror_sources_search_marker_UPDATE AFTER UPDATE OF file_stamp, health ON mirror_sources
WHEN OLD.file_stamp IS NOT NEW.file_stamp OR OLD.health IS NOT NEW.health BEGIN
UPDATE mirror_memberships SET index_generation = 0
WHERE account_id = NEW.account_id AND source_hash = NEW.sha256 AND index_generation <> 0
AND (NEW.health <> 'verified' OR NOT EXISTS (SELECT 1 FROM mirror_search_documents d
 WHERE d.account_id = NEW.account_id AND d.source_hash = NEW.sha256 AND d.file_stamp = NEW.file_stamp)); END;
UPDATE mirror_memberships SET index_generation = 0 WHERE index_generation <> 0 AND NOT EXISTS (
SELECT 1 FROM mirror_identity i
JOIN mirror_sources s ON s.account_id = mirror_memberships.account_id AND s.sha256 = mirror_memberships.source_hash
JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256
WHERE i.index_generation = mirror_memberships.index_generation AND s.health = 'verified' AND d.state = 'complete'
AND d.generation = i.index_generation AND d.file_stamp = s.file_stamp
AND EXISTS (SELECT 1 FROM mirror_search_fts_docsize p WHERE p.id = d.id));
PRAGMA user_version = 14;`

// Schema 15 records every folded character and pair of adjacent characters
// that occurs in a complete indexed document, so a search term of one or two
// characters that no document contains is answered without reading the
// documents. A document's entries are written in the transaction that writes
// the document; a document written before the upgrade keeps pairs = 0 until a
// bounded backfill reads its stored text. The table only grows: an entry
// whose documents are gone costs a scan, never a missed message. The partial
// index of complete documents lets a search count them against the FTS rows.
const mirrorSearchPairsSchemaSQL = `
CREATE TABLE mirror_search_pairs (pair TEXT PRIMARY KEY) STRICT, WITHOUT ROWID;
ALTER TABLE mirror_search_documents ADD COLUMN pairs INTEGER NOT NULL DEFAULT 0 CHECK (pairs IN (0, 1));
CREATE INDEX mirror_search_documents_pairs_pending ON mirror_search_documents(account_id) WHERE pairs = 0;
CREATE INDEX mirror_search_documents_complete ON mirror_search_documents(id) WHERE state = 'complete';
PRAGMA user_version = 15;`

// Schema 16 answers a search term of one or two code points from the
// trigram vocabulary of mirror_search_fts and from tail, the last two code
// points of a complete document's folded text (all of it when shorter), which
// is the only place no trigram starts. A document keeps tail NULL until the
// indexer or a bounded backfill records it, and every short term counts such
// a document of the searched accounts as a candidate. It replaces the
// character pairs of schema 15.
const mirrorSearchTailSchemaSQL = `
DROP INDEX mirror_search_documents_pairs_pending;
DROP TABLE mirror_search_pairs;
ALTER TABLE mirror_search_documents ADD COLUMN tail TEXT;
CREATE INDEX mirror_search_documents_tail ON mirror_search_documents(tail);
CREATE INDEX mirror_search_documents_tail_last ON mirror_search_documents(substr(tail, -1));
CREATE INDEX mirror_search_documents_tail_pending ON mirror_search_documents(account_id) WHERE tail IS NULL;
CREATE VIRTUAL TABLE mirror_search_vocab USING fts5vocab(mirror_search_fts, instance);
PRAGMA user_version = 16;`

// Schema 17 drops the pairs column that schema 16 left unused. It rewrites
// every document, about 7 s at 50,000 messages, in a store that has some.
const mirrorSearchPairsDropSchemaSQL = `
ALTER TABLE mirror_search_documents DROP COLUMN pairs;
PRAGMA user_version = 17;`

// A renewed file stamp re-proves the same hashed content, so it no longer
// advances the account's search revision and keeps search cursors valid.
const mirrorSourceStampTriggerSQL = `
DROP TRIGGER mirror_sources_page_UPDATE;
CREATE TRIGGER mirror_sources_page_UPDATE AFTER UPDATE ON mirror_sources
WHEN OLD.sha256 IS NOT NEW.sha256 OR OLD.octet_length IS NOT NEW.octet_length OR OLD.health IS NOT NEW.health
BEGIN UPDATE mirror_accounts SET search_revision=search_revision+1 WHERE id=NEW.account_id; END;`

type LinuxMirrorIdentity struct {
	StoreID         string
	ReferenceEpoch  string
	IndexGeneration int64
}

type mirrorQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readMirrorIdentity(ctx context.Context, database mirrorQueryer, storeID string) (LinuxMirrorIdentity, error) {
	var identity LinuxMirrorIdentity
	var application, version int
	if err := database.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return identity, err
	}
	if err := database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return identity, err
	}
	if version < 2 || version > mirrorSchemaVersion || application != mirrorApplicationID {
		return identity, fmt.Errorf("%w: application id %d, schema version %d", ErrLinuxMirrorSchema, application, version)
	}
	return readMirrorBinding(ctx, database, storeID)
}

func readMirrorBinding(ctx context.Context, database mirrorQueryer, storeID string) (LinuxMirrorIdentity, error) {
	var identity LinuxMirrorIdentity
	if err := database.QueryRowContext(ctx, `SELECT store_id, reference_epoch, index_generation
FROM mirror_identity WHERE singleton = 1`).Scan(&identity.StoreID, &identity.ReferenceEpoch, &identity.IndexGeneration); err != nil {
		return identity, err
	}
	if identity.StoreID != storeID || !mailref.ValidUUID(identity.ReferenceEpoch) || identity.IndexGeneration < 1 {
		return LinuxMirrorIdentity{}, ErrLinuxMirrorIdentity
	}
	return identity, nil
}

func initializeLinuxMirror(ctx context.Context, transaction *sql.Tx, storeID string) error {
	var application, version int
	if err := transaction.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return err
	}
	if err := transaction.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if application == 0 && version == 0 {
		if err := initializeMirrorV1(ctx, transaction, storeID); err != nil {
			return err
		}
		application, version = mirrorApplicationID, 1
	}
	if application != mirrorApplicationID || version < 1 || version > mirrorSchemaVersion {
		return fmt.Errorf("%w: application id %d, schema version %d", ErrLinuxMirrorSchema, application, version)
	}
	if _, err := readMirrorBinding(ctx, transaction, storeID); err != nil {
		return err
	}
	if version == 1 {
		if _, err := transaction.ExecContext(ctx, mirrorSyncSchemaSQL); err != nil {
			return err
		}
		version = 2
	}
	if version == 2 {
		if _, err := transaction.ExecContext(ctx, mirrorReadSchemaSQL); err != nil {
			return err
		}
		version = 3
	}
	if version == 3 {
		if err := initializeMirrorSearch(ctx, transaction); err != nil {
			return err
		}
		version = 4
	}
	if version == 4 {
		if _, err := transaction.ExecContext(ctx, mirrorVerificationSchemaSQL); err != nil {
			return err
		}
		version = 5
	}
	if version == 5 {
		if _, err := transaction.ExecContext(ctx, mirrorCollectionSchemaSQL); err != nil {
			return err
		}
		version = 6
	}
	if version == 6 {
		if _, err := transaction.ExecContext(ctx, mirrorThreadSchemaSQL); err != nil {
			return err
		}
		version = 7
	}
	if version == 7 {
		if err := initializeMirrorScopedSearch(ctx, transaction); err != nil {
			return err
		}
		version = 8
	}
	if version == 8 {
		if _, err := transaction.ExecContext(ctx, mirrorDeferredCursorSchemaSQL); err != nil {
			return err
		}
		version = mirrorDeferredCursorVersion
	}
	if version == mirrorDeferredCursorVersion {
		if _, err := transaction.ExecContext(ctx, mirrorAccessPathSchemaSQL); err != nil {
			return err
		}
		version = mirrorAccessPathVersion
	}
	if version == mirrorAccessPathVersion {
		if _, err := transaction.ExecContext(ctx, mirrorTriggerCleanupSchemaSQL); err != nil {
			return err
		}
		version = mirrorTriggerCleanupVersion
	}
	if version == mirrorTriggerCleanupVersion {
		if _, err := transaction.ExecContext(ctx, mirrorSearchColumnsSchemaSQL); err != nil {
			return err
		}
		version = mirrorSearchColumnsVersion
	}
	if version == mirrorSearchColumnsVersion {
		if _, err := transaction.ExecContext(ctx, mirrorFlagTriggerSchemaSQL); err != nil {
			return err
		}
		version = mirrorFlagTriggerVersion
	}
	if version == mirrorFlagTriggerVersion {
		if _, err := transaction.ExecContext(ctx, mirrorSearchMarkerSchemaSQL); err != nil {
			return err
		}
		version = mirrorSearchMarkerVersion
	}
	if version == mirrorSearchMarkerVersion {
		if _, err := transaction.ExecContext(ctx, mirrorSearchPairsSchemaSQL); err != nil {
			return err
		}
		version = mirrorSearchPairsVersion
	}
	if version == mirrorSearchPairsVersion {
		if _, err := transaction.ExecContext(ctx, mirrorSearchTailSchemaSQL); err != nil {
			return err
		}
		version = mirrorSearchTailVersion
	}
	if version == mirrorSearchTailVersion {
		if _, err := transaction.ExecContext(ctx, mirrorSearchPairsDropSchemaSQL); err != nil {
			return err
		}
	}
	return nil
}

// Schema 8 adds a per-account search revision. Search page tokens bind the
// selected accounts' revisions and sync --check its account and mailbox
// revisions, both with the index generation, so writes to other accounts and
// observation-only changes keep them valid; the global revision is read only
// for stores below schema 8.
func initializeMirrorScopedSearch(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "ALTER TABLE mirror_accounts ADD COLUMN search_revision INTEGER NOT NULL DEFAULT 1"); err != nil {
		return err
	}
	for _, spec := range []struct{ table, columns string }{
		{"mirror_memberships", "mailbox_id uid_validity uid internal_date flags message_id provider_object_id headers source_hash raw_state parse_state index_generation present declared_octets header_partial"},
		{"mirror_mailboxes", "id server_name delimiter roles selectable uid_validity inventory_complete display_path server_object_id catalog_state"},
		{"mirror_sources", "sha256 octet_length file_stamp health"},
		{"mirror_sync_catalog", "entries include_paths exclude_paths endpoint_scope"},
		{"mirror_search_documents", "id source_hash file_stamp generation body_start attachment_count state original"},
	} {
		columns := strings.Fields(spec.columns)
		comparisons := make([]string, 0, len(columns))
		for _, column := range columns {
			comparisons = append(comparisons, "OLD."+column+" IS NOT NEW."+column)
		}
		for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
			row, when := "NEW", ""
			if event == "DELETE" {
				row = "OLD"
			}
			if event == "UPDATE" {
				when = " WHEN " + strings.Join(comparisons, " OR ")
			}
			statement := fmt.Sprintf("CREATE TRIGGER %s_page_%s AFTER %s ON %s%s BEGIN UPDATE mirror_accounts SET search_revision=search_revision+1 WHERE id=%s.account_id; END", spec.table, event, event, spec.table, when, row)
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version = 8")
	return err
}

func initializeMirrorV1(ctx context.Context, transaction *sql.Tx, storeID string) error {
	var objects int
	if err := transaction.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&objects); err != nil {
		return err
	}
	if objects != 0 {
		return ErrLinuxMirrorSchema
	}
	if _, err := transaction.ExecContext(ctx, mirrorSchemaSQL); err != nil {
		return err
	}
	// A bound server ref may be issued before the SQLite mirror exists.
	if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_identity VALUES (1, ?, ?, 1)`, storeID, storeID); err != nil {
		return err
	}
	_, err := transaction.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d; PRAGMA user_version = 1", mirrorApplicationID))
	return err
}
