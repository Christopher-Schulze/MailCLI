//go:build linux

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxProtectedPasswordInput(t *testing.T) {
	for _, test := range []struct {
		name     string
		input    string
		canceled bool
		want     string
		wantCode string
	}{
		{name: "line", input: "app password\r\nnext line", want: "app password"},
		{name: "canceled", input: "secret\n", canceled: true},
		{name: "bounded", input: strings.Repeat("x", maximumSendPasswordInputBytes+1), wantCode: "invalid_argument"},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := sendSetupStdin
			sendSetupStdin = strings.NewReader(test.input)
			t.Cleanup(func() { sendSetupStdin = previous })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.canceled {
				cancel()
			}
			password, err := readPasswordLine(ctx, "Password: ")
			switch {
			case test.canceled:
				if !errors.Is(err, context.Canceled) || password != "" {
					t.Fatalf("canceled input returned password length=%d error=%v", len(password), err)
				}
			case test.wantCode != "":
				var failure *commandError
				if !errors.As(err, &failure) || failure.code != test.wantCode || password != "" {
					t.Fatalf("bounded input returned password length=%d error=%v", len(password), err)
				}
			default:
				if err != nil || password != test.want {
					t.Fatalf("input returned password length=%d error=%v", len(password), err)
				}
			}
		})
	}
}

const editorTestGetTermios = unix.TCGETS

func openEditorTestTerminal(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := master.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	fd := int(master.Fd())
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := slave.Close(); err != nil {
			t.Error(err)
		}
	})
	return master, slave
}

func TestLinuxPasswordRestoresTerminal(t *testing.T) {
	for _, test := range []struct {
		name     string
		canceled bool
	}{
		{name: "successful input"},
		{name: "cancellation", canceled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, slave := openEditorTestTerminal(t)
			fd := int(slave.Fd())
			original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			previous := sendSetupStdin
			sendSetupStdin = slave
			t.Cleanup(func() { sendSetupStdin = previous })
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			type outcome struct {
				password string
				err      error
			}
			done := make(chan outcome, 1)
			go func() {
				password, err := readPasswordLine(ctx, "Password: ")
				done <- outcome{password: password, err: err}
			}()
			for {
				current, err := unix.IoctlGetTermios(fd, unix.TCGETS)
				if err != nil {
					cancel()
					<-done
					t.Fatal(err)
				}
				if current.Lflag&unix.ECHO == 0 {
					break
				}
				select {
				case result := <-done:
					t.Fatalf("prompt did not disable echo: %v", result.err)
				case <-time.After(time.Millisecond):
				}
			}
			if test.canceled {
				cancel()
			} else if _, err := io.WriteString(master, "secret\n"); err != nil {
				cancel()
				<-done
				t.Fatal(err)
			}
			result := <-done
			if test.canceled {
				if !errors.Is(result.err, context.Canceled) || result.password != "" {
					t.Fatalf("canceled terminal input returned password length=%d error=%v", len(result.password), result.err)
				}
			} else if result.err != nil || result.password != "secret" {
				t.Fatalf("terminal input returned password length=%d error=%v", len(result.password), result.err)
			}
			restored, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil || *restored != *original {
				t.Fatalf("terminal attributes changed: error=%v", err)
			}
		})
	}
}

func TestLinuxEditorRestorePreservesSignalMaskOnFailure(t *testing.T) {
	_, slave := openEditorTestTerminal(t)
	fd := int(slave.Fd())
	original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var before, after unix.Sigset_t
	if err := unix.PthreadSigmask(unix.SIG_SETMASK, nil, &before); err != nil {
		t.Fatal(err)
	}
	if err := restoreLinuxEditorTerminal(fd, unix.Getpgrp(), original); err == nil {
		t.Fatal("unowned terminal unexpectedly accepted a foreground group")
	}
	if err := unix.PthreadSigmask(unix.SIG_SETMASK, nil, &after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("editor restoration changed the calling thread signal mask")
	}
	process := &exec.Cmd{Stdin: slave, Stdout: slave}
	if _, err := prepareDraftEditorTerminal(process); err == nil {
		t.Fatal("unowned terminal unexpectedly accepted an interactive editor")
	}
}
