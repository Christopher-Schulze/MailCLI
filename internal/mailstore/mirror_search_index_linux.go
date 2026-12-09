//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	stdmail "net/mail"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	mirrorSearchTextLimit = 8 << 20
	mirrorSearchReadLimit = 32 << 20
	mirrorSearchBatch     = 64
	mirrorIndexGroupCount = 8
	mirrorIndexGroupBytes = 2 << 20
)

const mirrorSearchFTSSchema = `CREATE VIRTUAL TABLE mirror_search_fts USING fts5(
    folded, content='', contentless_delete=1, tokenize='trigram case_sensitive 1'
)`

const mirrorSearchSchema = `
ALTER TABLE mirror_identity ADD COLUMN search_revision INTEGER NOT NULL DEFAULT 1;
CREATE TABLE mirror_search_documents (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    source_hash TEXT NOT NULL,
    file_stamp TEXT NOT NULL,
    generation INTEGER NOT NULL,
    original TEXT NOT NULL CHECK (length(CAST(original AS BLOB)) <= 8388608),
    body_start INTEGER NOT NULL CHECK (body_start BETWEEN 0 AND length(CAST(original AS BLOB))),
    attachment_count INTEGER NOT NULL CHECK (attachment_count >= 0),
    state TEXT NOT NULL CHECK (state IN ('complete', 'partial', 'invalid')),
    UNIQUE (account_id, source_hash),
    FOREIGN KEY (account_id, source_hash) REFERENCES mirror_sources(account_id, sha256) ON DELETE CASCADE
) STRICT;
CREATE INDEX mirror_memberships_search_source ON mirror_memberships(account_id, source_hash) WHERE present = 1;`

func initializeMirrorSearch(ctx context.Context, tx *sql.Tx) error {
	// Schema 4 also created global search revision triggers; schema 11 drops
	// them, and the migration chain always runs to the current version.
	_, err := tx.ExecContext(ctx, mirrorSearchSchema+mirrorSearchFTSSchema+";\nPRAGMA user_version = 4;")
	return err
}

type mirrorSearchSource struct {
	account, hash, stamp string
	octets, generation   int64
	// linkOnly marks a source whose current document only needs linking to
	// new memberships; its original is not read again.
	linkOnly bool
}

type mirrorSearchDocument struct {
	text, folded string
	bodyStart    int
	attachments  int
	state        string
	stamp        string
}

func readMirrorSearchDocument(ctx context.Context, store *LinuxMirror, source mirrorSearchSource, maximum int64) (mirrorSearchDocument, int64, error) {
	if err := store.verifyFiles(ctx); err != nil {
		return mirrorSearchDocument{}, 0, operationErrorWithCause(CodeLinuxMirrorStore, "could not verify the local search store", err)
	}
	raw, stamp, err := privatefile.ReadVerifiedBlobPrefix(ctx, store.root, source.account, source.hash, source.octets, maximum, source.stamp)
	if err != nil {
		return mirrorSearchDocument{}, min(source.octets, maximum), err
	}
	partial := int64(len(raw)) != source.octets
	parsed, parseErr := parseMIMEDocumentWithContext(ctx, bytes.NewReader(raw), partial, false, true)
	if err := ctx.Err(); err != nil {
		return mirrorSearchDocument{}, int64(len(raw)), err
	}
	header, headerErr := sourceHeadersFromReader(bytes.NewReader(raw))
	item := messageRecord{Subject: header.Subject}
	if from, err := stdmail.ParseAddress(header.From); err == nil {
		item.SenderAddress, item.SenderName = from.Address, from.Name
	}
	text, bodyStart := buildSearchTextWithBody(item, parsed)
	result := mirrorSearchDocument{text: text, bodyStart: bodyStart, attachments: len(parsed.Parts), state: "complete", stamp: stamp}
	if parseErr != nil || headerErr != nil || header.SubjectError != nil || header.FromError != nil || !parsed.Complete || partial {
		result.state = "partial"
		if result.text == "" && parseErr != nil {
			result.state = "invalid"
		}
	}
	return result, int64(len(raw)), nil
}

