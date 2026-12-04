package keychain

import "mailcli/internal/transport"

// newForTest returns a CredentialStore using the provided backend.
func newForTest(backend store) transport.CredentialStore {
	return &keychain{backend: backend}
}
