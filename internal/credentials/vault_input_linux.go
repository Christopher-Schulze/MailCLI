package credentials

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"golang.org/x/sys/unix"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const maximumIdentityBytes = 4096

var ErrUnsafeUnlockSource = errors.New("vault unlock source must be a private credential file or dedicated inherited descriptor")

// VaultSlotPresent inspects ciphertext metadata without reading or unlocking it.
func VaultSlotPresent(ctx context.Context, paths statepaths.Paths, slot Slot) (_ bool, resultErr error) {
	if len(slot.endpoints) == 0 {
		return false, ErrBinding
	}
	root, err := privatefile.OpenDirectory(ctx, filepath.Join(paths.Data, "credentials"), false)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	var status unix.Stat_t
	name := slot.accountID + "-" + slot.id + ".age"
	err = unix.Fstatat(int(root.Fd()), name, &status, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status.Mode&unix.S_IFMT != unix.S_IFREG || status.Mode&0o077 != 0 ||
		status.Uid != uint32(os.Geteuid()) || status.Nlink != 1 || status.Size <= 0 {
		return false, ErrUnsafeUnlockSource
	}
	return true, nil
}

// ServiceKeysFromFD takes ownership of an explicitly supplied descriptor.
func ServiceKeysFromFD(ctx context.Context, descriptor int, recipient string) (VaultKeys, error) {
	if descriptor < 3 {
		return VaultKeys{}, ErrUnsafeUnlockSource
	}
	file := os.NewFile(uintptr(descriptor), "vault identity")
	if file == nil {
		return VaultKeys{}, ErrUnsafeUnlockSource
	}
	return loadVaultIdentity(ctx, file, recipient, true)
}

// ServiceKeysFromDirectory reads a named identity in the supervisor's
// credentials directory. The environment names the directory, never the key.
func ServiceKeysFromDirectory(ctx context.Context, name, recipient string) (VaultKeys, error) {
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
	return loadVaultIdentity(ctx, os.NewFile(uintptr(fd), "supervised vault identity"), recipient, false)
}

func privateIdentityOwner(uid uint32) bool {
	return uid == 0 || uid == uint32(os.Geteuid())
}

func loadVaultIdentity(ctx context.Context, file *os.File, recipient string, allowPipe bool) (keys VaultKeys, resultErr error) {
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
		if resultErr != nil {
			keys = VaultKeys{}
		}
	}()
	fd := int(file.Fd())
	if err := validateProtectedInput(fd, allowPipe); err != nil {
		return VaultKeys{}, err
	}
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

// ReadPasswordFromFD consumes a dedicated, protected provider-password input.
// A final LF or CRLF is accepted as a line terminator.
func ReadPasswordFromFD(ctx context.Context, descriptor int) (password string, resultErr error) {
	if descriptor < 3 {
		return "", ErrUnsafeUnlockSource
	}
	file := os.NewFile(uintptr(descriptor), "provider password")
	if file == nil {
		return "", ErrUnsafeUnlockSource
	}
	defer func() {
		resultErr = errors.Join(resultErr, file.Close())
		if resultErr != nil {
			password = ""
		}
	}()
	if err := validateProtectedInput(descriptor, true); err != nil {
		return "", err
	}
	raw, err := readProtectedDescriptor(ctx, descriptor)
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

func validateProtectedInput(fd int, allowPipe bool) error {
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return ErrUnsafeUnlockSource
	}
	var status unix.Stat_t
	if err := unix.Fstat(fd, &status); err != nil {
		return ErrUnsafeUnlockSource
	}
	switch status.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		if status.Mode&0o077 != 0 || !privateIdentityOwner(status.Uid) || status.Nlink != 1 ||
			status.Size < 1 || status.Size > maximumIdentityBytes {
			return ErrUnsafeUnlockSource
		}
	case unix.S_IFIFO:
		if !allowPipe {
			return ErrUnsafeUnlockSource
		}
	default:
		return ErrUnsafeUnlockSource
	}
	return nil
}

func readProtectedDescriptor(ctx context.Context, fd int) ([]byte, error) {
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
