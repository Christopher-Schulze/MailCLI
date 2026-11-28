package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

var osStdin = os.Stdin

func readPasswordLine(ctx context.Context, prompt string) (password string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd, err := sendPasswordInputDescriptor(sendSetupStdin)
	if err != nil {
		return "", err
	}
	restore, err := prepareLinuxPasswordTerminal(fd)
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

func prepareLinuxPasswordTerminal(fd int) (func() error, error) {
	if fd < 0 {
		return nil, nil
	}
	original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if errors.Is(err, unix.ENOTTY) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect password terminal settings: %w", err)
	}
	noEcho := *original
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ECHONL
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &noEcho); err != nil {
		return nil, fmt.Errorf("disable password terminal echo: %w", err)
	}
	return func() error { return unix.IoctlSetTermios(fd, unix.TCSETS, original) }, nil
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}
