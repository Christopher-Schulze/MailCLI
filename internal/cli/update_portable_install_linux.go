package cli

import (
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

func configurePlatformUpdateEnvironment(environment *updateEnvironment) {
	architecture := environment.architecture
	environment.verifyManifest = verifyLinuxReleaseManifest
	environment.verifyPackage = func(ctx context.Context, binaryPath, expectedVersion string) error {
		if err := verifyStaticLinuxELF(binaryPath, architecture); err != nil {
			return err
		}
		return verifyBinaryVersion(ctx, binaryPath, expectedVersion)
	}
	environment.installLinuxPackage = installPortablePackage
	environment.recoverLinuxSkill = recoverPortableSkill
	environment.acquireInstallLock = acquirePortableUpdateLock
	environment.validateInstallPath = validatePortableUpdatePath
}

func verifyLinuxReleaseManifest(checksums []byte, releaseVersion, archiveName string) error {
	if len(checksums) == 0 || len(checksums) > maximumChecksumFile {
		return updateFailure("update_checksum_invalid", "signed release manifest exceeds its bounds")
	}
	prefix := "mailcli_" + releaseVersion + "_"
	seen := make(map[string]struct{})
	for line := range strings.Lines(string(checksums)) {
		line = strings.TrimSuffix(line, "\n")
		fields := strings.FieldsFunc(line, func(value rune) bool { return value == ' ' || value == '\t' })
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			return updateFailure("update_checksum_invalid", "invalid entry in signed release manifest")
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return updateFailure("update_checksum_invalid", "invalid digest in signed release manifest")
		}
		asset := strings.TrimPrefix(fields[1], "*")
		suffix, valid := strings.CutPrefix(asset, prefix)
		if !valid || len(asset) > 255 || suffix == "" || strings.ContainsAny(suffix[:1], "._-") ||
			strings.IndexFunc(suffix, func(value rune) bool {
				return !(value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
					value >= '0' && value <= '9' || value == '-' || value == '_' || value == '.')
			}) >= 0 || len(seen) >= 256 {
			return updateFailure("update_checksum_invalid", "unexpected artifact in signed release manifest")
		}
		if _, duplicate := seen[asset]; duplicate {
			return updateFailure("update_checksum_invalid", "duplicate artifact in signed release manifest")
		}
		seen[asset] = struct{}{}
	}
	if _, found := seen[archiveName]; !found {
		return updateFailure("update_checksum_invalid", "signed release manifest is missing the selected Linux archive")
	}
	return nil
}

func verifyStaticLinuxELF(binaryPath, architecture string) (resultErr error) {
	var expected elf.Machine
	switch architecture {
	case "amd64":
		expected = elf.EM_X86_64
	case "arm64":
		expected = elf.EM_AARCH64
	default:
		return fmt.Errorf("unsupported Linux release architecture %q", architecture)
	}
	file, err := elf.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("open Linux ELF: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	if file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB || file.Machine != expected || file.Type != elf.ET_EXEC || file.Entry == 0 {
		return fmt.Errorf("release binary does not match the expected static Linux %s ELF", architecture)
	}
	for _, segment := range file.Progs {
		if segment.Type == elf.PT_INTERP || segment.Type == elf.PT_DYNAMIC {
			return fmt.Errorf("release ELF requires a dynamic loader or dynamic libraries")
		}
	}
	return nil
}

func validatePortableUpdatePath(binaryPath string) error {
	parent := filepath.Dir(binaryPath)
	resolved, pathErr := privatefile.ResolveTrustedBase(parent)
	parentInfo, parentErr := os.Lstat(parent)
	if pathErr != nil || parentErr != nil || resolved != parent || !ownedUpdatePath(parentInfo, false) {
		return updateFailure("update_install_failed", "the Linux installation directory must be a stable, owner-controlled path")
	}
	info, err := os.Lstat(binaryPath)
	if err != nil || !ownedUpdatePath(info, true) {
		return updateFailure("update_install_failed", "the existing Linux binary is not an owned executable regular file")
	}
	return nil
}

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

func runPortableBinaryInstaller(ctx context.Context, source, target, expectedVersion string, lock *os.File) (resultErr error) {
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
	if err := verifyBinaryVersion(ctx, filepath.Join(parent, stagedBinary), expectedVersion); err != nil {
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
	activationErr := directory.Sync()
	if activationErr == nil {
		activationErr = verifyBinaryVersion(ctx, target, expectedVersion)
	}
	if activationErr != nil {
		if rollbackErr := root.Rename(backup, targetName); rollbackErr != nil {
			retain = true
			return errors.Join(activationErr, fmt.Errorf("rollback could not replace the binary; previous bytes retained at %s: %w",
				filepath.Join(parent, backup), rollbackErr))
		}
		return errors.Join(activationErr, directory.Sync())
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
