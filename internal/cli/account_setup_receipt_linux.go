package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	linuxSetupReceiptVersion = 1
	linuxSetupReceiptMaximum = 1 << 20
	linuxSetupReceiptSuffix  = ".pending"
	linuxSetupOwnerSuffix    = ".owner"
	// linuxSetupOwnerProbe bounds the wait for a receipt's owner lock: a
	// live attempt holds it for its whole publication, a dead one never.
	linuxSetupOwnerProbe = 50 * time.Millisecond
	// linuxSetupPublishWait bounds how long a publication waits for another
	// live publication of the same account to end.
	linuxSetupPublishWait = 30 * time.Second
)

// linuxSetupReceipt durably names every credential slot one account
// publication attempt writes before its profile commits, so a later
// publication can delete the slots of an attempt that died in between.
type linuxSetupReceipt struct {
	Version int                     `json:"version"`
	Planned accounts.Account        `json:"planned"`
	Slots   []linuxSetupReceiptSlot `json:"slots"`
}

// linuxSetupReceiptSlot is recorded before its write; Revision is set once
// the write returned, so 0 marks a write whose outcome the attempt never saw.
type linuxSetupReceiptSlot struct {
	Protocol credentials.Protocol `json:"protocol"`
	Revision uint64               `json:"revision,omitempty"`
}

type linuxSetupJournal struct {
	directory string
	name      string
	receipt   linuxSetupReceipt
}

func linuxSetupReceiptDirectory(paths statepaths.Paths) string {
	return filepath.Join(paths.State, "account-setup")
}

// newLinuxSetupJournal names the receipt and its owner lock after the account
// and its credential backend identity. Publications to one backend serialize
// on that owner lock and reuse the same two files; a receipt that recovery
// keeps because it belongs to another backend never shares their name.
func newLinuxSetupJournal(paths statepaths.Paths, planned accounts.Account) (*linuxSetupJournal, error) {
	identity, err := json.Marshal(struct {
		Backend accounts.CredentialBackend `json:"backend"`
		Vault   *accounts.VaultSettings    `json:"vault"`
	}{planned.CredentialBackend, planned.Vault})
	if err != nil {
		return nil, fmt.Errorf("name the account setup receipt: %w", err)
	}
	digest := sha256.Sum256(identity)
	return &linuxSetupJournal{
		directory: linuxSetupReceiptDirectory(paths),
		name:      planned.ID + "-" + hex.EncodeToString(digest[:8]) + linuxSetupReceiptSuffix,
		receipt:   linuxSetupReceipt{Version: linuxSetupReceiptVersion, Planned: planned, Slots: []linuxSetupReceiptSlot{}},
	}, nil
}

func (journal *linuxSetupJournal) ownerName() string {
	return strings.TrimSuffix(journal.name, linuxSetupReceiptSuffix) + linuxSetupOwnerSuffix
}

func (journal *linuxSetupJournal) save(ctx context.Context) error {
	payload, err := json.Marshal(journal.receipt)
	if err != nil {
		return err
	}
	return privatefile.Update(ctx, journal.directory, journal.name, linuxSetupReceiptMaximum,
		func([]byte) ([]byte, error) { return payload, nil })
}

// plan records the slot before its write; record stores the written revision.
func (journal *linuxSetupJournal) plan(ctx context.Context, slot credentials.Slot) (int, error) {
	protocol, err := linuxSlotProtocol(journal.receipt.Planned, slot)
	if err != nil {
		return -1, err
	}
	journal.receipt.Slots = append(journal.receipt.Slots, linuxSetupReceiptSlot{Protocol: protocol})
	return len(journal.receipt.Slots) - 1, journal.save(ctx)
}

func (journal *linuxSetupJournal) record(ctx context.Context, index int, revision uint64) error {
	journal.receipt.Slots[index].Revision = revision
	return journal.save(ctx)
}

func (journal *linuxSetupJournal) remove(ctx context.Context) error {
	return removeLinuxSetupReceipt(ctx, journal.directory, journal.name)
}

