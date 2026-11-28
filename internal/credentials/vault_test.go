package credentials

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"filippo.io/age"

	"mailcli/internal/statepaths"
)

func TestVaultRecipientRoundTripAndRestrictedPublication(t *testing.T) {
	ctx := context.Background()
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Data: filepath.Join(data, "data")}
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	account := testAccount(t)
	slot, err := SlotFor(account, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	before := Value{Password: "fixture vault credential"}
	vault := NewVault(paths, keys)
	created, err := vault.Replace(ctx, slot, 0, before, false)
	if err != nil || created.Revision != 1 {
		t.Fatalf("create: revision=%d, error=%v", created.Revision, err)
	}
	name, err := vault.filename(slot)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(vault.root, name)
	ciphertext, err := os.ReadFile(path)
	if err != nil || bytes.Contains(ciphertext, []byte(before.Password)) ||
		bytes.Contains(ciphertext, []byte(private)) || !bytes.HasPrefix(ciphertext, []byte("age-encryption.org/v1\n")) {
		t.Fatal("vault file did not match its encrypted storage contract")
	}
	for _, item := range []struct {
		path string
		mode os.FileMode
	}{
		{vault.root, 0o700},
		{path, 0o600},
		{path + ".lock", 0o600},
	} {
		stat, err := os.Stat(item.path)
		if err != nil || stat.Mode().Perm() != item.mode {
			t.Fatalf("vault permissions: %v", err)
		}
	}
	// Decode with the public age API, independently of the vault's open path.
	identity, err := age.ParseX25519Identity(private)
	if err != nil {
		t.Fatal("generated fixture key could not be parsed")
	}
	decrypted, err := age.Decrypt(bytes.NewReader(ciphertext), identity)
	if err != nil {
		t.Fatal("standard age consumer could not decrypt the fixture")
	}
	payload, err := io.ReadAll(decrypted)
	if err != nil {
		t.Fatal("standard age consumer did not read the complete fixture")
	}
	defer clear(payload)
	if !bytes.Contains(payload, []byte(before.Password)) {
		t.Fatal("decoded fixture value differs")
	}
	reopened := NewVault(paths, keys)
	record, err := reopened.Read(ctx, slot, false)
	if err != nil || record != created {
		t.Fatalf("vault reopen: revision=%d, error=%v", record.Revision, err)
	}
	if _, err := NewVault(paths, VaultKeys{}).Read(ctx, slot, false); !errors.Is(err, ErrUnlockRequired) {
		t.Fatalf("vault without key: %v", err)
	}
	if _, err := reopened.Replace(ctx, slot, 0, before, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("existing vault replacement without revision: %v", err)
	}
	var workers sync.WaitGroup
	results := make(chan error, 2)
	for _, replacement := range []string{"fixture rotation one", "fixture rotation two"} {
		workers.Go(func() {
			_, err := NewVault(paths, keys).Replace(ctx, slot, created.Revision, Value{Password: replacement}, false)
			results <- err
		})
	}
	workers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	updated, err := reopened.Read(ctx, slot, false)
	if err != nil || updated.Revision != 2 || successes != 1 {
		t.Fatalf("rotation: successes=%d, revision=%d, error=%v", successes, updated.Revision, err)
	}
	if err := reopened.Delete(ctx, slot, 1, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale vault removal: %v", err)
	}
	if err := reopened.Delete(ctx, slot, 2, false); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Read(ctx, slot, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed vault item: %v", err)
	}
}

