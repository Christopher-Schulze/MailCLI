package statepaths

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
)

type restoreError string

func (e restoreError) Error() string     { return string(e) }
func (e restoreError) ErrorCode() string { return "restore_quarantine" }

const (
	ErrRestoreAccount = restoreError("the historical account is quarantined; verify the restore and resume it explicitly with accounts setup --resume-restored --confirm")
	ErrRestoreMarker  = restoreError("the private restore marker cannot be verified against this data root; inspect the restored store and preserve the original backup")
	ErrRestoreDraft   = restoreError("the historical draft is quarantined; inspect its retained evidence or create and review a fresh draft")
	ErrRestoreEffect  = restoreError("a historical mailbox effect on this message needs verification; inspect the retained result and provider state before issuing another change")
)

// RestoreEpoch reads the independent epoch named by the operator before opening
// a restored snapshot. The same marker remains authoritative after resuming.
func (p Paths) RestoreEpoch(ctx context.Context) (string, error) {
	payload, err := privatefile.Read(ctx, p.Data, "restore.pending", 128)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		root, err := privatefile.OpenDirectory(ctx, filepath.Join(p.Data, "restore"), false)
		if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
			return "", nil
		}
		if err == nil {
			err = root.Close()
		}
		return "", errors.Join(ErrRestoreMarker, err)
	}
	if err != nil {
		return "", errors.Join(ErrRestoreMarker, err)
	}
	store, epochLine, split := strings.Cut(string(payload), "\n")
	epoch, terminated := strings.CutSuffix(epochLine, "\n")
	if !split || !terminated || !mailref.ValidUUID(store) || !mailref.ValidUUID(epoch) || store == epoch {
		return "", ErrRestoreMarker
	}
	expected, err := p.ReadStoreID(ctx)
	if err != nil || expected != store {
		return "", errors.Join(ErrRestoreMarker, err)
	}
	return epoch, nil
}

func (p Paths) RequireRestoredAccount(ctx context.Context, accountID string) error {
	epoch, err := p.RestoreEpoch(ctx)
	if err != nil || epoch == "" {
		return err
	}
	if !mailref.ValidUUID(accountID) {
		return ErrRestoreAccount
	}
	proof, err := privatefile.Read(ctx, filepath.Join(p.Data, "restore"), accountID, 128)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return ErrRestoreAccount
	}
	if err != nil {
		return errors.Join(ErrRestoreMarker, err)
	}
	if string(proof) != epoch+"\n" {
		return ErrRestoreAccount
	}
	return nil
}

// RecordRestoredAccount publishes clearance only after the caller has committed
// the fresh epoch and revalidated the selected account over authenticated TLS.
func (p Paths) RecordRestoredAccount(ctx context.Context, epoch, accountID string) error {
	if !mailref.ValidUUID(epoch) || !mailref.ValidUUID(accountID) {
		return ErrRestoreMarker
	}
	return privatefile.Update(ctx, filepath.Join(p.Data, "restore"), accountID, 128, func(_ []byte) ([]byte, error) {
		current, err := p.RestoreEpoch(ctx)
		if err != nil || current != epoch {
			return nil, errors.Join(ErrRestoreMarker, err)
		}
		return []byte(epoch + "\n"), nil
	})
}
