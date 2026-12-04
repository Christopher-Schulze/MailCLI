package mailstore

import (
	"context"
	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

func resolveAccountEmailFromCatalog(
	ctx context.Context,
	accounts []mail.Account,
	accountID string,
	credentials transport.CredentialStore,
) (string, error) {
	sender, _, _, err := resolveAccountIdentityFromCatalog(ctx, accounts, accountID, credentials, mail.AccountBindingFile{
		Version: mail.AccountBindingVersion, Bindings: []mail.AccountBinding{},
	})
	return sender, err
}
