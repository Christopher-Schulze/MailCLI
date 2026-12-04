//go:build darwin

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

var osStdin = os.Stdin

// readDarwinTermios reads the terminal attributes; tests replace it to
// inject ioctl errors.
var readDarwinTermios = func(fd int) (*unix.Termios, error) {
	return unix.IoctlGetTermios(fd, unix.TIOCGETA)
}

// readPasswordLine reads one secret line without ever echoing it. On a
// terminal it disables echo via termios and always restores the original
// settings; on a pipe it reads a plain line so scripts and tests can supply
// the secret. The prompt goes to stderr so stdout stays machine-readable.
func readPasswordLine(ctx context.Context, prompt string) (password string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd, err := sendPasswordInputDescriptor(sendSetupStdin)
	if err != nil {
		return "", err
	}
	restore, err := prepareDarwinPasswordTerminal(fd)
	if err != nil {
		return "", err
	}
	defer func() {
		if restore != nil {
			if err := restore(); err != nil {
				password = ""
				resultErr = errors.Join(resultErr, fmt.Errorf("restore password terminal settings: %w", err))
			}
		}
	}()
	if _, err := fmt.Fprint(os.Stderr, prompt); err != nil {
		return "", fmt.Errorf("write password prompt: %w", err)
	}
	password, resultErr = readSendPasswordLine(ctx, sendSetupStdin)
	if restore != nil {
		if _, err := fmt.Fprintln(os.Stderr); err != nil {
			password = ""
			resultErr = errors.Join(resultErr, fmt.Errorf("finish password prompt: %w", err))
		}
	}
	return password, resultErr
}

// prepareDarwinPasswordTerminal reads the terminal attributes once. ENOTTY
// means a pipe (nil restore, plain line read); EINTR is retried; any other
// error fails before a prompt is printed or input is read, so a secret is
// never read with echo possibly still on.
func prepareDarwinPasswordTerminal(fd int) (func() error, error) {
	if fd < 0 {
		return nil, nil
	}
	original, err := readDarwinTermios(fd)
	for errors.Is(err, unix.EINTR) {
		original, err = readDarwinTermios(fd)
	}
	if errors.Is(err, unix.ENOTTY) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect password terminal settings: %w", err)
	}
	noEcho := *original
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &noEcho); err != nil {
		return nil, fmt.Errorf("disable password terminal echo: %w", err)
	}
	return func() error { return unix.IoctlSetTermios(fd, unix.TIOCSETA, original) }, nil
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	return err == nil
}
