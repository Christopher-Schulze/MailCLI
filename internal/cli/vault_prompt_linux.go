package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"unicode/utf8"

	"mailcli/internal/credentials"
)

// Keep the passphrase limit below the Linux canonical line buffer. A line
// truncated by the terminal can then never be accepted as a passphrase.
const maximumVaultTerminalPassphraseBytes = 1024

// A new or changed passphrase must resist offline guessing; existing vaults
// keep unlocking with their current passphrase.
const minimumNewVaultPassphraseRunes = 12

func readInteractiveVaultKeys(ctx context.Context, confirm bool) (credentials.VaultKeys, error) {
	passphrase, err := readInteractiveVaultPassphrase(ctx, confirm)
	if err != nil {
		return credentials.VaultKeys{}, err
	}
	defer clear(passphrase)
	return credentials.PassphraseKeys(string(passphrase))
}

func readInteractiveVaultPassphrase(ctx context.Context, confirm bool) (passphrase []byte, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil, credentials.ErrUnlockRequired
	}
	defer func() {
		resultErr = errors.Join(resultErr, terminal.Close())
		if resultErr != nil {
			clear(passphrase)
			passphrase = nil
		}
	}()
	return readVaultPassphraseFromTerminal(ctx, terminal, os.Stderr, confirm)
}

func readVaultPassphraseFromTerminal(ctx context.Context, terminal *os.File, diagnostics io.Writer, confirm bool) (passphrase []byte, resultErr error) {
	restore, err := prepareLinuxPasswordTerminal(int(terminal.Fd()))
	if err != nil {
		return nil, err
	}
	if restore == nil {
		return nil, credentials.ErrUnlockRequired
	}
	defer func() {
		resultErr = errors.Join(resultErr, restore())
		if resultErr != nil {
			clear(passphrase)
			passphrase = nil
		}
	}()
	read := func(prompt string) ([]byte, error) {
		if _, err := fmt.Fprint(diagnostics, prompt); err != nil {
			return nil, err
		}
		line, err := readProtectedLine(ctx, terminal)
		_, writeErr := fmt.Fprintln(diagnostics)
		if err := errors.Join(err, writeErr); err != nil {
			clear(line)
			return nil, err
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		if len(line) > maximumVaultTerminalPassphraseBytes {
			clear(line)
			return nil, errors.New("terminal vault passphrase exceeds the 1024-byte limit")
		}
		return line, nil
	}
	first, err := read("Vault passphrase: ")
	if err != nil {
		return nil, err
	}
	if confirm {
		if utf8.RuneCount(first) < minimumNewVaultPassphraseRunes {
			clear(first)
			return nil, fmt.Errorf("a new vault passphrase must contain at least %d characters", minimumNewVaultPassphraseRunes)
		}
		repeated, err := read("Repeat vault passphrase: ")
		if err != nil {
			clear(first)
			return nil, err
		}
		matches := bytes.Equal(first, repeated)
		clear(repeated)
		if !matches {
			clear(first)
			return nil, errors.New("vault passphrases do not match")
		}
	}
	return first, nil
}
