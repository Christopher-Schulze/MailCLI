package mailstore

import "context"

func (s *Store) readExcerptSource(ctx context.Context, ref string) (data []byte, complete bool, localPartial bool, resultErr error) {
	data, complete, localPartial, _, resultErr = s.readExcerptSourceUnless(ctx, ref, nil)
	return data, complete, localPartial, resultErr
}
