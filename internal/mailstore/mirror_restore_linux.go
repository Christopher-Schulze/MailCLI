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
	if err := verifyMirrorProfile(ctx, paths, profile); err != nil {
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
	err := store.database.QueryRowContext(ctx, `SELECT EXISTS (
SELECT 1 FROM mirror_effects
WHERE account_id = ? AND (phase <> 'settled' OR certainty IN ('partial', 'unknown'))
AND CASE WHEN json_valid(CAST(evidence AS TEXT)) THEN
    json_extract(evidence, '$.Intent.Epoch') IS NOT ?
    AND json_extract(evidence, '$.Intent.Source.MailboxID') = ?
    AND json_extract(evidence, '$.Intent.Source.UIDValidity') = ?
    AND json_extract(evidence, '$.Intent.Source.UID') = ?
ELSE 1 END)`, key.AccountID, store.restoreEpoch, key.MailboxID, key.UIDValidity, key.UID).Scan(&blocked)
	if err != nil {
		return classifyMirrorError(err)
	}
	if blocked {
		return statepaths.ErrRestoreEffect
	}
	return nil
}
