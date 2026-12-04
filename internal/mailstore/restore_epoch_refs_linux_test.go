//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func TestLinuxServerRefsShareTheRestoreEpochWithoutAMirror(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: mirrorFixtureAccountA, Enabled: true, DisplayName: "Restored mailbox", PrimarySender: "reader@example.invalid",
		SenderAliases: []string{"reader@example.invalid"},
		IMAP: &accounts.Endpoint{Host: "imap.example.invalid", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "test-profile-credential"},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	storeID, err := paths.ReadStoreID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	epoch, _, err := paths.BeginRestore(t.Context(), storeID)
	if err != nil || epoch == "" || epoch == storeID {
		t.Fatalf("restore epoch = %q, %v", epoch, err)
	}
	// No mirror file exists: the issuer runs on a nil store, as messages new does.
	var store *LinuxMirror
	scope, compareLocal, err := store.newMessagesServerScope(t.Context(), paths, profile)
	if err != nil {
		t.Fatal(err)
	}
	if compareLocal || scope.ReferenceEpoch != epoch || scope.StoreUUID != storeID {
		t.Errorf("issued scope = %+v (compare local %t); want the restore epoch %s", scope, compareLocal, epoch)
	}
	scope.MailboxName = "INBOX"
	ref, err := mailref.EncodeServer(mailref.Server{
		AccountID: profile.ID, MailboxPath: []string{"INBOX"}, UIDValidity: 7, UID: 9, Scope: &scope,
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := NewLinuxReadGateway(func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error) {
		return transport.ImapConfig{}, errors.New("the reference check needs no credentials")
	})
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	target, err := reader.readTarget(t.Context(), ref)
	if err != nil || !target.server || target.uid != 9 || reader.identity.ReferenceEpoch != epoch {
		t.Fatalf("reader rejected the just-issued server ref: %+v, %v (reader epoch %s)", target, err, reader.identity.ReferenceEpoch)
	}
}
