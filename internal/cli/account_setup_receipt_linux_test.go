package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const linuxSetupReceiptCrashExit = 37

type linuxSetupReceiptFixture struct {
	root     string
	paths    statepaths.Paths
	public   string
	private  string
	vault    *credentials.Vault
	base     accounts.Account
	planned  accounts.Account
	oldSlot  credentials.Slot
	newSlot  credentials.Slot
	receipts string
}

func newLinuxSetupReceiptFixture(t *testing.T) linuxSetupReceiptFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	paths := linuxSetupReceiptPaths(root)
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	accountID, oldID, newID := linuxSetupReceiptUUID(t), linuxSetupReceiptUUID(t), linuxSetupReceiptUUID(t)
	base, err := accounts.NewStore(paths).UpsertWithRetirement(ctx, accounts.Account{
		ID: accountID, Enabled: true, DisplayName: "Receipt fixture", PrimarySender: "fixture@example.org",
		SenderAliases: []string{"fixture@example.org"}, CredentialBackend: accounts.CredentialVault,
		Vault: &accounts.VaultSettings{Mode: accounts.VaultService, Recipient: public},
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: oldID},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	planned := base
	endpoint := *base.IMAP
	endpoint.CredentialID = newID
	planned.IMAP = &endpoint
	vault := credentials.NewVault(paths, keys)
	oldSlot, err := credentials.SlotFor(base, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	newSlot, err := credentials.SlotFor(planned, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Replace(ctx, oldSlot, 0, credentials.Value{Password: "active value"}, false); err != nil {
		t.Fatal(err)
	}
	return linuxSetupReceiptFixture{root: root, paths: paths, public: public, private: private, vault: vault,
		base: base, planned: planned, oldSlot: oldSlot, newSlot: newSlot, receipts: linuxSetupReceiptDirectory(paths)}
}

func linuxSetupReceiptPaths(root string) statepaths.Paths {
	return statepaths.Paths{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		State: filepath.Join(root, "state"), Cache: filepath.Join(root, "cache")}
}

func linuxSetupReceiptUUID(t *testing.T) string {
	t.Helper()
	id, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// crash runs publishLinuxAccount in a child process that exits right after
// the new slot is written and recorded, before the profile commits.
func (fixture linuxSetupReceiptFixture) crash(t *testing.T) {
	t.Helper()
	planned, err := json.Marshal(fixture.planned)
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run", "^TestLinuxSetupReceiptCrashHelper$")
	command.Env = append(os.Environ(), "MAILCLI_SETUP_RECEIPT_ROOT="+fixture.root, "MAILCLI_SETUP_RECEIPT_PUBLIC="+fixture.public,
		"MAILCLI_SETUP_RECEIPT_PRIVATE="+fixture.private, "MAILCLI_SETUP_RECEIPT_PLANNED="+string(planned))
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != linuxSetupReceiptCrashExit {
		t.Fatalf("publication did not stop between the slot write and the profile commit: %v\n%s", err, output)
	}
	if record, err := fixture.vault.Read(context.Background(), fixture.newSlot, false); err != nil || record.Value.Password != "new value" {
		t.Fatalf("interrupted attempt left no new slot to recover: %v", err)
	}
	if catalog, err := accounts.NewStore(fixture.paths).Load(context.Background()); err != nil || catalog.Accounts[0].Revision != fixture.base.Revision {
		t.Fatalf("interrupted attempt changed the profile: %v", err)
	}
}

func TestLinuxSetupReceiptCrashHelper(t *testing.T) {
	root := os.Getenv("MAILCLI_SETUP_RECEIPT_ROOT")
	if root == "" {
		return
	}
	keys, err := credentials.RecipientKeys(os.Getenv("MAILCLI_SETUP_RECEIPT_PRIVATE"), os.Getenv("MAILCLI_SETUP_RECEIPT_PUBLIC"))
	if err != nil {
		t.Fatal(err)
	}
	var planned accounts.Account
	if err := json.Unmarshal([]byte(os.Getenv("MAILCLI_SETUP_RECEIPT_PLANNED")), &planned); err != nil {
		t.Fatal(err)
	}
	paths := linuxSetupReceiptPaths(root)
	catalog, err := accounts.NewStore(paths).Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	slot, err := credentials.SlotFor(planned, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	linuxSetupAfterCredentialWrite = func() { os.Exit(linuxSetupReceiptCrashExit) }
	vault := credentials.NewVault(paths, keys)
	_, err = publishLinuxAccount(context.Background(), paths, catalog.Accounts[0], planned, vault, vault,
		[]linuxCredentialWrite{{slot: slot, value: credentials.Value{Password: "new value"}}}, false)
	t.Fatalf("publication finished instead of stopping after the slot write: %v", err)
}

func TestLinuxSetupReceiptRecoversSlotsOfAKilledSetup(t *testing.T) {
	ctx := context.Background()
	t.Run("profile not published", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		if err := recoverLinuxSetupReceipts(ctx, fixture.paths, fixture.planned, fixture.vault, false); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.vault.Read(ctx, fixture.newSlot, false); !errors.Is(err, credentials.ErrNotFound) {
			t.Fatalf("orphaned slot of the killed setup remained: %v", err)
		}
		fixture.requireActiveSlot(t)
		fixture.requireReceipts(t, 0)
	})
	t.Run("profile published before the kill", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		if _, err := accounts.NewStore(fixture.paths).UpsertWithRetirement(ctx, fixture.planned, fixture.base.Revision, nil); err != nil {
			t.Fatal(err)
		}
		if err := recoverLinuxSetupReceipts(ctx, fixture.paths, fixture.planned, fixture.vault, false); err != nil {
			t.Fatal(err)
		}
		if record, err := fixture.vault.Read(ctx, fixture.newSlot, false); err != nil || record.Revision != 1 {
			t.Fatalf("recovery deleted the slot the current profile references: %v", err)
		}
		fixture.requireReceipts(t, 0)
	})
	t.Run("other revision", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		if _, err := fixture.vault.Replace(ctx, fixture.newSlot, 1, credentials.Value{Password: "later value"}, false); err != nil {
			t.Fatal(err)
		}
		if err := recoverLinuxSetupReceipts(ctx, fixture.paths, fixture.planned, fixture.vault, false); err != nil {
			t.Fatal(err)
		}
		if record, err := fixture.vault.Read(ctx, fixture.newSlot, false); err != nil || record.Revision != 2 {
			t.Fatalf("recovery deleted a revision it did not record: %v", err)
		}
		fixture.requireReceipts(t, 0)
	})
	t.Run("live attempt", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		names := fixture.requireReceipts(t, 1)
		owner := names[0][:len(names[0])-len(linuxSetupReceiptSuffix)] + linuxSetupOwnerSuffix
		err := privatefile.WithLock(ctx, fixture.receipts, owner, func() error {
			return recoverLinuxSetupReceipts(ctx, fixture.paths, fixture.planned, fixture.vault, false)
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.vault.Read(ctx, fixture.newSlot, false); err != nil {
			t.Fatalf("recovery touched the slot of an attempt that still holds its receipt: %v", err)
		}
		fixture.requireReceipts(t, 1)
	})
	t.Run("next setup recovers first", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		retry := fixture.planned
		endpoint := *retry.IMAP
		endpoint.CredentialID = linuxSetupReceiptUUID(t)
		retry.IMAP = &endpoint
		slot, err := credentials.SlotFor(retry, credentials.IMAP)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := publishLinuxAccount(ctx, fixture.paths, fixture.base, retry, fixture.vault, fixture.vault,
			[]linuxCredentialWrite{{slot: slot, value: credentials.Value{Password: "retry value"}}}, false)
		if err != nil || saved.Revision != fixture.base.Revision+1 {
			t.Fatalf("retried setup = revision %d, %v", saved.Revision, err)
		}
		if _, err := fixture.vault.Read(ctx, fixture.newSlot, false); !errors.Is(err, credentials.ErrNotFound) {
			t.Fatalf("retried setup kept the killed attempt's slot: %v", err)
		}
		if record, err := fixture.vault.Read(ctx, slot, false); err != nil || record.Value.Password != "retry value" {
			t.Fatalf("retried setup lost its own slot: %v", err)
		}
		fixture.requireReceipts(t, 0)
	})
}

// publishNext publishes the planned profile again with a fresh IMAP slot.
func (fixture *linuxSetupReceiptFixture) publishNext(t *testing.T) (accounts.Account, error) {
	t.Helper()
	next := fixture.base
	endpoint := *next.IMAP
	endpoint.CredentialID = linuxSetupReceiptUUID(t)
	next.IMAP = &endpoint
	slot, err := credentials.SlotFor(next, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := publishLinuxAccount(context.Background(), fixture.paths, fixture.base, next, fixture.vault, fixture.vault,
		[]linuxCredentialWrite{{slot: slot, value: credentials.Value{Password: "next value"}}}, false)
	if saved.ID != "" {
		fixture.base = saved
	}
	return saved, err
}

func (fixture linuxSetupReceiptFixture) receiptDirectoryNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(fixture.receipts)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestLinuxSetupReceiptNamesDoNotGrow(t *testing.T) {
	fixture := newLinuxSetupReceiptFixture(t)
	var first []string
	for attempt := range 4 {
		if saved, err := fixture.publishNext(t); err != nil || saved.ID == "" {
			t.Fatalf("publication %d = %+v, %v", attempt, saved, err)
		}
		names := fixture.receiptDirectoryNames(t)
		if attempt == 0 {
			first = names
			continue
		}
		if !slices.Equal(names, first) {
			t.Fatalf("publication %d left %v, the first left %v", attempt, names, first)
		}
	}
	t.Run("legacy nonce receipt", func(t *testing.T) {
		fixture := newLinuxSetupReceiptFixture(t)
		fixture.crash(t)
		names := fixture.requireReceipts(t, 1)
		legacy := fixture.base.ID + "-00112233445566ff" + linuxSetupReceiptSuffix
		if err := os.Rename(filepath.Join(fixture.receipts, names[0]), filepath.Join(fixture.receipts, legacy)); err != nil {
			t.Fatal(err)
		}
		if saved, err := fixture.publishNext(t); err != nil || saved.ID == "" {
			t.Fatalf("publication after a legacy receipt = %+v, %v", saved, err)
		}
		if _, err := fixture.vault.Read(context.Background(), fixture.newSlot, false); !errors.Is(err, credentials.ErrNotFound) {
			t.Fatalf("the legacy receipt's slot remained: %v", err)
		}
		fixture.requireReceipts(t, 0)
	})
}

func TestLinuxSetupReceiptDamageNamesTheFile(t *testing.T) {
	fixture := newLinuxSetupReceiptFixture(t)
	name := fixture.base.ID + "-0123456789abcdef" + linuxSetupReceiptSuffix
	if err := os.MkdirAll(fixture.receipts, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.receipts, name), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := linuxAccountFailure(recoverLinuxSetupReceipts(context.Background(), fixture.paths, fixture.planned, fixture.vault, false))
	if errorCode(err) != "account_configuration_failed" || !strings.Contains(err.Error(), filepath.Join(fixture.receipts, name)) ||
		commandExitCodeFor("accounts.setup", err, false) != 1 {
		t.Fatalf("damaged receipt = %q, %v (exit %d)", errorCode(err), err, commandExitCodeFor("accounts.setup", err, false))
	}
}

func TestLinuxSetupReceiptCleanupFailureKeepsTheCommit(t *testing.T) {
	fixture := newLinuxSetupReceiptFixture(t)
	t.Cleanup(func() { linuxSetupAfterCredentialWrite = nil })
	// Removing the receipt needs a writable directory; the profile commit
	// and the credential slots live elsewhere.
	linuxSetupAfterCredentialWrite = func() {
		if err := os.Chmod(fixture.receipts, 0o500); err != nil {
			t.Error(err)
		}
	}
	saved, err := fixture.publishNext(t)
	linuxSetupAfterCredentialWrite = nil
	if chmodErr := os.Chmod(fixture.receipts, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err != nil || saved.Revision != fixture.planned.Revision+1 {
		t.Fatalf("committed publication with a stuck receipt = revision %d, %v", saved.Revision, err)
	}
	fixture.requireReceipts(t, 1)
	if err := recoverLinuxSetupReceipts(context.Background(), fixture.paths, saved, fixture.vault, false); err != nil {
		t.Fatal(err)
	}
	fixture.requireReceipts(t, 0)
	slot, err := credentials.SlotFor(saved, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	if record, err := fixture.vault.Read(context.Background(), slot, false); err != nil || record.Value.Password != "next value" {
		t.Fatalf("recovery touched the committed slot: %v", err)
	}
}

func (fixture linuxSetupReceiptFixture) requireActiveSlot(t *testing.T) {
	t.Helper()
	record, err := fixture.vault.Read(context.Background(), fixture.oldSlot, false)
	if err != nil || record.Value.Password != "active value" {
		t.Fatalf("recovery changed the slot the base profile references: %v", err)
	}
}

func (fixture linuxSetupReceiptFixture) requireReceipts(t *testing.T, want int) []string {
	t.Helper()
	entries, err := os.ReadDir(fixture.receipts)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == linuxSetupReceiptSuffix {
			names = append(names, entry.Name())
		}
	}
	if len(names) != want {
		t.Fatalf("receipts = %v, want %d", names, want)
	}
	return names
}
