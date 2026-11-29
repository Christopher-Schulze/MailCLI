package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"

	"filippo.io/age"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	vaultIdentityFilename = "identity.age"
	vaultIdentityVersion  = "mailcli-vault-identity-v1"
	maxVaultIdentityBytes = 16 << 10
)

type vaultIdentityBinding struct {
	accountID string
	id        string
	recipient string
}

type vaultIdentity struct {
	binding     vaultIdentityBinding
	fingerprint [sha256.Size]byte
	staged      []byte
}

func (binding vaultIdentityBinding) directory(root string) string {
	return filepath.Join(root, "identities", binding.accountID, binding.id)
}

func PrepareInteractiveVault(ctx context.Context, paths statepaths.Paths, accountID string, passphrase []byte) (*Vault, accounts.VaultSettings, error) {
	if !mailref.ValidUUID(accountID) {
		return nil, accounts.VaultSettings{}, ErrBinding
	}
	id, err := mailref.NewUUID()
	if err != nil {
		return nil, accounts.VaultSettings{}, err
	}
	key, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, accounts.VaultSettings{}, ErrVaultAuthentication
	}
	settings := accounts.VaultSettings{Mode: accounts.VaultInteractive, Recipient: key.Recipient().String(), IdentityID: id}
	binding := vaultIdentityBinding{accountID: accountID, id: id, recipient: settings.Recipient}
	ciphertext, err := wrapVaultIdentity(ctx, binding, key, passphrase)
	if err != nil {
		return nil, accounts.VaultSettings{}, err
	}
	keys, err := recipientKeys(key, settings.Recipient)
	if err != nil {
		return nil, accounts.VaultSettings{}, err
	}
	vault := NewVault(paths, keys)
	vault.identity = &vaultIdentity{binding: binding, fingerprint: sha256.Sum256(ciphertext), staged: ciphertext}
	return vault, settings, nil
}

func OpenInteractiveVault(ctx context.Context, paths statepaths.Paths, profile accounts.Account, passphrase []byte) (*Vault, error) {
	settings := profile.Vault
	if !mailref.ValidUUID(profile.ID) || profile.CredentialBackend != accounts.CredentialVault ||
		settings == nil || settings.Mode != accounts.VaultInteractive ||
		!mailref.ValidUUID(settings.IdentityID) || settings.Recipient == "" {
		return nil, ErrBinding
	}
	binding := vaultIdentityBinding{accountID: profile.ID, id: settings.IdentityID, recipient: settings.Recipient}
	root := filepath.Join(paths.Data, "credentials")
	ciphertext, err := privatefile.Read(ctx, binding.directory(root), vaultIdentityFilename, maxVaultIdentityBytes)
	if err != nil {
		return nil, err
	}
	key, err := unwrapVaultIdentity(ctx, binding, ciphertext, passphrase)
	if err != nil {
		return nil, err
	}
	keys, err := recipientKeys(key, binding.recipient)
	if err != nil {
		return nil, err
	}
	vault := NewVault(paths, keys)
	vault.identity = &vaultIdentity{binding: binding, fingerprint: sha256.Sum256(ciphertext)}
	return vault, nil
}

func wrapVaultIdentity(ctx context.Context, binding vaultIdentityBinding, key *age.X25519Identity, passphrase []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(passphrase) == 0 || len(passphrase) > maxPasswordBytes {
		return nil, ErrVaultAuthentication
	}
	recipient, err := age.NewScryptRecipient(string(passphrase))
	if err != nil {
		return nil, ErrVaultAuthentication
	}
	recipient.SetWorkFactor(maxScryptWork)
	privateKey := key.String()
	payload := make([]byte, 0, len(vaultIdentityVersion)+len(binding.accountID)+len(binding.id)+len(privateKey)+3)
	payload = append(payload, vaultIdentityVersion...)
	payload = append(payload, '\n')
	payload = append(payload, binding.accountID...)
	payload = append(payload, '\n')
	payload = append(payload, binding.id...)
	payload = append(payload, '\n')
	payload = append(payload, privateKey...)
	defer clear(payload)
	var buffer bytes.Buffer
	stream, err := age.Encrypt(&buffer, recipient)
	if err != nil {
		return nil, ErrVaultAuthentication
	}
	_, writeErr := stream.Write(payload)
	closeErr := stream.Close()
	if writeErr != nil || closeErr != nil || buffer.Len() > maxVaultIdentityBytes {
		return nil, ErrVaultAuthentication
	}
	if _, err := unwrapVaultIdentity(ctx, binding, buffer.Bytes(), passphrase); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func unwrapVaultIdentity(ctx context.Context, binding vaultIdentityBinding, ciphertext, passphrase []byte) (*age.X25519Identity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(passphrase) == 0 || len(passphrase) > maxPasswordBytes {
		return nil, ErrVaultAuthentication
	}
	identity, err := age.NewScryptIdentity(string(passphrase))
	if err != nil {
		return nil, ErrVaultAuthentication
	}
	identity.SetMaxWorkFactor(maxScryptWork)
	stream, err := age.Decrypt(bytes.NewReader(ciphertext), identity)
	if err != nil {
		return nil, ErrVaultAuthentication
	}
	payload, err := io.ReadAll(io.LimitReader(stream, 512))
	defer clear(payload)
	fields := bytes.Split(payload, []byte{'\n'})
	if err != nil || len(payload) == 512 || len(fields) != 4 || string(fields[0]) != vaultIdentityVersion ||
		string(fields[1]) != binding.accountID || string(fields[2]) != binding.id {
		return nil, ErrVaultAuthentication
	}
	key, err := age.ParseX25519Identity(string(fields[3]))
	if err != nil || key.Recipient().String() != binding.recipient {
		return nil, ErrVaultAuthentication
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return key, nil
}

func (v *Vault) PublishPreparedIdentity(ctx context.Context) (bool, error) {
	if v.identity == nil || len(v.identity.staged) == 0 {
		return false, nil
	}
	err := privatefile.Update(ctx, v.identity.binding.directory(v.root), vaultIdentityFilename, maxVaultIdentityBytes, func(old []byte) ([]byte, error) {
		if old != nil {
			return nil, ErrConflict
		}
		return v.identity.staged, nil
	})
	if err != nil {
		return false, err
	}
	v.identity.staged = nil
	return true, nil
}

func (v *Vault) RewrapIdentity(ctx context.Context, passphrase []byte) error {
	key, ok := v.keys.identity.(*age.X25519Identity)
	if v.identity == nil || !ok {
		return ErrBinding
	}
	next, err := wrapVaultIdentity(ctx, v.identity.binding, key, passphrase)
	if err != nil {
		return err
	}
	err = privatefile.Update(ctx, v.identity.binding.directory(v.root), vaultIdentityFilename, maxVaultIdentityBytes, func(old []byte) ([]byte, error) {
		if old == nil || sha256.Sum256(old) != v.identity.fingerprint {
			return nil, ErrConflict
		}
		return next, nil
	})
	return err
}

func (v *Vault) RetireIdentity(ctx context.Context) error {
	if v.identity == nil {
		return nil
	}
	err := privatefile.Remove(ctx, v.identity.binding.directory(v.root), vaultIdentityFilename, maxVaultIdentityBytes, func(ciphertext []byte) error {
		if sha256.Sum256(ciphertext) != v.identity.fingerprint {
			return ErrConflict
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return nil
	}
	return err
}
