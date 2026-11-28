package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

func acquirePortableUpdateLock(ctx context.Context, home string) (*os.File, error) {
	paths, err := statepaths.Resolve(home, os.Getenv)
	if err != nil {
		return nil, contextualUpdateFailure("update_lock_failed", "resolve private Linux update state", err)
	}
	directory, err := privatefile.OpenDirectory(ctx, paths.State, true)
	if err != nil {
		return nil, contextualUpdateFailure("update_lock_failed", "open private Linux update state", err)
	}
	if err := directory.Close(); err != nil {
		return nil, contextualUpdateFailure("update_lock_failed", "close private Linux update state", err)
	}
	return acquireUpdateLockAt(ctx, paths.State)
}

func runPortableBinaryInstaller(ctx context.Context, source, target, _ string, lock *os.File) (resultErr error) {
	if err := validateUpdateLock(lock); err != nil {
		return err
	}
	if !filepath.IsAbs(source) || !filepath.IsAbs(target) {
		return errors.New("the Linux package and installation paths must be absolute")
	}
	parent, targetName := filepath.Dir(target), filepath.Base(target)
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil || resolved != parent {
		return errors.Join(errors.New("the Linux installation directory must be a stable, local path without symbolic links"), err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	directoryInfo, err := directory.Stat()
	if err != nil || !ownedUpdatePath(directoryInfo, false) {
		return errors.Join(errors.New("the Linux installation directory is writable by other users or has a different owner"), err)
	}
	original, err := root.Lstat(targetName)
	if err != nil || !ownedUpdatePath(original, true) {
		return errors.Join(errors.New("the existing Linux binary is not an owned executable regular file"), err)
	}
	stagePath, err := os.MkdirTemp(parent, ".mailcli-update-")
	if err != nil {
		return err
	}
	stage := filepath.Base(stagePath)
	retain := false
	defer func() {
		if !retain {
			resultErr = errors.Join(resultErr, root.RemoveAll(stage))
		}
	}()
	stagedBinary := filepath.Join(stage, "mailcli")
	if err := stagePortableBinary(root, source, stagedBinary, original.Mode().Perm()); err != nil {
		return err
	}
	expected, err := readInstalledBinaryVersion(ctx, source)
	if err != nil {
		return err
	}
	if err := verifyBinaryVersion(ctx, filepath.Join(parent, stagedBinary), expected); err != nil {
		return err
	}
	backup := filepath.Join(stage, "previous")
	if err := stagePortableBinary(root, target, backup, original.Mode().Perm()); err != nil {
		return err
	}
	currentDirectory, directoryErr := os.Lstat(parent)
	current, fileErr := root.Lstat(targetName)
	if directoryErr != nil || fileErr != nil || !os.SameFile(directoryInfo, currentDirectory) || !os.SameFile(original, current) {
		return errors.Join(errors.New("the Linux installation changed while staging the update"), directoryErr, fileErr)
	}
	stageDirectory, err := root.Open(stage)
	if err != nil {
		return err
	}
	if err := errors.Join(stageDirectory.Sync(), stageDirectory.Close(), directory.Sync(), ctx.Err()); err != nil {
		return err
	}
	if err := validateUpdateLock(lock); err != nil {
		return err
	}
	if err := root.Rename(stagedBinary, targetName); err != nil {
		return err
	}
	if err := errors.Join(directory.Sync(), verifyBinaryVersion(ctx, target, expected)); err != nil {
		if rollbackErr := root.Rename(backup, targetName); rollbackErr != nil {
			retain = true
			return errors.Join(err, fmt.Errorf("rollback could not replace the binary; previous bytes retained at %s: %w",
				filepath.Join(parent, backup), rollbackErr))
		}
		return errors.Join(err, directory.Sync())
	}
	return nil
}

func ownedUpdatePath(info os.FileInfo, executable bool) bool {
	if info == nil || info.Mode().Perm()&0o022 != 0 {
		return false
	}
	metadata, ok := info.Sys().(*syscall.Stat_t)
	if !ok || metadata.Uid != uint32(os.Geteuid()) {
		return false
	}
	if executable {
		return info.Mode().IsRegular() && info.Mode().Perm()&0o100 != 0 && metadata.Nlink == 1
	}
	return info.IsDir()
}

func stagePortableBinary(root *os.Root, source, staged string, mode os.FileMode) (resultErr error) {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, input.Close()) }()
	info, err := input.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maximumExtractedPackage {
		return errors.Join(errors.New("the staged Linux release binary exceeds its file bounds"), err)
	}
	output, err := root.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, output.Close()) }()
	if _, err := io.CopyN(output, input, info.Size()); err != nil {
		return err
	}
	return errors.Join(output.Chmod(mode), output.Sync())
}
