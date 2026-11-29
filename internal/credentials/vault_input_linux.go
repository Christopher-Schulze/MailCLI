package credentials

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	maximumIdentityBytes  = 4096
	protectedInputTimeout = 15 * time.Second
)

var ErrUnsafeUnlockSource = errors.New("vault unlock source must be a private credential file or dedicated inherited descriptor")

// VaultSlotPresent inspects ciphertext metadata without reading or unlocking it.
func VaultSlotPresent(ctx context.Context, paths statepaths.Paths, slot Slot) (bool, error) {
	if len(slot.endpoints) == 0 {
		return false, ErrBinding
	}
	return vaultFilePresent(ctx, slot.vaultDirectory(filepath.Join(paths.Data, "credentials")), slot.vaultFilename())
}

func VaultIdentityPresent(ctx context.Context, paths statepaths.Paths, profile accounts.Account) (bool, error) {
	if profile.Vault == nil || !mailref.ValidUUID(profile.Vault.IdentityID) || !mailref.ValidUUID(profile.ID) {
		return false, ErrBinding
	}
	binding := vaultIdentityBinding{accountID: profile.ID, id: profile.Vault.IdentityID}
	return vaultFilePresent(ctx, binding.directory(filepath.Join(paths.Data, "credentials")), vaultIdentityFilename)
}

