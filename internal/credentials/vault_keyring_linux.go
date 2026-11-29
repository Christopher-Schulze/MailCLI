package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

type VaultUnlockScope string

const (
	VaultUnlockSession VaultUnlockScope = "session"
	VaultUnlockUser    VaultUnlockScope = "user"

	keyPossessorPermissions = 0x3f000000
	keyOwnerPermissions     = 0x003f0000
	sharedSessionRights     = 0x003cffff
	maxKeyringRosterBytes   = 64 << 10
)

var ErrVaultKeyringUnavailable = errors.New("the requested Linux vault keyring scope is unavailable")

func InspectVaultUnlockScope(scope VaultUnlockScope) error {
	_, err := vaultKeyring(scope)
	return err
}

func vaultKeyring(scope VaultUnlockScope) (int, error) {
	switch scope {
	case VaultUnlockSession:
		current, err := unix.KeyctlGetKeyringID(unix.KEY_SPEC_SESSION_KEYRING, false)
		if err != nil {
			return 0, errors.Join(ErrVaultKeyringUnavailable, err)
		}
		fallback, err := unix.KeyctlGetKeyringID(unix.KEY_SPEC_USER_SESSION_KEYRING, false)
		if err != nil {
			return 0, errors.Join(ErrVaultKeyringUnavailable, err)
		}
		if current == fallback {
			return 0, ErrVaultKeyringUnavailable
		}
		description, err := unix.KeyctlString(unix.KEYCTL_DESCRIBE, current)
		if err != nil {
			return 0, errors.Join(ErrVaultKeyringUnavailable, err)
		}
		fields := strings.SplitN(description, ";", 5)
		if len(fields) != 5 || fields[0] != "keyring" || fields[1] != strconv.Itoa(os.Geteuid()) || fields[4] != "_ses" {
			return 0, ErrVaultKeyringUnavailable
		}
		permissions, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || permissions&sharedSessionRights != 0 {
			return 0, ErrVaultKeyringUnavailable
		}
		return current, nil
	case VaultUnlockUser:
		current, err := unix.KeyctlGetKeyringID(unix.KEY_SPEC_USER_KEYRING, false)
		if err != nil {
			return 0, errors.Join(ErrVaultKeyringUnavailable, err)
		}
		return current, nil
	default:
		return 0, ErrVaultKeyringUnavailable
	}
}

func vaultCacheDescription(scope VaultUnlockScope, ring int, root string, binding vaultIdentityBinding) string {
	material := fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s", scope, ring, root, binding.accountID, binding.id)
	return fmt.Sprintf("mailcli-vault-%x", sha256.Sum256([]byte(material)))
}

func findCachedVaultKey(ring int, description string) (int, error) {
	key, err := unix.KeyctlSearch(ring, "user", description, 0)
	if errors.Is(err, unix.ENOKEY) || errors.Is(err, unix.EKEYEXPIRED) || errors.Is(err, unix.EKEYREVOKED) {
		return 0, ErrUnlockRequired
	}
	if err != nil {
		return 0, errors.Join(ErrVaultKeyringUnavailable, err)
	}
	// KEYCTL_SEARCH walks linked keyrings, including the UID ring linked
	// into PAM sessions. Require a direct link from the selected ring.
	buffer := make([]byte, 256)
	size, err := unix.KeyctlBuffer(unix.KEYCTL_READ, ring, buffer, 0)
	if err != nil {
		return 0, errors.Join(ErrVaultKeyringUnavailable, err)
	}
	if size > len(buffer) && size <= maxKeyringRosterBytes {
		buffer = make([]byte, size)
		size, err = unix.KeyctlBuffer(unix.KEYCTL_READ, ring, buffer, 0)
	}
	if err != nil || size < 0 || size > len(buffer) || size%4 != 0 {
		return 0, errors.Join(ErrVaultKeyringUnavailable, err)
	}
	for offset := 0; offset < size; offset += 4 {
		if int(binary.NativeEndian.Uint32(buffer[offset:offset+4])) == key {
			return key, nil
		}
	}
	return 0, ErrUnlockRequired
}

