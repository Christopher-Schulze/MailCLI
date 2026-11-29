package credentials

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"filippo.io/age"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	maxVaultCiphertext = 1 << 20
	maxScryptWork      = 18
)

var (
	ErrUnlockRequired      = errors.New("encrypted credential vault requires an unlock key")
	ErrVaultAuthentication = errors.New("vault credential could not be authenticated")
)

// VaultKeys carries only in-process age objects. Construct it from protected
// operator input once, then use it for the credential operations of an invocation.
type VaultKeys struct {
	recipient age.Recipient
	identity  age.Identity
}

func PassphraseKeys(passphrase string) (VaultKeys, error) {
	if len(passphrase) == 0 || len(passphrase) > maxPasswordBytes {
		return VaultKeys{}, errors.New("vault passphrase must contain 1 to 4096 bytes")
	}
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return VaultKeys{}, ErrVaultAuthentication
	}
	recipient.SetWorkFactor(maxScryptWork)
	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return VaultKeys{}, ErrVaultAuthentication
	}
	// Pin the upper bound to the pinned writer's documented default so a
	// hostile or broken file cannot demand a much more expensive unlock.
	identity.SetMaxWorkFactor(maxScryptWork)
	return VaultKeys{recipient: recipient, identity: identity}, nil
}

func RecipientKeys(privateIdentity, expectedRecipient string) (VaultKeys, error) {
	identity, err := age.ParseX25519Identity(privateIdentity)
	if err != nil {
		return VaultKeys{}, ErrVaultAuthentication
	}
	return recipientKeys(identity, expectedRecipient)
}

func recipientKeys(identity *age.X25519Identity, expectedRecipient string) (VaultKeys, error) {
	recipient := identity.Recipient()
	if expectedRecipient == "" || recipient.String() != expectedRecipient {
		return VaultKeys{}, ErrVaultAuthentication
	}
	return VaultKeys{recipient: recipient, identity: identity}, nil
}

// GenerateServiceKey returns a public recipient and a distinct private key.
// The caller delivers the private key directly to its provisioning destination.
func GenerateServiceKey() (publicRecipient, privateIdentity string, err error) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		return "", "", ErrVaultAuthentication
	}
	return identity.Recipient().String(), identity.String(), nil
}

type Vault struct {
	root     string
	keys     VaultKeys
	identity *vaultIdentity
}

var _ Store = (*Vault)(nil)

func NewVault(paths statepaths.Paths, keys VaultKeys) *Vault {
	return &Vault{root: filepath.Join(paths.Data, "credentials"), keys: keys}
}

func (v *Vault) Read(ctx context.Context, slot Slot, _ bool) (Record, error) {
	name, err := v.filename(slot)
	if err != nil {
		return Record{}, err
	}
	payload, err := privatefile.Read(ctx, slot.vaultDirectory(v.root), name, maxVaultCiphertext)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, err
	}
	return v.decrypt(ctx, slot, payload)
}

func (v *Vault) Replace(ctx context.Context, slot Slot, expectedRevision uint64, value Value, _ bool) (Record, error) {
	name, err := v.filename(slot)
	if err != nil {
		return Record{}, err
	}
	if expectedRevision >= maxRevision {
		return Record{}, ErrConflict
	}
	record := Record{Revision: expectedRevision + 1, Value: value}
	if !validRecord(slot, record) {
		return Record{}, ErrInvalidRecord
	}
	return v.writeRecord(ctx, slot, name, expectedRevision, record)
}

// CopyBoundRecord keeps the revision when an unchanged authenticated slot
// migrates to a separate interactive vault namespace.
func (v *Vault) CopyBoundRecord(ctx context.Context, target, source Slot, record Record) (Record, error) {
	if v.identity == nil || source.vaultIdentityID == target.vaultIdentityID ||
		source.accountID != target.accountID || source.id != target.id || source.method != target.method ||
		!slices.Equal(source.endpoints, target.endpoints) {
		return v.Replace(ctx, target, 0, record.Value, false)
	}
	name, err := v.filename(target)
	if err != nil {
		return Record{}, err
	}
	if !validRecord(target, record) {
		return Record{}, ErrInvalidRecord
	}
	return v.writeRecord(ctx, target, name, 0, record)
}

func (v *Vault) writeRecord(ctx context.Context, slot Slot, name string, expectedRevision uint64, record Record) (Record, error) {
	err := privatefile.Update(ctx, slot.vaultDirectory(v.root), name, maxVaultCiphertext, func(previous []byte) ([]byte, error) {
		if err := v.verifyRevision(ctx, slot, previous, expectedRevision); err != nil {
			return nil, err
		}
		return v.encrypt(ctx, slot, record)
	})
	if err != nil {
		return Record{}, err
	}
	return record, nil
}

func (v *Vault) Delete(ctx context.Context, slot Slot, expectedRevision uint64, _ bool) error {
	name, err := v.filename(slot)
	if err != nil {
		return err
	}
	if expectedRevision == 0 {
		return ErrConflict
	}
	err = privatefile.Remove(ctx, slot.vaultDirectory(v.root), name, maxVaultCiphertext, func(previous []byte) error {
		return v.verifyRevision(ctx, slot, previous, expectedRevision)
	})
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return ErrNotFound
	}
	return err
}

func (v *Vault) filename(slot Slot) (string, error) {
	if v.keys.recipient == nil || v.keys.identity == nil {
		return "", ErrUnlockRequired
	}
	if len(slot.endpoints) == 0 {
		return "", ErrBinding
	}
	if v.identity == nil && slot.vaultIdentityID != "" || v.identity != nil &&
		(slot.accountID != v.identity.binding.accountID || slot.vaultIdentityID != v.identity.binding.id) {
		return "", ErrBinding
	}
	return slot.vaultFilename(), nil
}

func (slot Slot) vaultDirectory(root string) string {
	if slot.vaultIdentityID == "" {
		return root
	}
	return (vaultIdentityBinding{accountID: slot.accountID, id: slot.vaultIdentityID}).directory(root)
}

func (slot Slot) vaultFilename() string {
	return slot.accountID + "-" + slot.id + ".age"
}

func (v *Vault) verifyRevision(ctx context.Context, slot Slot, previous []byte, expected uint64) error {
	if previous == nil {
		if expected == 0 {
			return nil
		}
		return ErrNotFound
	}
	record, err := v.decrypt(ctx, slot, previous)
	if err != nil {
		return err
	}
	if record.Revision != expected {
		return ErrConflict
	}
	return nil
}

func (v *Vault) encrypt(ctx context.Context, slot Slot, record Record) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	payload, err := encode(slot, record)
	if err != nil {
		return nil, err
	}
	defer clear(payload)
	var ciphertext bytes.Buffer
	stream, err := age.Encrypt(&ciphertext, v.keys.recipient)
	if err != nil {
		return nil, ErrVaultAuthentication
	}
	_, writeErr := stream.Write(payload)
	closeErr := stream.Close()
	if writeErr != nil || closeErr != nil || ciphertext.Len() > maxVaultCiphertext {
		return nil, ErrVaultAuthentication
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ciphertext.Bytes(), nil
}

func (v *Vault) decrypt(ctx context.Context, slot Slot, ciphertext []byte) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	stream, err := age.Decrypt(bytes.NewReader(ciphertext), v.keys.identity)
	if err != nil {
		return Record{}, ErrVaultAuthentication
	}
	payload, err := io.ReadAll(io.LimitReader(stream, maxRecordBytes+1))
	defer clear(payload)
	if err != nil || len(payload) > maxRecordBytes {
		return Record{}, ErrVaultAuthentication
	}
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	return decode(slot, payload)
}
