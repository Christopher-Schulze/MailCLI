package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

func prepareDraftEditorTerminal(process *exec.Cmd) (func() error, error) {
	input, ok := process.Stdin.(*os.File)
	if !ok || input == nil {
		return nil, nil
	}
	fd := int(input.Fd())
	attributes, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.ENODEV) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect editor input terminal: %w", err)
	}
	group, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || group != syscall.Getpgrp() {
		return nil, fmt.Errorf("editor input must belong to the foreground controlling terminal (group %d): %v", group, err)
	}
	output, ok := process.Stdout.(*os.File)
	if !ok || output == nil {
		return nil, errors.New("interactive editor requires terminal output; with --json attach stderr to the controlling terminal")
	}
	outputGroup, err := unix.IoctlGetInt(int(output.Fd()), unix.TIOCGPGRP)
	if err != nil || outputGroup != group {
		return nil, errors.New("editor output must use the same controlling terminal as stdin; with --json use stderr")
	}
	process.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}
	return func() error { return restoreLinuxEditorTerminal(fd, group, attributes) }, nil
}

func restoreLinuxEditorTerminal(fd, group int, attributes *unix.Termios) (resultErr error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var blocked, original unix.Sigset_t
	signal := uint(unix.SIGTTOU - 1)
	blocked.Val[signal/64] |= uint64(1) << (signal % 64)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &blocked, &original); err != nil {
		return fmt.Errorf("block editor terminal signal: %w", err)
	}
	defer func() {
		if err := unix.PthreadSigmask(unix.SIG_SETMASK, &original, nil); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("restore editor signal mask: %w", err))
		}
	}()
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, group); err != nil {
		resultErr = fmt.Errorf("restore editor foreground group: %w", err)
	}
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, attributes); err != nil {
		resultErr = errors.Join(resultErr, fmt.Errorf("restore editor terminal: %w", err))
	}
	return resultErr
}