// RefreshSearchIndex materializes a bounded batch from already retained mail.
// Rebuild first invalidates old evidence atomically, then uses the same resumable pass.
func (store *LinuxMirror) RefreshSearchIndex(ctx context.Context, paths statepaths.Paths, profile accounts.Account, rebuild bool) (int, bool, error) {
	var indexed int
	var pending bool
	err := paths.WithAccountOwner(ctx, profile.ID, func() error {
		if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
			return err
		}
		if rebuild {
			if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
				// The FTS table contains no originals. Recreate it as a unit so a
				// corrupt posting list cannot prevent recovery from verified bytes.
				_, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS mirror_search_fts; `+mirrorSearchFTSSchema+`;
UPDATE mirror_identity SET index_generation = index_generation + 1, search_revision = search_revision + 1;`)
				return err
			}); err != nil {
				return err
			}
		}
		if _, err := store.backfillMirrorSearchColumns(ctx, profile.ID, mirrorSearchBackfillBatches); err != nil {
			return err
		}
		if _, err := store.backfillMirrorSearchPairs(ctx, profile.ID, mirrorSearchBackfillBatches); err != nil {
			return err
		}
		var err error
		indexed, pending, err = store.indexMirrorSearchBatch(ctx, profile, 0)
		return err
	})
	return indexed, pending, err
}

// One backfill transaction refolds at most mirrorSearchBackfillBatch rows;
// one index refresh runs at most mirrorSearchBackfillBatches of them.
const (
	mirrorSearchBackfillBatch   = 2048
	mirrorSearchBackfillBatches = 16
)

var mirrorSearchBackfillSQL = fmt.Sprintf(`UPDATE mirror_memberships SET headers = headers WHERE rowid IN (
SELECT rowid FROM mirror_memberships WHERE account_id = ? AND search_version IS NOT %d LIMIT %d)`,
	mirrorSearchFoldVersion, mirrorSearchBackfillBatch)

// mirrorSearchBackfillPendingSQL reads the partial backfill index, so a
// finished account costs one index probe and no write transaction.
var mirrorSearchBackfillPendingSQL = fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM mirror_memberships
WHERE account_id = ? AND search_version IS NOT %d)`, mirrorSearchFoldVersion)

// backfillMirrorSearchColumns fills the stored search columns of the
// account's rows written before schema 12 or under an older fold, in bounded
// transactions. Rewriting headers fires the column trigger; the per-account
// search revision stays unchanged. It reports whether rows remain.
func (store *LinuxMirror) backfillMirrorSearchColumns(ctx context.Context, account string, batches int) (bool, error) {
	var pending bool
	if err := store.database.QueryRowContext(ctx, mirrorSearchBackfillPendingSQL, account).Scan(&pending); err != nil {
		return false, classifyMirrorError(err)
	}
	if !pending {
		return false, nil
	}
	for range batches {
		var updated int64
		if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, mirrorSearchBackfillSQL, account)
			if err != nil {
				return err
			}
			updated, err = result.RowsAffected()
			return err
		}); err != nil {
			return false, err
		}
		if updated < mirrorSearchBackfillBatch {
			return false, nil
		}
	}
	return true, nil
}

func (store *LinuxMirror) indexMirrorSearchBatch(ctx context.Context, profile accounts.Account, mailboxID int64) (int, bool, error) {
	return store.indexMirrorSearchBatchWithSpace(ctx, profile, mailboxID, unix.Fstatfs)
}

