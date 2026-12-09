//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const mirrorCollectionLimit = 32

// mirrorCollectMembershipsSQL detaches the removed memberships of a collected
// original and resets their search marker.
const mirrorCollectMembershipsSQL = `UPDATE mirror_memberships SET raw_state = 'unavailable', source_hash = NULL,
parse_state = 'pending', index_generation = 0 WHERE account_id = ? AND source_hash = ? AND present = 0`

// This predicate is shared with the final writer-side check. Retired current
// memberships prove a discardable copy only when every reference agrees.
const eligibleMirrorCollectionSource = `
s.account_id = ? AND s.health IN ('verified', 'missing')
AND EXISTS (
  SELECT 1 FROM mirror_memberships m WHERE m.account_id = s.account_id AND m.source_hash = s.sha256 AND m.present = 0
)
AND NOT EXISTS (
  SELECT 1 FROM mirror_memberships m WHERE m.account_id = s.account_id AND m.source_hash = s.sha256 AND m.present = 1
)
AND NOT EXISTS (
  SELECT 1 FROM mirror_memberships m JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id
  WHERE m.account_id = s.account_id AND m.source_hash = s.sha256 AND m.present = 0
  AND (b.uid_validity <> m.uid_validity OR b.catalog_state <> 'listed' OR b.selectable = 0)
)
AND NOT EXISTS (
  SELECT 1 FROM mirror_effects e WHERE e.account_id = s.account_id
  AND (
    e.phase <> 'settled' OR e.certainty IN ('partial', 'unknown') OR
    CASE WHEN json_valid(CAST(e.evidence AS TEXT)) THEN COALESCE(
      json_extract(CAST(e.evidence AS TEXT), '$.Intent.Source.AccountID') <> s.account_id OR
      json_type(CAST(e.evidence AS TEXT), '$.Intent.Source.MailboxID') <> 'integer' OR
      json_type(CAST(e.evidence AS TEXT), '$.Intent.Source.UIDValidity') <> 'integer' OR
      json_type(CAST(e.evidence AS TEXT), '$.Intent.Source.UID') <> 'integer', 1
    ) OR EXISTS (
      SELECT 1 FROM mirror_memberships m WHERE m.account_id = s.account_id AND m.source_hash = s.sha256
      AND m.mailbox_id = json_extract(CAST(e.evidence AS TEXT), '$.Intent.Source.MailboxID')
      AND m.uid_validity = json_extract(CAST(e.evidence AS TEXT), '$.Intent.Source.UIDValidity')
      AND m.uid = json_extract(CAST(e.evidence AS TEXT), '$.Intent.Source.UID')
    ) ELSE 1 END
  )
)
`

// deferredMirrorCollection reports a collection pass that kept every candidate
// because draft dependencies could not be established.
func deferredMirrorCollection(reason string) *mail.LinuxSyncCollection {
	return &mail.LinuxSyncCollection{State: "deferred", Reason: reason}
}

