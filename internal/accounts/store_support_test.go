package accounts

import (
	"context"
	"mailcli/internal/mailref"
	"slices"
)

// Upsert creates a profile at expected revision zero or replaces the profile
// at exactly the expected revision. Profile identity is supplied by the caller.
func (s *Store) Upsert(ctx context.Context, input Account, expectedRevision uint64) (Account, error) {
	return s.upsert(ctx, input, expectedRevision, nil)
}

// Remove updates configuration only. The caller owns any later credential or
// mailbox policy changes. The identity and mail data remain on disk.
func (s *Store) Remove(ctx context.Context, id string, expectedRevision uint64) error {
	if !mailref.ValidUUID(id) || expectedRevision == 0 {
		return invalid("remove requires an exact account identity and revision")
	}
	return s.update(ctx, func(catalog *Catalog) error {
		index := slices.IndexFunc(catalog.Accounts, func(item Account) bool { return item.ID == id })
		if index < 0 {
			return ErrProfileNotFound
		}
		if catalog.Accounts[index].Revision != expectedRevision {
			return ErrProfileConflict
		}
		catalog.Accounts = slices.Delete(catalog.Accounts, index, index+1)
		return nil
	})
}