func (store *LinuxMirror) indexMirrorSearchBatchWithSpace(ctx context.Context, profile accounts.Account, mailboxID int64, statfs func(int, *unix.Statfs_t) error) (int, bool, error) {
	jobs, err := store.pendingMirrorSearchDocuments(ctx, profile.ID, mailboxID)
	if err != nil || len(jobs) == 0 {
		return 0, false, err
	}
	pairs, err := loadMirrorSearchPairs(ctx, store.database)
	if err != nil {
		return 0, true, err
	}
	completed := 0
	pending := len(jobs) > mirrorSearchBatch
	type preparedDocument struct {
		source   mirrorSearchSource
		document mirrorSearchDocument
	}
	group := make([]preparedDocument, 0, mirrorIndexGroupCount)
	var retained int
	reserve := uint64(linuxSyncFreeSpaceReserve)
	if profile.MailboxPolicy.FreeSpaceReserveBytes != nil {
		reserve = *profile.MailboxPolicy.FreeSpaceReserveBytes
	}
	flush := func() error {
		buffer := group
		for len(group) > 0 {
			var committed, taken int
			var stale bool
			err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
				// A busy writer may restart this entire transaction.
				committed, taken, stale = 0, 0, false
				pairs.begin()
				var filesystem unix.Statfs_t
				if err := statfs(int(store.root.Fd()), &filesystem); err != nil {
					return err
				}
				if filesystem.Bsize <= 0 {
					return ErrLinuxMirrorFilesystem
				}
				var needed uint64
				for _, item := range group {
					if !item.source.linkOnly {
						needed += uint64(16 * min(item.source.octets, mirrorSearchTextLimit))
					}
					if !mirrorSpaceAvailable(filesystem, reserve, needed) {
						if taken == 0 {
							return ErrLinuxMirrorSpace
						}
						break
					}
					taken++
					write := writeMirrorSearchDocument
					if item.source.linkOnly {
						write = linkMirrorSearchDocument
					}
					if err := write(ctx, tx, item.source, item.document, pairs); errors.Is(err, ErrLinuxMirrorStale) {
						stale = true
					} else if err != nil {
						return err
					} else if item.source.linkOnly || item.document.state == "complete" {
						committed++
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
			pairs.commit()
			completed += committed
			pending = pending || stale
			clear(group[:taken])
			group = group[taken:]
		}
		group = buffer[:0]
		retained = 0
		return nil
	}
	for _, job := range jobs[:min(len(jobs), mirrorSearchBatch)] {
		// A link-only job carries no document bytes, so it never triggers
		// the byte-based flush.
		if job.linkOnly {
			group = append(group, preparedDocument{source: job})
			if len(group) == mirrorIndexGroupCount {
				if err := flush(); err != nil {
					return completed, true, err
				}
			}
			continue
		}
		if retained > 0 && int64(retained)+min(job.octets, mirrorSearchTextLimit) > mirrorIndexGroupBytes {
			if err := flush(); err != nil {
				return completed, true, err
			}
		}
		document, _, err := readMirrorSearchDocument(ctx, store, job, mirrorSearchReadLimit)
		if err != nil {
			if err := store.recordMirrorSearchSourceFailure(ctx, job, err); err != nil {
				return completed, true, err
			}
			continue
		}
		if len(document.text) > mirrorSearchTextLimit {
			end := mirrorSearchTextLimit
			for !utf8.RuneStart(document.text[end]) {
				end--
			}
			document.text, document.state = strings.Clone(document.text[:end]), "partial"
			document.bodyStart = min(document.bodyStart, end)
		}
		if strings.ContainsRune(document.text, 0) {
			document.state = "partial"
		}
		// Decoded text can expand beyond the wire size (for example during charset conversion).
		if document.state == "complete" {
			document.folded = foldSearchText(document.text)
		}
		size := len(document.text) + len(document.folded)
		if retained > 0 && retained+size > mirrorIndexGroupBytes {
			if err := flush(); err != nil {
				return completed, true, err
			}
		}
		group = append(group, preparedDocument{source: job, document: document})
		retained += size
		if len(group) == mirrorIndexGroupCount || retained >= mirrorIndexGroupBytes {
			if err := flush(); err != nil {
				return completed, true, err
			}
		}
	}
	if err := flush(); err != nil {
		return completed, true, err
	}
	return completed, pending, nil
}

func mirrorSearchSourceHealth(cause error) string {
	var storeFailure *Error
	if errors.As(cause, &storeFailure) || mail.ContextErrorCode(cause) != "" {
		return ""
	}
	switch {
	case errors.Is(cause, os.ErrNotExist):
		return "missing"
	case errors.Is(cause, privatefile.ErrBlobLength), errors.Is(cause, privatefile.ErrBlobHash):
		return "corrupt"
	case errors.Is(cause, os.ErrPermission), errors.Is(cause, privatefile.ErrUnsafe), errors.Is(cause, privatefile.ErrChanged):
		return "inaccessible"
	default:
		return ""
	}
}

func (store *LinuxMirror) recordMirrorSearchSourceFailure(ctx context.Context, source mirrorSearchSource, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	health := mirrorSearchSourceHealth(cause)
	if health == "" {
		return classifyMirrorError(cause)
	}
	// Skip this input on subsequent index batches. The source audit can
	// restore verified health after rechecking the retained original.
	return store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE mirror_sources SET health = ?
WHERE account_id = ? AND sha256 = ? AND file_stamp = ? AND health = 'verified'`, health, source.account, source.hash, source.stamp)
		return err
	})
}

// mirrorSearchDocumentCurrent holds when a source's document is complete for
// the current generation and file stamp and still has its FTS posting, so a
// membership only needs linking.
const mirrorSearchDocumentCurrent = `d.id IS NOT NULL AND d.generation = i.index_generation AND d.file_stamp = s.file_stamp
AND d.state = 'complete' AND EXISTS (SELECT 1 FROM mirror_search_fts_docsize p WHERE p.id = d.id)`

// mirrorSearchMembershipStale holds when membership m does not reflect the
// source's current document.
const mirrorSearchMembershipStale = `(d.id IS NULL OR d.generation <> i.index_generation OR d.file_stamp <> s.file_stamp OR m.parse_state <> d.state OR
 (d.state = 'complete' AND (m.index_generation <> i.index_generation OR
 NOT EXISTS (SELECT 1 FROM mirror_search_fts_docsize p WHERE p.id = d.id))))`

func (store *LinuxMirror) pendingMirrorSearchDocuments(ctx context.Context, account string, mailboxID int64) (_ []mirrorSearchSource, resultErr error) {
	query := `SELECT s.account_id, s.sha256, s.file_stamp, s.octet_length, i.index_generation, ` + mirrorSearchDocumentCurrent + `
FROM mirror_sources s CROSS JOIN mirror_identity i
LEFT JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256
WHERE s.account_id = ?1 AND s.health = 'verified'
AND EXISTS (SELECT 1 FROM mirror_memberships m JOIN mirror_mailboxes b ON b.id = m.mailbox_id
 WHERE m.account_id = s.account_id AND m.source_hash = s.sha256 AND m.present = 1
 AND m.uid_validity = b.uid_validity AND b.catalog_state = 'listed' AND b.selectable = 1
 AND ` + mirrorSearchMembershipStale + `)
ORDER BY s.sha256 LIMIT ?2`
	arguments := []any{account, mirrorSearchBatch + 1}
	if mailboxID != 0 {
		// A mailbox pass starts from that mailbox's current memberships
		// instead of every original of the account; CROSS JOIN pins that
		// order so SQLite cannot start from the account's sources.
		query = `SELECT DISTINCT s.account_id, s.sha256, s.file_stamp, s.octet_length, i.index_generation, ` + mirrorSearchDocumentCurrent + `
FROM mirror_mailboxes b CROSS JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id
 AND m.uid_validity = b.uid_validity AND m.present = 1
CROSS JOIN mirror_sources s ON s.account_id = m.account_id AND s.sha256 = m.source_hash AND s.health = 'verified'
CROSS JOIN mirror_identity i
LEFT JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256
WHERE b.id = ?3 AND b.account_id = ?1 AND b.catalog_state = 'listed' AND b.selectable = 1
AND ` + mirrorSearchMembershipStale + `
ORDER BY s.sha256 LIMIT ?2`
		arguments = append(arguments, mailboxID)
	}
	rows, err := store.database.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	jobs := make([]mirrorSearchSource, 0, mirrorSearchBatch+1)
	for rows.Next() {
		var job mirrorSearchSource
		if err := rows.Scan(&job.account, &job.hash, &job.stamp, &job.octets, &job.generation, &job.linkOnly); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

func writeMirrorSearchDocument(ctx context.Context, tx *sql.Tx, source mirrorSearchSource, document mirrorSearchDocument, pairs *mirrorSearchPairs) error {
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_sources s CROSS JOIN mirror_identity i
WHERE s.account_id = ? AND s.sha256 = ? AND s.file_stamp = ? AND s.octet_length = ? AND s.health = 'verified' AND i.index_generation = ?)`,
		source.account, source.hash, source.stamp, source.octets, source.generation).Scan(&current); err != nil {
		return err
	}
	if !current {
		return ErrLinuxMirrorStale
	}
	if document.stamp != source.stamp {
		if _, err := tx.ExecContext(ctx, `UPDATE mirror_sources SET file_stamp = ?
WHERE account_id = ? AND sha256 = ?`, document.stamp, source.account, source.hash); err != nil {
			return err
		}
	}
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO mirror_search_documents
(account_id, source_hash, file_stamp, generation, original, body_start, attachment_count, state, pairs) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1)
ON CONFLICT (account_id, source_hash) DO UPDATE SET file_stamp = excluded.file_stamp, generation = excluded.generation,
original = excluded.original, body_start = excluded.body_start, attachment_count = excluded.attachment_count, state = excluded.state, pairs = 1
WHERE (file_stamp,generation,original,body_start,attachment_count,state) IS NOT
(excluded.file_stamp,excluded.generation,excluded.original,excluded.body_start,excluded.attachment_count,excluded.state) RETURNING id`,
		source.account, source.hash, document.stamp, source.generation, document.text, document.bodyStart, document.attachments, document.state).Scan(&id); errors.Is(err, sql.ErrNoRows) {
		// The unchanged document of an older schema gets its entries below.
		if err := tx.QueryRowContext(ctx, "UPDATE mirror_search_documents SET pairs = 1 WHERE account_id=? AND source_hash=? RETURNING id",
			source.account, source.hash).Scan(&id); err != nil {
			return err
		}
		if document.state == "complete" {
			if _, err := tx.ExecContext(ctx, "UPDATE mirror_accounts SET search_revision=search_revision+1 WHERE id=? AND NOT EXISTS (SELECT 1 FROM mirror_search_fts_docsize WHERE id=?)", source.account, id); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM mirror_search_fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	generation := int64(0)
	if document.state == "complete" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO mirror_search_fts (rowid, folded) VALUES (?, ?)`, id, document.folded); err != nil {
			return err
		}
		if err := pairs.write(ctx, tx, document.folded); err != nil {
			return err
		}
		generation = source.generation
	}
	_, err := tx.ExecContext(ctx, mirrorSearchMarkSQL, document.state, generation, source.account, source.hash, document.state, generation)
	return err
}

