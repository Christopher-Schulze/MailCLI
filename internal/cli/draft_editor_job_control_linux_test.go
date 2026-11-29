package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxDraftEditorJobControl(t *testing.T) {
	for _, scenario := range []string{"resume", "cancel"} {
		t.Run(scenario, func(t *testing.T) {
			master, terminal := openEditorTestTerminal(t)
			fd := int(master.Fd())
			original, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			record := filepath.Join(t.TempDir(), "editor.pid")
			process := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLinuxDraftEditorJobControlProcess$")
			process.Env = append(os.Environ(), "MAILCLI_TEST_EDITOR_ROLE=launcher",
				"MAILCLI_TEST_EDITOR_SCENARIO="+scenario, "MAILCLI_TEST_EDITOR_PID="+record)
			process.Stdin, process.Stdout, process.Stderr = terminal, terminal, terminal
			process.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			if err := process.Start(); err != nil {
				t.Fatal(err)
			}
			finished := false
			defer func() {
				if !finished {
					if data, err := os.ReadFile(record); err == nil {
						pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
						if err == nil && pid > 0 {
							session, err := unix.Getsid(pid)
							if err == nil && session == process.Process.Pid {
								_ = signalOwnedProcessGroup(pid, syscall.SIGKILL)
							}
						}
					}
					_ = process.Process.Kill()
					_ = process.Wait()
				}
			}()
			for {
				var status unix.Siginfo
				err := unix.Waitid(unix.P_PID, process.Process.Pid, &status, unix.WSTOPPED|unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
				if err != nil && !errors.Is(err, unix.EINTR) {
					t.Fatal(err)
				}
				if status.Code == linuxChildStopped {
					break
				}
				if status.Signo != 0 {
					var diagnostics [4096]byte
					count, readErr := unix.Read(fd, diagnostics[:])
					t.Fatalf("editor launcher exited before reporting suspension: %d; terminal=%q (%v)", status.Code, diagnostics[:max(count, 0)], readErr)
				}
				select {
				case <-ctx.Done():
					t.Fatal("editor suspension never returned control to its caller")
				case <-time.After(10 * time.Millisecond):
				}
			}
			foreground, groupErr := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
			attributes, termErr := unix.IoctlGetTermios(fd, unix.TCGETS)
			if groupErr != nil || termErr != nil || foreground != process.Process.Pid || *attributes != *original {
				t.Fatalf("stopped editor retained foreground or terminal modes: group=%d errors=%v/%v", foreground, groupErr, termErr)
			}
			if scenario == "cancel" {
				if err := process.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			if err := process.Process.Signal(syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			err = process.Wait()
			finished = true
			if err != nil {
				var diagnostics [4096]byte
				count, readErr := unix.Read(fd, diagnostics[:])
				t.Fatalf("editor launcher failed: %v; terminal=%q (%v)", err, diagnostics[:max(count, 0)], readErr)
			}
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			if err := unix.Kill(pid, 0); !errors.Is(err, unix.ESRCH) {
				t.Fatalf("editor process outlived its invocation: %v", err)
			}
		})
	}
}

func TestLinuxDraftEditorJobControlProcess(t *testing.T) {
	role := os.Getenv("MAILCLI_TEST_EDITOR_ROLE")
	if role == "" {
		return
	}
	fd := int(os.Stdin.Fd())
	attributes, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || foreground != unix.Getpgrp() {
		t.Fatalf("terminal was not owned by %s: group=%d error=%v", role, foreground, err)
	}
	scenario := os.Getenv("MAILCLI_TEST_EDITOR_SCENARIO")
	if role == "editor" {
		if err := os.WriteFile(os.Getenv("MAILCLI_TEST_EDITOR_PID"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			t.Fatal(err)
		}
		attributes.Lflag &^= unix.ECHO
		if err := unix.IoctlSetTermios(fd, unix.TCSETS, attributes); err != nil {
			t.Fatal(err)
		}
		if err := stopCurrentLinuxProcess(); err != nil {
			t.Fatal(err)
		}
		if scenario == "cancel" {
			time.Sleep(12 * time.Second)
			t.Fatal("editor remained alive after cancellation")
		}
		resumed, attrErr := unix.IoctlGetTermios(fd, unix.TCGETS)
		group, groupErr := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		if attrErr != nil || groupErr != nil || *resumed != *attributes || group != unix.Getpgrp() {
			t.Fatalf("editor resumed without its foreground or modes: group=%d, errors=%v/%v", group, attrErr, groupErr)
		}
		return
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLinuxDraftEditorJobControlProcess$")
	child.Env = append(os.Environ(), "MAILCLI_TEST_EDITOR_ROLE=editor")
	err = runDraftEditor(ctx, child, draftEditorStreams{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr})
	if scenario == "cancel" {
		var failure *commandError
		if !errors.As(err, &failure) || failure.code != "editor_canceled" {
			t.Fatalf("stopped editor cancellation returned %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	after, attrErr := unix.IoctlGetTermios(fd, unix.TCGETS)
	group, groupErr := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if attrErr != nil || groupErr != nil || *after != *attributes || group != foreground {
		t.Fatalf("launcher did not restore its foreground and modes: group=%d, errors=%v/%v", group, attrErr, groupErr)
	}
}
