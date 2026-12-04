//go:build darwin

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// The password prompt reads the terminal attributes once: ENOTTY takes the
// pipe path, EINTR is retried, and any other error stops before the prompt
// is printed or the secret is read.
func TestDarwinPasswordPromptClassifiesTerminalErrors(t *testing.T) {
	t.Run("ENOTTY reads the pipe", func(t *testing.T) {
		passwordPipe(t, "secret\n")
		calls := stubDarwinTermios(t, func(int) (*unix.Termios, error) { return nil, unix.ENOTTY })
		prompt := captureDarwinPrompt(t)
		password, err := readPasswordLine(context.Background(), "Password: ")
		if err != nil || password != "secret" || *calls != 1 || prompt() != "Password: " {
			t.Fatalf("password length %d, error %v, termios reads %d", len(password), err, *calls)
		}
	})
	t.Run("EINTR is retried on a terminal", func(t *testing.T) {
		master, slave := openEditorTestTerminal(t)
		previousStdin := sendSetupStdin
		sendSetupStdin = slave
		t.Cleanup(func() { sendSetupStdin = previousStdin })
		fd := int(slave.Fd())
		original, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
		if err != nil {
			t.Fatal(err)
		}
		interrupted := false
		calls := stubDarwinTermios(t, func(fd int) (*unix.Termios, error) {
			if !interrupted {
				interrupted = true
				return nil, unix.EINTR
			}
			return unix.IoctlGetTermios(fd, unix.TIOCGETA)
		})
		captureDarwinPrompt(t)
		if _, err := io.WriteString(master, "secret\n"); err != nil {
			t.Fatal(err)
		}
		password, err := readPasswordLine(context.Background(), "Password: ")
		if err != nil || password != "secret" || *calls != 2 {
			t.Fatalf("password length %d, error %v, termios reads %d; want the secret after one retry", len(password), err, *calls)
		}
		restored, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
		if err != nil || *restored != *original {
			t.Fatalf("terminal settings were not restored: %v", err)
		}
	})
	t.Run("other errors stop before the prompt", func(t *testing.T) {
		input := passwordPipe(t, "secret\n")
		calls := stubDarwinTermios(t, func(int) (*unix.Termios, error) { return nil, unix.EBADF })
		prompt := captureDarwinPrompt(t)
		password, err := readPasswordLine(context.Background(), "Password: ")
		if !errors.Is(err, unix.EBADF) || !strings.Contains(err.Error(), "inspect password terminal settings") || password != "" || *calls != 1 {
			t.Fatalf("password length %d, error %v, termios reads %d", len(password), err, *calls)
		}
		if written := prompt(); written != "" {
			t.Fatalf("prompt printed before the terminal check failed: %q", written)
		}
		remaining, err := io.ReadAll(input)
		if err != nil || string(remaining) != "secret\n" {
			t.Fatalf("input consumed before the terminal check failed: %q, %v", remaining, err)
		}
	})
}

func stubDarwinTermios(t *testing.T, read func(int) (*unix.Termios, error)) *int {
	t.Helper()
	calls := new(int)
	previous := readDarwinTermios
	readDarwinTermios = func(fd int) (*unix.Termios, error) {
		*calls++
		return read(fd)
	}
	t.Cleanup(func() { readDarwinTermios = previous })
	return calls
}

// passwordPipe installs a closed-writer pipe holding content as the setup
// input and returns its read end.
func passwordPipe(t *testing.T, content string) *os.File {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	previous := sendSetupStdin
	sendSetupStdin = reader
	t.Cleanup(func() {
		sendSetupStdin = previous
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	return reader
}

// captureDarwinPrompt redirects os.Stderr and returns a function that
// restores it and yields what was written.
func captureDarwinPrompt(t *testing.T) func() string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = writer
	restored := false
	finish := func() string {
		if restored {
			return ""
		}
		restored = true
		os.Stderr = previous
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
		written, err := io.ReadAll(reader)
		if err != nil {
			t.Error(err)
		}
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
		return string(written)
	}
	t.Cleanup(func() { finish() })
	return finish
}