// mirrorSearchPairs holds the entries of mirror_search_pairs: every folded
// character and pair of adjacent characters of a complete document that a
// search term can be (terms never contain white space). known holds the
// committed entries, ASCII ones in a table and the rest in a map;
// pending holds the entries the current transaction inserts, which become
// known only after it commits.
type mirrorSearchPairs struct {
	ascii   [128][129]bool
	known   map[string]struct{}
	pending map[string]struct{}
}

func loadMirrorSearchPairs(ctx context.Context, database *sql.DB) (_ *mirrorSearchPairs, resultErr error) {
	pairs := &mirrorSearchPairs{known: make(map[string]struct{}), pending: make(map[string]struct{})}
	rows, err := database.QueryContext(ctx, "SELECT pair FROM mirror_search_pairs")
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	for rows.Next() {
		var pair string
		if err := rows.Scan(&pair); err != nil {
			return nil, err
		}
		pairs.remember(pair)
	}
	return pairs, rows.Err()
}

// asciiSlot returns the table slot of an entry of one or two ASCII bytes.
func (pairs *mirrorSearchPairs) asciiSlot(pair string) (*bool, bool) {
	switch {
	case len(pair) == 1 && pair[0] < utf8.RuneSelf:
		return &pairs.ascii[pair[0]][0], true
	case len(pair) == 2 && pair[0] < utf8.RuneSelf && pair[1] < utf8.RuneSelf:
		return &pairs.ascii[pair[0]][pair[1]+1], true
	}
	return nil, false
}

