package accounts

import "context"

// Upsert creates a profile at expected revision zero or replaces the profile
// at exactly the expected revision. Profile identity is supplied by the caller.
func (s *Store) Upsert(ctx context.Context, input Account, expectedRevision uint64) (Account, error) {
	return s.upsert(ctx, input, expectedRevision, nil)
}
