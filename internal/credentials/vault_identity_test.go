package credentials

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/statepaths"
)

func TestInteractiveVaultOpensOnceForSlotOperations(t *testing.T) {
	const password = "fixture provider password"
	passphrase := []byte(" fixture passphrase with deliberate spaces ")
	t.Cleanup(func() { clear(passphrase) })
	paths, profile, prepared := prepareInteractiveVaultFixture(t, passphrase)
	vault, err := OpenInteractiveVault(t.Context(), paths, profile, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []Protocol{IMAP, SMTP} {
		slot, err := SlotFor(profile, protocol)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vault.Replace(t.Context(), slot, 0, Value{Password: password}, false); err != nil {
			t.Fatal(err)
		}
		name, err := vault.filename(slot)
		if err != nil {
			t.Fatal(err)
		}
		ciphertext, err := os.ReadFile(filepath.Join(slot.vaultDirectory(vault.root), name))
		if err != nil || !bytes.Contains(ciphertext, []byte("\n-> X25519 ")) || bytes.Contains(ciphertext, []byte(password)) {
			t.Fatal("credential slot does not use the vault's public key")
		}
		current, err := vault.Read(t.Context(), slot, false)
		if err != nil || current.Revision != 1 || current.Value.Password != password {
			t.Fatal("could not reopen the encrypted credential slot")
		}
		if _, err := vault.Replace(t.Context(), slot, 1, Value{Password: password + " updated"}, false); err != nil {
			t.Fatal(err)
		}
		if err := vault.Delete(t.Context(), slot, 2, false); err != nil {
			t.Fatal(err)
		}
	}
	envelope, err := os.ReadFile(filepath.Join(prepared.identity.binding.directory(prepared.root), vaultIdentityFilename))
	if err != nil || !bytes.Contains(envelope, []byte("\n-> scrypt ")) || bytes.Contains(envelope, passphrase) {
		t.Fatal("vault identity envelope does not use passphrase encryption")
	}
	legacy := profile
	legacy.Vault = nil
	oldSlot, err := SlotFor(legacy, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.Read(t.Context(), oldSlot, false); !errors.Is(err, ErrBinding) {
		t.Fatal("new identity vault accepted a slot outside its namespace")
	}
}

func TestInteractiveVaultRewrapKeepsSlotsAndRejectsStaleEnvelope(t *testing.T) {
	first := []byte("fixture existing passphrase")
	next := []byte("fixture updated passphrase")
	t.Cleanup(func() {
		clear(first)
		clear(next)
	})
	paths, profile, vault := prepareInteractiveVaultFixture(t, first)
	slot, err := SlotFor(profile, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	const password = "fixture original provider password"
	if _, err := vault.Replace(t.Context(), slot, 0, Value{Password: password}, false); err != nil {
		t.Fatal(err)
	}
	stale, err := OpenInteractiveVault(t.Context(), paths, profile, first)
	if err != nil {
		t.Fatal(err)
	}
	folder := slot.vaultDirectory(vault.root)
	slotFile := filepath.Join(folder, slot.vaultFilename())
	slotBytes, err := os.ReadFile(slotFile)
	if err != nil {
		t.Fatal(err)
	}
	slotInfo, err := os.Stat(slotFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.RewrapIdentity(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if err := stale.RewrapIdentity(t.Context(), first); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale envelope replaced its successor: %v", err)
	}
	if _, err := OpenInteractiveVault(t.Context(), paths, profile, first); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatalf("old passphrase still opened the current envelope: %v", err)
	}
	newBytes, err := os.ReadFile(slotFile)
	if err != nil || !bytes.Equal(slotBytes, newBytes) {
		t.Fatal("passphrase change rewrote the encrypted slot")
	}
	newInfo, err := os.Stat(slotFile)
	if err != nil || !os.SameFile(slotInfo, newInfo) {
		t.Fatal("passphrase change replaced the original slot")
	}
	restoredData, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	restoredPaths := statepaths.Paths{Data: restoredData}
	restoredRoot := slot.vaultDirectory(filepath.Join(restoredPaths.Data, "credentials"))
	if err := os.MkdirAll(restoredRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{vaultIdentityFilename, slot.vaultFilename()} {
		payload, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(restoredRoot, name), payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	restored, err := OpenInteractiveVault(t.Context(), restoredPaths, profile, next)
	if err != nil {
		t.Fatal(err)
	}
	record, err := restored.Read(t.Context(), slot, false)
	if err != nil || record.Revision != 1 || record.Value.Password != password {
		t.Fatal("restored envelope could not authenticate the original slot")
	}
	profile.Vault = &accounts.VaultSettings{Mode: accounts.VaultInteractive,
		IdentityID: profile.Vault.IdentityID, Recipient: "age1different-expected-recipient"}
	if _, err := OpenInteractiveVault(t.Context(), restoredPaths, profile, next); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatal("copied identity was accepted under a different expected recipient")
	}
}

func prepareInteractiveVaultFixture(t *testing.T, passphrase []byte) (statepaths.Paths, accounts.Account, *Vault) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	profile := testAccount(t)
	profile.SMTP.CredentialID = "id2"
	vault, settings, err := PrepareInteractiveVault(t.Context(), paths, profile.ID, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	profile.CredentialBackend, profile.Vault = accounts.CredentialVault, &settings
	if _, err := os.Stat(paths.Data); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preparing an identity wrote files before account publication")
	}
	written, err := vault.PublishPreparedIdentity(t.Context())
	if err != nil || !written {
		t.Fatalf("could not publish staged identity: %v", err)
	}
	return paths, profile, vault
}