func (pairs *mirrorSearchPairs) has(pair string) bool {
	if slot, ok := pairs.asciiSlot(pair); ok {
		return *slot
	}
	_, ok := pairs.known[pair]
	return ok
}

func (pairs *mirrorSearchPairs) remember(pair string) {
	if slot, ok := pairs.asciiSlot(pair); ok {
		*slot = true
		return
	}
	pairs.known[strings.Clone(pair)] = struct{}{}
}

// begin discards the entries of a transaction that did not commit; commit
// makes the entries of a committed one known.
func (pairs *mirrorSearchPairs) begin() { clear(pairs.pending) }

func (pairs *mirrorSearchPairs) commit() {
	for pair := range pairs.pending {
		pairs.remember(pair)
	}
	clear(pairs.pending)
}

// write inserts the entries of the folded text of a complete document that
// are not known yet, in the caller's transaction.
func (pairs *mirrorSearchPairs) write(ctx context.Context, tx *sql.Tx, folded string) error {
	insert := func(pair string) error {
		if pairs.has(pair) {
			return nil
		}
		if _, ok := pairs.pending[pair]; ok {
			return nil
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO mirror_search_pairs (pair) VALUES (?)", pair); err != nil {
			return err
		}
		pairs.pending[strings.Clone(pair)] = struct{}{}
		return nil
	}
	previous := -1
	for offset := 0; offset < len(folded); {
		r, size := utf8.DecodeRuneInString(folded[offset:])
		if unicode.IsSpace(r) {
			previous = -1
		} else {
			if err := insert(folded[offset : offset+size]); err != nil {
				return err
			}
			if previous >= 0 {
				if err := insert(folded[previous : offset+size]); err != nil {
					return err
				}
			}
			previous = offset
		}
		offset += size
	}
	return nil
}