func removeLinuxSetupReceipt(ctx context.Context, directory, name string) error {
	err := privatefile.Remove(ctx, directory, name, linuxSetupReceiptMaximum, func([]byte) error { return nil })
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return nil
	}
	return err
}

func linuxSlotProtocol(profile accounts.Account, slot credentials.Slot) (credentials.Protocol, error) {
	for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
		candidate, err := credentials.SlotFor(profile, protocol)
		if err == nil && reflect.DeepEqual(candidate, slot) {
			return protocol, nil
		}
	}
	return "", fmt.Errorf("account setup receipt: %w", credentials.ErrBinding)
}

// recoverLinuxSetupReceipts deletes the recorded slots of dead publication
// attempts for the account that backend can address. A slot the current
// profile references, or one whose revision differs from the recorded write,
// is kept. A receipt of a live attempt, or one for another credential
// backend or vault identity, stays untouched.
func recoverLinuxSetupReceipts(ctx context.Context, paths statepaths.Paths, target accounts.Account,
	backend credentials.Store, interactive bool) error {
	if backend == nil {
		return nil
	}
	directory := linuxSetupReceiptDirectory(paths)
	root, err := privatefile.OpenDirectory(ctx, directory, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := root.ReadDir(-1)
	if err := errors.Join(err, root.Close()); err != nil {
		return fmt.Errorf("list account setup receipts: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		// <id>-<backend digest> receipts and legacy <id>-<nonce> receipts.
		if !strings.HasPrefix(name, target.ID+"-") || !strings.HasSuffix(name, linuxSetupReceiptSuffix) {
			continue
		}
		owner := strings.TrimSuffix(name, linuxSetupReceiptSuffix) + linuxSetupOwnerSuffix
		err := privatefile.WithLockWait(ctx, directory, owner, linuxSetupOwnerProbe, func() error {
			return recoverLinuxSetupReceipt(ctx, paths, directory, name, target, backend, interactive)
		})
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func recoverLinuxSetupReceipt(ctx context.Context, paths statepaths.Paths, directory, name string, target accounts.Account,
	backend credentials.Store, interactive bool) error {
	payload, err := privatefile.Read(ctx, directory, name, linuxSetupReceiptMaximum)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	var receipt linuxSetupReceipt
	if err := json.Unmarshal(payload, &receipt); err != nil || receipt.Version != linuxSetupReceiptVersion ||
		receipt.Planned.ID != target.ID {
		return &commandError{code: "account_configuration_failed",
			message: "account setup receipt " + filepath.Join(directory, name) + " is damaged; inspect it, then remove it before retrying the account change",
			cause:   errors.Join(err, credentials.ErrInvalidRecord)}
	}
	if !sameLinuxCredentialBackend(receipt.Planned, target) {
		return nil
	}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return err
	}
	var referenced []credentials.Slot
	if current, err := catalog.Find(target.ID); err == nil {
		for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
			if slot, err := credentials.SlotFor(current, protocol); err == nil {
				referenced = append(referenced, slot)
			}
		}
	} else if !errors.Is(err, accounts.ErrProfileNotFound) {
		return err
	}
	for _, recorded := range receipt.Slots {
		slot, err := credentials.SlotFor(receipt.Planned, recorded.Protocol)
		if err != nil {
			return err
		}
		if containsLinuxSlot(referenced, slot) {
			continue
		}
		stored, err := backend.Read(ctx, slot, interactive)
		if errors.Is(err, credentials.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if recorded.Revision != 0 && stored.Revision != recorded.Revision {
			continue
		}
		if err := backend.Delete(ctx, slot, stored.Revision, interactive); err != nil && !errors.Is(err, credentials.ErrNotFound) {
			return err
		}
	}
	return removeLinuxSetupReceipt(ctx, directory, name)
}

func containsLinuxSlot(slots []credentials.Slot, slot credentials.Slot) bool {
	for _, candidate := range slots {
		if reflect.DeepEqual(candidate, slot) {
			return true
		}
	}
	return false
}
