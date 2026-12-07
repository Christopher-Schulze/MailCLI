//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"errors"

	"mailcli/internal/accounts"
	"mailcli/internal/statepaths"
)

// CommitRestoredAccount fixes the fresh epoch in an SQLite transaction before
// publishing clearance. Old effect rows remain available and their epoch keeps
// unresolved operations fenced when a caller supplies a fresh message ref.
func (store *LinuxMirror) CommitRestoredAccount(ctx context.Context, paths statepaths.Paths, profile accounts.Account) error {
	if store.restoreEpoch == "" {
		return statepaths.ErrRestoreMarker
	}
	if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
		return err
	}
	if err := store.write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := verifyMirrorCatalogScope(ctx, tx, profile); err != nil {
			return err
		}
		epoch, err := paths.RestoreEpoch(ctx)
		if err != nil || epoch != store.restoreEpoch {
			return errors.Join(statepaths.ErrRestoreMarker, err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE mirror_identity SET reference_epoch = ? WHERE singleton = 1`, epoch)
		return err
	}); err != nil {
		return err
	}
	if err := paths.RecordRestoredAccount(ctx, store.restoreEpoch, profile.ID); err != nil {
		return errors.Join(statepaths.ErrRestoreMarker, err)
	}
	return nil
}

func (store *LinuxMirror) guardHistoricalEffect(ctx context.Context, intent mirrorEffectIntent) error {
	if store.restoreEpoch == "" {
		return nil
	}
	var blocked bool
	key := intent.Source
	err := store.database.QueryRowContext(ctx, `WITH unresolved(payload) AS (
SELECT CAST(evidence AS TEXT) FROM mirror_effects
WHERE account_id = ? AND (phase <> 'settled' OR certainty IN ('partial', 'unknown'))
)
SELECT EXISTS (SELECT 1 FROM unresolved WHERE CASE WHEN json_valid(payload) THEN
    CASE WHEN json_type(payload, '$.Intent.Epoch') IS 'text'
        AND json_extract(payload, '$.Intent.Source.AccountID') IS ?
        AND json_type(payload, '$.Intent.Source.MailboxID') IS 'integer'
        AND json_type(payload, '$.Intent.Source.UIDValidity') IS 'integer'
        AND json_type(payload, '$.Intent.Source.UID') IS 'integer' THEN
        json_extract(payload, '$.Intent.Epoch') <> ?
        AND json_extract(payload, '$.Intent.Source.MailboxID') = ?
        AND json_extract(payload, '$.Intent.Source.UIDValidity') = ?
        AND json_extract(payload, '$.Intent.Source.UID') = ?
    ELSE 1 END
ELSE 1 END)`, key.AccountID, key.AccountID, store.restoreEpoch, key.MailboxID, key.UIDValidity, key.UID).Scan(&blocked)
	if err != nil {
		return classifyMirrorError(err)
	}
	if blocked {
		return statepaths.ErrRestoreEffect
	}
	return nil
}