// mirrorSearchPairsBatch bounds the documents one backfill transaction reads,
// so one invocation records at most mirrorSearchBackfillBatches times as many.
const mirrorSearchPairsBatch = 256

// backfillMirrorSearchPairs records the entries of the account's documents
// written before schema 15 from their stored text, in bounded transactions,
// and reports whether documents remain.
func (store *LinuxMirror) backfillMirrorSearchPairs(ctx context.Context, account string, batches int) (bool, error) {
	var pending bool
	if err := store.database.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM mirror_search_documents WHERE account_id = ? AND pairs = 0)",
		account).Scan(&pending); err != nil {
		return false, classifyMirrorError(err)
	}
	if !pending {
		return false, nil
	}
	pairs, err := loadMirrorSearchPairs(ctx, store.database)
	if err != nil {
		return false, err
	}
	for range batches {
		var documents int
		err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
			pairs.begin()
			ids, err := mirrorSearchPairsPending(ctx, tx, account)
			if err != nil {
				return err
			}
			documents = len(ids)
			for _, id := range ids {
				var state, original string
				if err := tx.QueryRowContext(ctx, "SELECT state, CASE state WHEN 'complete' THEN original ELSE '' END FROM mirror_search_documents WHERE id = ?",
					id).Scan(&state, &original); err != nil {
					return err
				}
				if state == "complete" {
					if err := pairs.write(ctx, tx, foldSearchText(original)); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, "UPDATE mirror_search_documents SET pairs = 1 WHERE id = ?", id); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return false, err
		}
		pairs.commit()
		if documents < mirrorSearchPairsBatch {
			return false, nil
		}
	}
	return true, nil
}

func mirrorSearchPairsPending(ctx context.Context, tx *sql.Tx, account string) (_ []int64, resultErr error) {
	rows, err := tx.QueryContext(ctx, "SELECT id FROM mirror_search_documents WHERE account_id = ? AND pairs = 0 LIMIT ?", account, mirrorSearchPairsBatch)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// mirrorSearchMarkSQL and mirrorSearchLinkSQL set the search marker of an
// original's memberships through mirror_memberships_source.
const (
	mirrorSearchMarkSQL = `UPDATE mirror_memberships SET parse_state = ?, index_generation = ?
WHERE account_id = ? AND source_hash = ? AND (parse_state <> ? OR index_generation <> ?)`
	mirrorSearchLinkSQL = `UPDATE mirror_memberships SET parse_state = 'complete', index_generation = ?
WHERE account_id = ? AND source_hash = ? AND (parse_state <> 'complete' OR index_generation <> ?)`
)

// linkMirrorSearchDocument marks the source's memberships with its retained
// complete document, without reading or parsing the original again. A document
// that stopped being current in the meantime reports ErrLinuxMirrorStale, so
// the next batch takes the full path.
func linkMirrorSearchDocument(ctx context.Context, tx *sql.Tx, source mirrorSearchSource, _ mirrorSearchDocument, _ *mirrorSearchPairs) error {
	var current bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_sources s CROSS JOIN mirror_identity i
JOIN mirror_search_documents d ON d.account_id = s.account_id AND d.source_hash = s.sha256
WHERE s.account_id = ? AND s.sha256 = ? AND s.file_stamp = ? AND s.octet_length = ? AND s.health = 'verified'
AND i.index_generation = ? AND `+mirrorSearchDocumentCurrent+`)`,
		source.account, source.hash, source.stamp, source.octets, source.generation).Scan(&current); err != nil {
		return err
	}
	if !current {
		return ErrLinuxMirrorStale
	}
	_, err := tx.ExecContext(ctx, mirrorSearchLinkSQL, source.generation, source.account, source.hash, source.generation)
	return err
}
