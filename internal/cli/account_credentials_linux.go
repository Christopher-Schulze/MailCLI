package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

type linuxCredentialInputsKey struct{}

// WithLinuxCredentialScope owns protected inputs and reusable OAuth access for the invocation.
func WithLinuxCredentialScope(ctx context.Context) (context.Context, func() error) {
	ctx, clearOAuth := credentials.WithOAuthAccessCache(ctx)
	inputs := &credentials.InheritedInputs{}
	return context.WithValue(ctx, linuxCredentialInputsKey{}, inputs), func() error {
		clearOAuth()
		return inputs.Close()
	}
}

// linuxServiceVaultAccount reports whether a profile's credentials live in a
// service vault, the only backend an --unlock-fd identity can open.
func linuxServiceVaultAccount(profile accounts.Account) bool {
	return profile.CredentialBackend == accounts.CredentialVault && profile.Vault != nil &&
		profile.Vault.Mode == accounts.VaultService
}

func captureLinuxCredentialInputs(ctx context.Context, descriptors ...int) error {
	for _, fd := range descriptors {
		if fd != -1 {
			if err := ctx.Err(); err != nil {
				return err
			}
			inputs, ok := ctx.Value(linuxCredentialInputsKey{}).(*credentials.InheritedInputs)
			if !ok {
				return credentials.ErrUnsafeUnlockSource
			}
			return inputs.Capture(descriptors...)
		}
	}
	return nil
}

func (input linuxCredentialInput) capture(ctx context.Context) error {
	return captureLinuxCredentialInputs(ctx, input.shared, input.imap, input.smtp, input.unlock, input.previousUnlock)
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

// closeLinuxCredentialBackend ends the shared read connection a Secret Service
// backend keeps between its reads; a vault backend holds no connection. Every
// caller of openLinuxCredentialBackend closes the backend once done with it.
func closeLinuxCredentialBackend(backend credentials.Store) error {
	if closer, ok := backend.(io.Closer); ok {
		return closer.Close()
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
				inputs, ok := ctx.Value(linuxCredentialInputsKey{}).(*credentials.InheritedInputs)
				if !ok {
					return nil, credentials.ErrUnsafeUnlockSource
				}
				keys, err = inputs.ServiceKeys(ctx, unlock, settings.Recipient)
			} else if settings.CredentialName != "" {
				keys, err = credentials.ServiceKeysFromDirectory(ctx, settings.CredentialName, settings.Recipient)
			} else {
				err = credentials.ErrUnlockRequired
			}
		} else if profile.Vault != nil && profile.Vault.IdentityID != "" {
			scope := credentials.VaultUnlockScope(os.Getenv("MAILCLI_VAULT_SCOPE"))
			if scope == "" {
				scope = credentials.VaultUnlockSession
			}
			if scope != credentials.VaultUnlockSession && scope != credentials.VaultUnlockUser {
				return nil, &commandError{code: "invalid_argument", message: "MAILCLI_VAULT_SCOPE must be session or user"}
			}
			vault, err := credentials.OpenCachedInteractiveVault(ctx, paths, profile, scope)
			if err == nil {
				return vault, nil
			}
			if !errors.Is(err, credentials.ErrUnlockRequired) && !errors.Is(err, credentials.ErrVaultKeyringUnavailable) {
				return nil, err
			}
			if !interactive {
				return nil, credentials.ErrUnlockRequired
			}
			return openLinuxInteractiveVaultFromPrompt(ctx, paths, profile)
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

func openLinuxInteractiveVaultFromPrompt(ctx context.Context, paths statepaths.Paths, profile accounts.Account) (*credentials.Vault, error) {
	passphrase, err := readInteractiveVaultPassphrase(ctx, false)
	if err != nil {
		return nil, err
	}
	defer clear(passphrase)
	return credentials.OpenInteractiveVault(ctx, paths, profile, passphrase)
}

func prepareLinuxCredentialBackend(ctx context.Context, paths statepaths.Paths, profile *accounts.Account, unlock int,
	interactive, initialize bool) (credentials.Store, error) {
	if !initialize || !usesLinuxPassphraseVault(*profile) {
		return openLinuxCredentialBackend(ctx, paths, *profile, unlock, interactive, initialize)
	}
	if !interactive {
		return nil, credentials.ErrUnlockRequired
	}
	passphrase, err := readInteractiveVaultPassphrase(ctx, true)
	if err != nil {
		return nil, err
	}
	defer clear(passphrase)
	backend, settings, err := credentials.PrepareInteractiveVault(ctx, paths, profile.ID, passphrase)
	if err != nil {
		return nil, err
	}
	profile.Vault = &settings
	return backend, nil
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
		inputs, ok := ctx.Value(linuxCredentialInputsKey{}).(*credentials.InheritedInputs)
		if !ok {
			return "", credentials.ErrUnsafeUnlockSource
		}
		return inputs.ReadPassword(ctx, descriptor)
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
