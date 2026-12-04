package mailstore

import (
	"context"
	"mailcli/internal/mail"
)

func (s *Store) findSentCandidate(
	ctx context.Context,
	baseline sendBaseline,
	draft mail.Draft,
) (mail.MessageSummary, bool, error) {
	return s.findMailboxCandidate(ctx, baseline, draft, true)
}
