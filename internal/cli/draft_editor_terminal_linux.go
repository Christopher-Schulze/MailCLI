package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const linuxChildStopped = 5 // CLD_STOPPED in Linux siginfo.

func waitDraftEditor(ctx context.Context, process *exec.Cmd, restore func() error) error {
	if restore == nil {
		return process.Wait()
	}
	pid := process.Process.Pid
	for {
		var status unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &status, unix.WEXITED|unix.WSTOPPED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return reapFailedEditor(process, err)
		}
		if status.Code != linuxChildStopped {
			// The Go process owns the final reap and its descriptor cleanup.
			return process.Wait()
		}
		status = unix.Siginfo{}
		if err := unix.Waitid(unix.P_PID, pid, &status, unix.WSTOPPED|unix.WNOHANG, nil); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return reapFailedEditor(process, err)
		}
		if status.Signo == 0 {
			continue
		}
		if err := resumeStoppedDraftEditor(ctx, process.SysProcAttr.Ctty, pid, restore); err != nil {
			return reapFailedEditor(process, err)
		}
	}
}

func resumeStoppedDraftEditor(ctx context.Context, fd, pid int, restore func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	attributes, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return fmt.Errorf("read stopped editor terminal settings: %w", err)
	}
	if err := restore(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := stopCurrentLinuxProcess(); err != nil {
		return fmt.Errorf("suspend the foreground editor invocation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || foreground != unix.Getpgrp() {
		return fmt.Errorf("resume the editor invocation in the foreground: %v", err)
	}
	if err := restoreLinuxEditorTerminal(fd, pid, attributes); err != nil {
		return err
	}
	return signalOwnedProcessGroup(pid, syscall.SIGCONT)
}

func stopCurrentLinuxProcess() error {
	// Deliver SIGSTOP to the calling thread before returning to user space.
	// A process-directed signal can stop a different Go thread first.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return unix.Tgkill(os.Getpid(), unix.Gettid(), unix.SIGSTOP)
}

func reapFailedEditor(process *exec.Cmd, cause error) error {
	stopErr := signalOwnedProcessGroup(process.Process.Pid, syscall.SIGKILL)
	if errors.Is(stopErr, os.ErrProcessDone) {
		stopErr = nil
	}
	return errors.Join(cause, stopErr, process.Wait())
}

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
	return func() error {
		foreground, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
		if err != nil {
			return fmt.Errorf("inspect terminal foreground group during editor restoration: %w", err)
		}
		if foreground != 0 && foreground != group && (process.Process == nil || foreground != process.Process.Pid) {
			if process.Process != nil {
				return nil
			}
			// The child can take foreground ownership before exec fails.
			// Start leaves Process unset after reaping that child.
			active, err := ownedProcessGroupExists(foreground)
			if active || err != nil {
				return err
			}
		}
		return restoreLinuxEditorTerminal(fd, group, attributes)
	}, nil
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