// collectAbsentMirrorSources returns a deferral, without error, when draft
// evidence is incomplete or unreadable; every candidate then stays retained.
func (store *LinuxMirror) collectAbsentMirrorSources(ctx context.Context, paths statepaths.Paths, account, createdRestoreEpoch string) (*mail.LinuxSyncCollection, error) {
	if err := paths.RequireRestoredAccount(ctx, account, createdRestoreEpoch); err != nil {
		return nil, err
	}
	// Check for actual work before reading draft metadata.
	var eligible bool
	if err := store.database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_sources s WHERE `+
		eligibleMirrorCollectionSource+" )", account).Scan(&eligible); err != nil || !eligible {
		return nil, classifyMirrorError(err)
	}
	roots, err := mail.ReadDraftSourceDependencies(ctx, filepath.Join(paths.Data, "drafts"))
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, privatefile.ErrChanged):
		return deferredMirrorCollection("draft_dependencies_incomplete"), nil
	case err != nil:
		return deferredMirrorCollection("draft_store_unreadable"), nil
	}
	protected := append([]string{}, roots.AttachmentSums...)
	for _, value := range roots.SourceRefs {
		ref, err := mailref.DecodeMessage(value)
		if err != nil {
			return deferredMirrorCollection("draft_store_unreadable"), nil
		}
		if ref.AccountID != account || ref.ExpectedStoreUUID != store.storeID {
			continue
		}
		var digest string
		err = store.database.QueryRowContext(ctx, `SELECT COALESCE(source_hash, '') FROM mirror_memberships
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?`, account, ref.ExpectedStoreMailboxID,
			ref.ExpectedIMAPUIDValidity, ref.ExpectedIMAPUID).Scan(&digest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, classifyMirrorError(err)
		}
		if digest != "" {
			protected = append(protected, digest)
		}
	}
	protectedJSON, err := json.Marshal(protected)
	if err != nil {
		return nil, err
	}
	candidates, err := store.mirrorCollectionCandidates(ctx, account, string(protectedJSON))
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		stamp, err := privatefile.VerifyBlob(ctx, store.root, account, candidate.digest, candidate.length, candidate.stamp)
		switch {
		case err == nil, errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged):
			if err := store.collectMirrorSource(ctx, account, candidate, stamp); err != nil && !errors.Is(err, privatefile.ErrChanged) {
				return nil, err
			}
		case errors.Is(err, privatefile.ErrChanged):
			continue
		default:
			if err := store.recordMirrorSearchSourceFailure(ctx, mirrorSearchSource{account: account, hash: candidate.digest,
				stamp: candidate.stamp}, err); err != nil {
				return nil, err
			}
		}
	}
	return nil, nil
}

func (store *LinuxMirror) mirrorCollectionCandidates(ctx context.Context, account, protected string) (_ []mirrorBlobAudit, resultErr error) {
	rows, err := store.database.QueryContext(ctx, `SELECT s.sha256, s.octet_length, s.file_stamp FROM mirror_sources s WHERE `+
		eligibleMirrorCollectionSource+`AND s.sha256 NOT IN (SELECT value FROM json_each(?))
ORDER BY s.sha256 LIMIT ?`, account, protected, mirrorCollectionLimit)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	candidates := make([]mirrorBlobAudit, 0, mirrorCollectionLimit)
	for rows.Next() {
		var candidate mirrorBlobAudit
		if err := rows.Scan(&candidate.digest, &candidate.length, &candidate.stamp); err != nil {
			return nil, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, classifyMirrorError(rows.Err())
}

func (store *LinuxMirror) collectMirrorSource(ctx context.Context, account string, candidate mirrorBlobAudit, fileStamp string) error {
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		var current bool
		if err := transaction.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_sources s WHERE `+
			eligibleMirrorCollectionSource+`AND s.sha256 = ? AND s.octet_length = ? AND s.file_stamp = ?)`,
			account, candidate.digest, candidate.length, candidate.stamp).Scan(&current); err != nil || !current {
			return err
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM mirror_search_fts WHERE rowid IN (
SELECT id FROM mirror_search_documents WHERE account_id = ? AND source_hash = ?)`, account, candidate.digest); err != nil {
			return err
		}
		if _, err := transaction.ExecContext(ctx, mirrorCollectMembershipsSQL, account, candidate.digest); err != nil {
			return err
		}
		if _, err := transaction.ExecContext(ctx, `DELETE FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
			account, candidate.digest); err != nil {
			return err
		}
		updated, err := transaction.ExecContext(ctx, `UPDATE mirror_accounts SET source_bytes = source_bytes - ?
WHERE id = ? AND source_bytes >= ?`, candidate.length, account, candidate.length)
		if err != nil {
			return err
		}
		if count, err := updated.RowsAffected(); err != nil || count != 1 {
			return errors.Join(ErrLinuxMirrorSchema, err)
		}
		// The database still records the candidate if the process stops between
		// unlink and commit. A retry can settle that witnessed absence.
		return privatefile.RemoveVerifiedBlob(ctx, store.root, account, candidate.digest, fileStamp)
	})
}
