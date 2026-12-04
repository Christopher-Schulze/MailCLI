package mailstore

import (
	"context"
	"mailcli/internal/mail"
)

func (s *Store) loadAccount(
	ctx context.Context,
	location mailboxLocation,
	records map[string]mailboxRecord,
) (mail.Account, error) {
	return s.loadAccountWithBindings(ctx, location, records, mail.AccountBindingFile{
		Version: mail.AccountBindingVersion, Bindings: []mail.AccountBinding{},
	}, false)
}

// loadSenderIdentities preserves the package-local helper used by existing
// callers while the account listing also consumes explicit coverage evidence.
func (s *Store) loadSenderIdentities(
	ctx context.Context,
	mailboxIDs []int64,
) ([]senderIdentity, error) {
	result, err := s.loadSenderIdentityResult(ctx, mailboxIDs)
	return result.identities, err
}
