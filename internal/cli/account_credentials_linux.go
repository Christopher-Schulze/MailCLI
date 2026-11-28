package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/statepaths"
)

// This limit leaves room below the Linux canonical input buffer for rejecting
// a line that the terminal has already truncated.
const maximumTerminalProviderPasswordBytes = 2048

type linuxCredentialInput struct {
	shared         int
	imap           int
	smtp           int
	unlock         int
	previousUnlock int
}

func (input linuxCredentialInput) validate() error {
	if input.shared != -1 && (input.imap != -1 || input.smtp != -1) {
		return &commandError{code: "invalid_argument", message: "use a shared provider descriptor or one descriptor per protocol"}
	}
	seen := make(map[int]bool)
	for _, descriptor := range []int{input.shared, input.imap, input.smtp, input.unlock, input.previousUnlock} {
		if descriptor == -1 {
			continue
		}
		if descriptor < 3 || seen[descriptor] {
			return &commandError{code: "invalid_argument", message: "each credential and unlock descriptor must be distinct and at least 3"}
		}
		seen[descriptor] = true
	}
	return nil
}

func openLinuxCredentialBackend(ctx context.Context, paths statepaths.Paths, profile accounts.Account, unlock int,
	interactive, confirm bool) (credentials.Store, error) {
	switch profile.CredentialBackend {
	case accounts.CredentialSecretService:
		return credentials.NewSecretService(paths), nil
	case accounts.CredentialVault:
		var keys credentials.VaultKeys
		var err error
		if settings := profile.Vault; settings != nil && settings.Mode == accounts.VaultService {
			if unlock != -1 {
				keys, err = credentials.ServiceKeysFromFD(ctx, unlock, settings.Recipient)
			} else if settings.CredentialName != "" {
				keys, err = credentials.ServiceKeysFromDirectory(ctx, settings.CredentialName, settings.Recipient)
			} else {
				err = credentials.ErrUnlockRequired
			}
		} else if interactive {
			keys, err = readInteractiveVaultKeys(ctx, confirm)
		} else {
			err = credentials.ErrUnlockRequired
		}
		if err != nil {
			return nil, err
		}
		return credentials.NewVault(paths, keys), nil
	default:
		return nil, credentials.ErrServiceUnavailable
	}
}

func sameLinuxCredentialBackend(left, right accounts.Account) bool {
	if left.CredentialBackend != right.CredentialBackend {
		return false
	}
	if left.Vault == nil || right.Vault == nil {
		return left.Vault == nil && right.Vault == nil
	}
	return *left.Vault == *right.Vault
}

func readLinuxProviderPassword(ctx context.Context, descriptor int, description string, interactive bool) (string, error) {
	if descriptor != -1 {
		return credentials.ReadPasswordFromFD(ctx, descriptor)
	}
	if !interactive {
		return "", credentials.ErrNotFound
	}
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", credentials.ErrNotFound
	}
	return readLinuxProviderPasswordFromTTY(ctx, terminal, description)
}

func readLinuxProviderPasswordFromTTY(ctx context.Context, terminal *os.File, description string) (password string, resultErr error) {
	defer func() {
		resultErr = errors.Join(resultErr, terminal.Close())
		if resultErr != nil {
			password = ""
		}
	}()
	restore, err := prepareLinuxPasswordTerminal(int(terminal.Fd()))
	if err != nil {
		return "", err
	}
	if restore == nil {
		return "", credentials.ErrNotFound
	}
	defer func() { resultErr = errors.Join(resultErr, restore()) }()
	if _, err := fmt.Fprintf(os.Stderr, "%s password: ", description); err != nil {
		return "", err
	}
	line, readErr := readProtectedLine(ctx, terminal)
	defer clear(line)
	_, writeErr := fmt.Fprintln(os.Stderr)
	if err := errors.Join(readErr, writeErr); err != nil {
		return "", err
	}
	if len(line) > maximumTerminalProviderPasswordBytes+1 || bytes.ContainsRune(line, 0) {
		return "", credentials.ErrInvalidRecord
	}
	password = strings.TrimRight(string(line), "\r\n")
	if password == "" {
		return "", credentials.ErrInvalidRecord
	}
	return password, nil
}