func vaultFilePresent(ctx context.Context, path, name string) (_ bool, resultErr error) {
	root, err := privatefile.OpenDirectory(ctx, path, false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	var status unix.Stat_t
	err = unix.Fstatat(int(root.Fd()), name, &status, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status.Mode&unix.S_IFMT != unix.S_IFREG || status.Mode&0o7777 != 0o600 ||
		status.Uid != uint32(os.Geteuid()) || status.Nlink != 1 || status.Size <= 0 {
		return false, ErrUnsafeUnlockSource
	}
	return true, nil
}

// InheritedInputs owns the protected duplicates for one invocation.
type InheritedInputs struct {
	files map[int]int
}

// Capture validates the explicitly supplied inputs before opening any duplicates.
// The caller uses -1 for an omitted input. Capture runs before application I/O.
func (inputs *InheritedInputs) Capture(descriptors ...int) (resultErr error) {
	if len(inputs.files) != 0 {
		return ErrUnsafeUnlockSource
	}
	var validated []int
	for _, descriptor := range descriptors {
		if descriptor == -1 {
			continue
		}
		if descriptor < 3 || descriptor > math.MaxInt32 || slices.Contains(validated, descriptor) {
			return ErrUnsafeUnlockSource
		}
		flags, err := unix.FcntlInt(uintptr(descriptor), unix.F_GETFD, 0)
		if err != nil || flags&unix.FD_CLOEXEC != 0 {
			return ErrUnsafeUnlockSource
		}
		if err := validateProtectedInput(descriptor, true); err != nil {
			return err
		}
		validated = append(validated, descriptor)
	}
	if len(validated) == 0 {
		return nil
	}
	inputs.files = make(map[int]int, len(validated))
	marked := 0
	defer func() {
		if resultErr != nil {
			for _, descriptor := range validated[:marked] {
				_, err := unix.FcntlInt(uintptr(descriptor), unix.F_SETFD, 0)
				resultErr = errors.Join(resultErr, err)
			}
			resultErr = errors.Join(resultErr, inputs.Close())
		}
	}()
	for _, descriptor := range validated {
		duplicate, err := unix.FcntlInt(uintptr(descriptor), unix.F_DUPFD_CLOEXEC, 3)
		if err != nil {
			return errors.Join(ErrUnsafeUnlockSource, err)
		}
		inputs.files[descriptor] = duplicate
	}
	for _, descriptor := range validated {
		if _, err := unix.FcntlInt(uintptr(descriptor), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			return errors.Join(ErrUnsafeUnlockSource, err)
		}
		marked++
	}
	return nil
}

func (inputs *InheritedInputs) Close() error {
	var result error
	for _, fd := range inputs.files {
		result = errors.Join(result, unix.Close(fd))
	}
	inputs.files = nil
	return result
}

func (inputs *InheritedInputs) ServiceKeys(ctx context.Context, descriptor int, recipient string) (VaultKeys, error) {
	fd, ok := inputs.files[descriptor]
	if !ok {
		return VaultKeys{}, ErrUnsafeUnlockSource
	}
	return readVaultIdentity(ctx, fd, recipient)
}

// ServiceKeysFromDirectory reads a named identity in the supervisor's
// credentials directory. The environment names the directory, never the key.
func ServiceKeysFromDirectory(ctx context.Context, name, recipient string) (keys VaultKeys, resultErr error) {
	directory := os.Getenv("CREDENTIALS_DIRECTORY")
	if directory == "" {
		return VaultKeys{}, ErrUnlockRequired
	}
	if !filepath.IsAbs(directory) || name == "" || len(name) > 128 ||
		name == "." || name == ".." || filepath.Base(name) != name || strings.ContainsRune(name, 0) {
		return VaultKeys{}, ErrUnsafeUnlockSource
	}
	root, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return VaultKeys{}, ErrUnsafeUnlockSource
	}
	var status unix.Stat_t
	if err := unix.Fstat(root, &status); err != nil || status.Mode&0o077 != 0 || !privateIdentityOwner(status.Uid) {
		return VaultKeys{}, errors.Join(ErrUnsafeUnlockSource, unix.Close(root))
	}
	fd, err := unix.Openat(root, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	closeErr := unix.Close(root)
	if err != nil {
		return VaultKeys{}, errors.Join(ErrUnsafeUnlockSource, closeErr)
	}
	if closeErr != nil {
		return VaultKeys{}, errors.Join(ErrUnsafeUnlockSource, closeErr, unix.Close(fd))
	}
	defer func() {
		if err := unix.Close(fd); err != nil {
			keys = VaultKeys{}
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if err := validateProtectedInput(fd, false); err != nil {
		return VaultKeys{}, err
	}
	return readVaultIdentity(ctx, fd, recipient)
}

func privateIdentityOwner(uid uint32) bool {
	return uid == 0 || uid == uint32(os.Geteuid())
}

func readVaultIdentity(ctx context.Context, fd int, recipient string) (VaultKeys, error) {
	raw, err := readProtectedDescriptor(ctx, fd)
	if err != nil {
		return VaultKeys{}, err
	}
	defer clear(raw)
	identities, err := age.ParseIdentities(bytes.NewReader(raw))
	if err != nil || len(identities) != 1 {
		return VaultKeys{}, ErrVaultAuthentication
	}
	identity, ok := identities[0].(*age.X25519Identity)
	if !ok {
		return VaultKeys{}, ErrVaultAuthentication
	}
	return recipientKeys(identity, recipient)
}

// ReadPassword reads one bounded password with an optional final LF or CRLF.
func (inputs *InheritedInputs) ReadPassword(ctx context.Context, descriptor int) (string, error) {
	fd, ok := inputs.files[descriptor]
	if !ok {
		return "", ErrUnsafeUnlockSource
	}
	raw, err := readProtectedDescriptor(ctx, fd)
	if err != nil {
		return "", err
	}
	defer clear(raw)
	if line, found := bytes.CutSuffix(raw, []byte("\n")); found {
		raw = bytes.TrimSuffix(line, []byte("\r"))
	}
	if len(raw) == 0 || len(raw) > maxPasswordBytes || bytes.ContainsAny(raw, "\x00\r\n") {
		return "", ErrInvalidRecord
	}
	return string(raw), nil
}

func validateProtectedInput(fd int, inherited bool) error {
	mode, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	access := mode & unix.O_ACCMODE
	if err != nil || mode&unix.O_PATH != 0 || (access != unix.O_RDONLY && access != unix.O_RDWR) {
		return ErrUnsafeUnlockSource
	}
	var status unix.Stat_t
	if err := unix.Fstat(fd, &status); err != nil {
		return ErrUnsafeUnlockSource
	}
	switch status.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		if status.Mode&0o077 != 0 || !privateIdentityOwner(status.Uid) ||
			status.Size < 1 || status.Size > maximumIdentityBytes {
			return ErrUnsafeUnlockSource
		}
		if status.Nlink != 1 {
			if !inherited || status.Nlink != 0 {
				return ErrUnsafeUnlockSource
			}
			const immutable = unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK
			seals, err := unix.FcntlInt(uintptr(fd), unix.F_GET_SEALS, 0)
			if err != nil || seals&immutable != immutable {
				return ErrUnsafeUnlockSource
			}
		}
	case unix.S_IFIFO:
		if !inherited || access != unix.O_RDONLY {
			return ErrUnsafeUnlockSource
		}
	default:
		return ErrUnsafeUnlockSource
	}
	return nil
}

func readProtectedDescriptor(ctx context.Context, fd int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, protectedInputTimeout)
	defer cancel()
	result := make([]byte, maximumIdentityBytes+1)
	success := false
	defer func() {
		if !success {
			clear(result)
		}
	}()
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLHUP}}
	for offset := 0; offset < len(result); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ready, err := unix.Poll(poll, 50)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || poll[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return nil, ErrUnsafeUnlockSource
		}
		if ready == 0 {
			continue
		}
		n, err := unix.Read(fd, result[offset:])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return nil, ErrUnsafeUnlockSource
		}
		if n == 0 {
			if offset == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			success = true
			return result[:offset], nil
		}
		offset += n
	}
	return nil, ErrUnsafeUnlockSource
}