func TestVaultRejectsWrongKeysOrChangedCiphertext(t *testing.T) {
	ctx := context.Background()
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Data: data}
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	otherPublic, otherPrivate, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RecipientKeys(otherPrivate, public); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatalf("unrelated key for configured recipient: %v", err)
	}
	keys, err := RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	wrongKeys, err := RecipientKeys(otherPrivate, otherPublic)
	if err != nil {
		t.Fatal(err)
	}
	slot, err := SlotFor(testAccount(t), IMAP)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(paths, keys)
	if _, err := vault.Replace(ctx, slot, 0, Value{Password: "fixture content"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := NewVault(paths, wrongKeys).Read(ctx, slot, false); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatalf("read with unrelated key: %v", err)
	}
	original, err := vault.filename(slot)
	if err != nil {
		t.Fatal(err)
	}
	ciphertext, err := os.ReadFile(filepath.Join(vault.root, original))
	if err != nil {
		t.Fatal(err)
	}
	otherSlot, err := SlotFor(testAccount(t), IMAP)
	if err != nil {
		t.Fatal(err)
	}
	swapped, err := vault.filename(otherSlot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault.root, swapped), ciphertext, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Read(ctx, otherSlot, false); !errors.Is(err, ErrBinding) {
		t.Fatalf("other account's authentic encrypted record: %v", err)
	}
	path := filepath.Join(vault.root, original)
	for _, damaged := range [][]byte{ciphertext[:len(ciphertext)-1], append(append([]byte(nil), ciphertext...), 0)} {
		if err := os.WriteFile(path, damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := vault.Read(ctx, slot, false); !errors.Is(err, ErrVaultAuthentication) {
			t.Fatalf("damaged vault record: %v", err)
		}
	}
}

func TestVaultStagesNewUnlockWithoutChangingCurrentSlot(t *testing.T) {
	ctx := context.Background()
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Data: data}
	account := testAccount(t)
	currentSlot, err := SlotFor(account, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	currentKeys, err := PassphraseKeys("existing local fixture passphrase")
	if err != nil {
		t.Fatal(err)
	}
	current := NewVault(paths, currentKeys)
	initial, err := current.Replace(ctx, currentSlot, 0, Value{Password: "fixture value kept through rekey"}, false)
	if err != nil {
		t.Fatal(err)
	}
	account.IMAP.CredentialID = "new-slot"
	account.SMTP.CredentialID = "new-slot"
	nextSlot, err := SlotFor(account, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	nextKeys, err := RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	next := NewVault(paths, nextKeys)
	if _, err := next.Replace(ctx, nextSlot, 0, initial.Value, false); err != nil {
		t.Fatal(err)
	}
	if old, err := current.Read(ctx, currentSlot, false); err != nil || old != initial {
		t.Fatalf("staging changed the current slot: %v", err)
	}
	if verified, err := NewVault(paths, nextKeys).Read(ctx, nextSlot, false); err != nil || verified != initial {
		t.Fatalf("new unlock did not independently verify the staged slot: %v", err)
	}
	if _, err := current.Read(ctx, nextSlot, false); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatalf("old key unlocked the staged record: %v", err)
	}
	if err := current.Delete(ctx, currentSlot, initial.Revision, false); err != nil {
		t.Fatal(err)
	}
	if record, err := next.Read(ctx, nextSlot, false); err != nil || record != initial {
		t.Fatalf("retiring the old slot affected the new record: %v", err)
	}
}

func TestVaultPassphraseRoundTrip(t *testing.T) {
	if _, err := PassphraseKeys(""); err == nil {
		t.Fatal("empty passphrase accepted")
	}
	keys, err := PassphraseKeys(" leading and trailing spaces ")
	if err != nil {
		t.Fatal(err)
	}
	slot, err := SlotFor(testAccount(t), IMAP)
	if err != nil {
		t.Fatal(err)
	}
	sample := Record{Revision: 1, Value: Value{Password: "vault test value"}}
	vault := NewVault(statepaths.Paths{}, keys)
	ciphertext, err := vault.encrypt(context.Background(), slot, sample)
	if err != nil {
		t.Fatal(err)
	}
	record, err := vault.decrypt(context.Background(), slot, ciphertext)
	if err != nil || record != sample {
		t.Fatalf("passphrase round trip: revision=%d, error=%v", record.Revision, err)
	}
	wrongKeys, err := PassphraseKeys("leading and trailing spaces")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewVault(statepaths.Paths{}, wrongKeys).decrypt(context.Background(), slot, ciphertext); !errors.Is(err, ErrVaultAuthentication) {
		t.Fatalf("trimmed passphrase matched: %v", err)
	}
}
