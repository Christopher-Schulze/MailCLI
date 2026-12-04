package mailstore

import (
	"context"
	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

// SyncCheck inspects server-vs-local message counts across mailboxes without launching Mail.app.
func syncIdentity(account mail.Account, credentials transport.CredentialStore) (string, string, int, string, error) {
	return syncIdentityWithBindings(context.Background(), account, credentials, mail.AccountBindingFile{
		Version: mail.AccountBindingVersion, Bindings: []mail.AccountBinding{},
	})
}