// CacheUnlock links an identity to the selected ring only after applying its
// private permissions and kernel expiry in the process keyring.
func (v *Vault) CacheUnlock(ctx context.Context, scope VaultUnlockScope, ttl time.Duration) (resultErr error) {
	key, ok := v.keys.identity.(*age.X25519Identity)
	if !ok || v.identity == nil || v.identity.staged != nil || ttl < time.Second || ttl%time.Second != 0 ||
		ttl/time.Second > 1<<32-1 {
		return ErrBinding
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ring, err := vaultKeyring(scope)
	if err != nil {
		return err
	}
	stage, err := unix.KeyctlGetKeyringID(unix.KEY_SPEC_PROCESS_KEYRING, true)
	if err != nil {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	privateKey := key.String()
	payload := make([]byte, 0, sha256.Size+len(privateKey))
	payload = append(payload, v.identity.fingerprint[:]...)
	payload = append(payload, privateKey...)
	defer clear(payload)
	id, err := unix.AddKey("user", vaultCacheDescription(scope, ring, v.root, v.identity.binding), payload, stage)
	if err != nil {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	defer func() {
		_, err := unix.KeyctlInt(unix.KEYCTL_UNLINK, id, stage, 0, 0)
		if err != nil && !errors.Is(err, unix.ENOKEY) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	permissions := uint32(keyPossessorPermissions)
	if scope == VaultUnlockUser {
		permissions |= keyOwnerPermissions
	}
	if err := unix.KeyctlSetperm(id, permissions); err != nil {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	if _, err := unix.KeyctlInt(unix.KEYCTL_SET_TIMEOUT, id, int(ttl/time.Second), 0, 0); err != nil {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := unix.KeyctlInt(unix.KEYCTL_LINK, id, ring, 0, 0); err != nil {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	return nil
}

func vaultCacheBinding(paths statepaths.Paths, profile accounts.Account) (string, vaultIdentityBinding, error) {
	settings := profile.Vault
	if !mailref.ValidUUID(profile.ID) || profile.CredentialBackend != accounts.CredentialVault || settings == nil ||
		settings.Mode != accounts.VaultInteractive || !mailref.ValidUUID(settings.IdentityID) || settings.Recipient == "" {
		return "", vaultIdentityBinding{}, ErrBinding
	}
	return filepath.Join(paths.Data, "credentials"), vaultIdentityBinding{accountID: profile.ID, id: settings.IdentityID, recipient: settings.Recipient}, nil
}

func OpenCachedInteractiveVault(ctx context.Context, paths statepaths.Paths, profile accounts.Account, scope VaultUnlockScope) (*Vault, error) {
	ring, err := vaultKeyring(scope)
	if err != nil {
		return nil, err
	}
	root, binding, err := vaultCacheBinding(paths, profile)
	if err != nil {
		return nil, err
	}
	id, err := findCachedVaultKey(ring, vaultCacheDescription(scope, ring, root, binding))
	if err != nil {
		return nil, err
	}
	var payload [256]byte
	defer clear(payload[:])
	size, err := unix.KeyctlBuffer(unix.KEYCTL_READ, id, payload[:], 0)
	if errors.Is(err, unix.ENOKEY) || errors.Is(err, unix.EKEYEXPIRED) || errors.Is(err, unix.EKEYREVOKED) {
		return nil, ErrUnlockRequired
	}
	if err != nil {
		return nil, errors.Join(ErrVaultKeyringUnavailable, err)
	}
	if size <= sha256.Size || size > len(payload) {
		return nil, ErrVaultAuthentication
	}
	ciphertext, err := privatefile.Read(ctx, binding.directory(root), vaultIdentityFilename, maxVaultIdentityBytes)
	if err != nil {
		return nil, err
	}
	identity := vaultIdentity{binding: binding, fingerprint: sha256.Sum256(ciphertext)}
	if !bytes.Equal(payload[:sha256.Size], identity.fingerprint[:]) {
		return nil, ErrUnlockRequired
	}
	keys, err := RecipientKeys(string(payload[sha256.Size:size]), binding.recipient)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &Vault{root: root, keys: keys, identity: &identity}, nil
}

func LockCachedInteractiveVault(ctx context.Context, paths statepaths.Paths, profile accounts.Account, scope VaultUnlockScope) error {
	ring, err := vaultKeyring(scope)
	if err != nil {
		return err
	}
	root, binding, err := vaultCacheBinding(paths, profile)
	if err != nil {
		return err
	}
	id, err := findCachedVaultKey(ring, vaultCacheDescription(scope, ring, root, binding))
	if errors.Is(err, ErrUnlockRequired) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := unix.KeyctlInt(unix.KEYCTL_INVALIDATE, id, 0, 0, 0); err != nil &&
		!errors.Is(err, unix.ENOKEY) && !errors.Is(err, unix.EKEYEXPIRED) && !errors.Is(err, unix.EKEYREVOKED) {
		return errors.Join(ErrVaultKeyringUnavailable, err)
	}
	return nil
}
