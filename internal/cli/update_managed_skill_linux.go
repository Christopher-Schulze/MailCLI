package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	managedSkillReceipt = "linux-update-skill"
	managedSkillPending = "linux-update-skill-pending"
	managedSkillBound   = 16384
	managedSkillStage   = ".mailcli-skill-update-"
	managedSkillRetired = "retired"
)

type managedSkillUpdate struct {
	// Linux paths can contain bytes that cannot be encoded in a JSON string.
	Target, Binary                     []byte
	Stage                              string
	OldSkill, NewSkill, OldBin, NewBin string
}

func installPortablePackage(ctx context.Context, source, target, home, version string, lock *os.File) (string, error) {
	if err := validateUpdateLock(lock); err != nil {
		return "", err
	}
	state := filepath.Dir(lock.Name())
	status, pending, err := prepareManagedSkill(ctx, state, source, target, home)
	if err != nil {
		return status, err
	}
	if pending == nil {
		return status, runPortableBinaryInstaller(ctx, source, target, version, lock)
	}
	if err = exchangeManagedSkill(*pending); err == nil {
		err = runPortableBinaryInstaller(ctx, source, target, version, lock)
	}
	recoveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	status, recoveryErr := settleManagedSkill(recoveryCtx, state, target)
	return status, errors.Join(err, recoveryErr)
}

func prepareManagedSkill(ctx context.Context, state, source, binary, home string) (
	status string, pending *managedSkillUpdate, resultErr error,
) {
	receiptName := managedSkillReceiptName(binary)
	receipt, err := privatefile.Read(ctx, state, receiptName, managedSkillBound)
	if errors.Is(err, os.ErrNotExist) {
		if _, legacyErr := privatefile.Read(ctx, state, managedSkillReceipt, managedSkillBound); !errors.Is(legacyErr, os.ErrNotExist) {
			return "preserved_unmanaged", nil, nil
		}
		_, err = os.Lstat(filepath.Join(home, ".agents", "skills", "mailcli"))
		if errors.Is(err, os.ErrNotExist) {
			return "not_installed", nil, nil
		}
		return "preserved_unmanaged", nil, nil
	}
	target, oldSkill, parseErr := parseScopedManagedSkillReceipt(receipt, binary)
	if err != nil || parseErr != nil {
		return "preserved_unmanaged", nil, nil
	}
	if oldSkill == "" {
		return "not_installed", nil, nil
	}
	directory, err := openManagedSkillParent(target)
	if err != nil {
		return "preserved_modified", nil, nil
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	if current, err := managedSkillDigest(target, ""); err != nil || current != oldSkill {
		return "preserved_modified", nil, nil
	}
	packageSkill := filepath.Join(filepath.Dir(filepath.Dir(source)), "skills", "mailcli")
	stage, err := os.MkdirTemp(directory.Name(), managedSkillStage)
	if err != nil {
		return "", nil, err
	}
	save := false
	defer func() {
		if !save {
			resultErr = errors.Join(resultErr, os.RemoveAll(stage))
		}
	}()
	candidate := filepath.Join(stage, "skill")
	if err := os.Mkdir(candidate, 0o700); err != nil {
		return "", nil, err
	}
	newSkill, err := managedSkillDigest(packageSkill, candidate)
	if err != nil {
		return "", nil, err
	}
	if newSkill == oldSkill {
		return "current", nil, nil
	}
	oldBin, err := updateFileDigest(binary, maximumExtractedPackage)
	if err != nil {
		return "", nil, err
	}
	newBin, err := updateFileDigest(source, maximumExtractedPackage)
	if err != nil {
		return "", nil, err
	}
	staged, err := os.Open(stage)
	if err != nil {
		return "", nil, err
	}
	if err := errors.Join(staged.Sync(), staged.Close(), directory.Sync()); err != nil {
		return "", nil, err
	}
	selected := managedSkillUpdate{Target: []byte(target), Stage: filepath.Base(stage), Binary: []byte(binary),
		OldSkill: oldSkill, NewSkill: newSkill, OldBin: oldBin, NewBin: newBin}
	payload, err := json.Marshal(selected)
	if err != nil {
		return "", nil, err
	}
	err = privatefile.Update(ctx, state, receiptName+"-pending", managedSkillBound, func(before []byte) ([]byte, error) {
		if before != nil {
			return nil, errors.New("an earlier managed Skill update requires recovery")
		}
		return payload, nil
	})
	var uncertain *privatefile.PublicationError
	save = err == nil || errors.As(err, &uncertain)
	if err != nil {
		return "", nil, err
	}
	return "", &selected, nil
}

func recoverPortableSkill(ctx context.Context, home, binary string) (resultErr error) {
	paths, err := statepaths.Resolve(home, os.Getenv)
	if err != nil {
		return err
	}
	found := false
	for _, name := range []string{managedSkillReceiptName(binary) + "-pending", managedSkillPending} {
		if _, err := privatefile.Read(ctx, paths.State, name, managedSkillBound); err == nil {
			found = true
			break
		} else if !errors.Is(err, os.ErrNotExist) && name != managedSkillPending {
			return err
		}
	}
	if !found {
		return nil
	}
	lock, err := acquirePortableUpdateLock(ctx, home)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Close()) }()
	_, err = settleManagedSkill(ctx, paths.State, binary)
	return err
}

func settleManagedSkill(ctx context.Context, state, binary string) (_ string, resultErr error) {
	receiptName := managedSkillReceiptName(binary)
	pendingName := receiptName + "-pending"
	payload, err := privatefile.Read(ctx, state, pendingName, managedSkillBound)
	legacy := errors.Is(err, os.ErrNotExist)
	if legacy {
		receiptName, pendingName = managedSkillReceipt, managedSkillPending
		payload, err = privatefile.Read(ctx, state, pendingName, managedSkillBound)
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		if legacy {
			return "", nil
		}
		return "", err
	}
	var pending managedSkillUpdate
	if err := json.Unmarshal(payload, &pending); err != nil {
		if legacy {
			return "", nil
		}
		return "", err
	}
	if legacy && string(pending.Binary) != binary {
		return "", nil
	}
	receipt, err := privatefile.Read(ctx, state, receiptName, managedSkillBound)
	if err != nil {
		return "", err
	}
	target, recorded, err := parseScopedManagedSkillReceipt(receipt, binary)
	if legacy {
		target, recorded, err = parseManagedSkillReceipt(receipt)
	}
	if err != nil || target != string(pending.Target) || string(pending.Binary) != binary ||
		(recorded != pending.OldSkill && recorded != pending.NewSkill) || !strings.HasPrefix(pending.Stage, managedSkillStage) ||
		filepath.Base(pending.Stage) != pending.Stage || !validChecksum(pending.OldBin) || !validChecksum(pending.NewBin) ||
		!validChecksum(pending.OldSkill) || !validChecksum(pending.NewSkill) {
		return "", errors.New("managed Skill recovery scope or evidence changed")
	}
	directory, err := openManagedSkillParent(target)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	stage := filepath.Join(directory.Name(), pending.Stage)
	activeHash, activeErr := managedSkillDigest(target, "")
	binaryHash, binaryErr := updateFileDigest(binary, maximumExtractedPackage)
	if activeErr != nil || binaryErr != nil {
		return "recovery_required", errors.Join(fmt.Errorf("managed Skill evidence is retained at %s", stage), activeErr, binaryErr)
	}
	wantedSkill, status := pending.OldSkill, "rolled_back"
	switch binaryHash {
	case pending.NewBin:
		wantedSkill, status = pending.NewSkill, "updated"
	case pending.OldBin:
	default:
		return "recovery_required", fmt.Errorf("installed binary changed during update. Recovery files are at %s", stage)
	}
	stageInfo, err := os.Lstat(stage)
	retireBackup := false
	switch {
	case errors.Is(err, os.ErrNotExist):
		if activeHash != wantedSkill || recorded != wantedSkill {
			return "recovery_required", fmt.Errorf("the previous Skill is missing from %s", stage)
		}
	case err != nil || !ownedUpdatePath(stageInfo, false):
		return "recovery_required", errors.Join(privatefile.ErrUnsafe, err)
	default:
		entries, err := os.ReadDir(stage)
		settled := activeHash == wantedSkill && recorded == wantedSkill
		if err == nil && settled && (len(entries) == 0 ||
			len(entries) == 1 && entries[0].Name() == managedSkillRetired && entries[0].IsDir()) {
			break
		}
		if err != nil || len(entries) != 1 || entries[0].Name() != "skill" || !entries[0].IsDir() {
			return "recovery_required", errors.Join(privatefile.ErrChanged, err)
		}
		backupHash, err := managedSkillDigest(filepath.Join(stage, "skill"), "")
		matches := activeHash == pending.OldSkill && backupHash == pending.NewSkill ||
			activeHash == pending.NewSkill && backupHash == pending.OldSkill
		if err != nil || !matches {
			return "recovery_required", errors.Join(fmt.Errorf("managed Skill files changed during update. Recovery files are at %s", stage), err)
		}
		if activeHash != wantedSkill {
			pending.OldSkill, pending.NewSkill = activeHash, backupHash
			if err := exchangeManagedSkill(pending); err != nil {
				return "recovery_required", err
			}
		}
		retireBackup = true
	}
	if err := directory.Sync(); err != nil {
		return "recovery_required", err
	}
	err = privatefile.Update(ctx, state, receiptName, managedSkillBound, func(before []byte) ([]byte, error) {
		if !bytes.Equal(before, receipt) {
			return nil, privatefile.ErrChanged
		}
		if legacy {
			return []byte("1\n" + target + "\n" + wantedSkill + "\n"), nil
		}
		return []byte("2\nmanaged\n" + binary + "\n" + target + "\n" + wantedSkill + "\n"), nil
	})
	if err != nil {
		return "recovery_required", err
	}
	if stageInfo != nil {
		current, err := os.Lstat(stage)
		if err != nil || !os.SameFile(stageInfo, current) {
			return "recovery_required", errors.Join(privatefile.ErrChanged, err)
		}
		if retireBackup {
			// Persist the new namespace before recursive deletion can leave a partial backup.
			staged, err := openManagedSkillParent(filepath.Join(stage, "skill"))
			if err != nil {
				return "recovery_required", err
			}
			opened, err := staged.Stat()
			if err != nil || !os.SameFile(stageInfo, opened) {
				return "recovery_required", errors.Join(privatefile.ErrChanged, err, staged.Close())
			}
			fd := int(staged.Fd())
			if err := unix.Renameat2(fd, "skill", fd, managedSkillRetired, unix.RENAME_NOREPLACE); err != nil {
				return "recovery_required", errors.Join(err, staged.Close())
			}
			if err := errors.Join(staged.Sync(), staged.Close()); err != nil {
				return "recovery_required", err
			}
		}
		if err := errors.Join(os.RemoveAll(stage), directory.Sync()); err != nil {
			return "recovery_required", err
		}
	}
	if err := privatefile.Remove(ctx, state, pendingName, managedSkillBound, func(before []byte) error {
		if !bytes.Equal(before, payload) {
			return privatefile.ErrChanged
		}
		return nil
	}); err != nil {
		return "recovery_required", err
	}
	return status, nil
}

func exchangeManagedSkill(pending managedSkillUpdate) (resultErr error) {
	target := string(pending.Target)
	directory, err := openManagedSkillParent(target)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	stagedName := filepath.Join(pending.Stage, "skill")
	stagedPath := filepath.Join(directory.Name(), stagedName)
	active, activeErr := managedSkillDigest(target, "")
	candidate, candidateErr := managedSkillDigest(stagedPath, "")
	if activeErr != nil || candidateErr != nil || active != pending.OldSkill || candidate != pending.NewSkill {
		return errors.Join(privatefile.ErrChanged, activeErr, candidateErr)
	}
	staged, err := openManagedSkillParent(stagedPath)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, staged.Close()) }()
	if err := unix.Renameat2(int(staged.Fd()), "skill", int(directory.Fd()), filepath.Base(target), unix.RENAME_EXCHANGE); err != nil {
		return err
	}
	return errors.Join(staged.Sync(), directory.Sync())
}

func managedSkillReceiptName(binary string) string {
	return fmt.Sprintf("%s-%x", managedSkillReceipt, sha256.Sum256([]byte(binary)))
}

func parseScopedManagedSkillReceipt(payload []byte, binary string) (string, string, error) {
	parts := strings.Split(string(payload), "\n")
	if len(parts) != 6 || parts[0] != "2" || parts[2] != binary || parts[5] != "" ||
		!validManagedSkillPath(parts[2]) || !validManagedSkillPath(parts[3]) {
		return "", "", errors.New("invalid scoped Linux Skill receipt")
	}
	if parts[1] == "opt_out" && parts[4] == "" ||
		parts[1] == "managed" && validChecksum(parts[4]) && strings.ToLower(parts[4]) == parts[4] {
		return parts[3], parts[4], nil
	}
	return "", "", errors.New("invalid scoped Linux Skill policy or digest")
}

func validManagedSkillPath(path string) bool {
	return filepath.IsAbs(path) && path != "/" && filepath.Clean(path) == path &&
		strings.IndexFunc(path, func(value rune) bool { return value < 32 || value == 127 }) < 0
}

func parseManagedSkillReceipt(payload []byte) (string, string, error) {
	parts := strings.Split(string(payload), "\n")
	if len(parts) != 4 || parts[0] != "1" || !filepath.IsAbs(parts[1]) || filepath.Clean(parts[1]) != parts[1] ||
		strings.ContainsAny(parts[1], "\x00\r\t") || !validChecksum(parts[2]) || parts[3] != "" {
		return "", "", errors.New("invalid managed Linux Skill receipt")
	}
	return parts[1], parts[2], nil
}

func validChecksum(value string) bool {
	if len(value) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func openManagedSkillParent(target string) (*os.File, error) {
	parent := filepath.Dir(target)
	resolved, err := privatefile.ResolveTrustedBase(parent)
	info, infoErr := os.Lstat(parent)
	if err != nil || infoErr != nil || resolved != parent || !ownedUpdatePath(info, false) {
		return nil, errors.Join(privatefile.ErrUnsafe, err, infoErr)
	}
	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	directory := os.NewFile(uintptr(fd), parent)
	actual, err := directory.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, errors.Join(privatefile.ErrChanged, err, directory.Close())
	}
	return directory, nil
}

func managedSkillDigest(directory, stage string) (string, error) {
	root, err := os.Lstat(directory)
	if err != nil || !ownedUpdatePath(root, false) {
		return "", errors.Join(privatefile.ErrUnsafe, err)
	}
	entries := make(map[string]string)
	sizes := int64(0)
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || path == directory {
			return walkErr
		}
		name := strings.TrimPrefix(path, directory+"/")
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if len(entries) >= maximumExtractedFileCount || strings.IndexFunc(name, func(value rune) bool {
			return (value < 'a' || value > 'z') && (value < 'A' || value > 'Z') &&
				(value < '0' || value > '9') && !strings.ContainsRune("_./-", value)
		}) >= 0 {
			return privatefile.ErrUnsafe
		}
		if entry.IsDir() && ownedUpdatePath(info, false) {
			entries[name] = "d  ./" + name + "\n"
			if stage != "" {
				return os.Mkdir(filepath.Join(stage, name), 0o700)
			}
			return nil
		}
		if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > (1<<20)-sizes || info.Mode().Perm()&0o022 != 0 {
			return privatefile.ErrUnsafe
		}
		sizes += info.Size()
		data, err := readBoundedSkillFile(path, info.Size())
		if err != nil {
			return err
		}
		entries[name] = fmt.Sprintf("f %x  ./%s\n", sha256.Sum256(data), name)
		if stage == "" {
			return nil
		}
		file, err := os.OpenFile(filepath.Join(stage, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = file.Write(data)
		return errors.Join(err, file.Sync(), file.Close())
	})
	if err != nil || !strings.HasPrefix(entries["SKILL.md"], "f ") {
		return "", errors.Join(errors.New("invalid Linux Skill package"), err)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	digest := sha256.New()
	for _, name := range names {
		if _, err := io.WriteString(digest, entries[name]); err != nil {
			return "", err
		}
	}
	if stage != "" {
		err := filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() {
				return err
			}
			directory, err := os.Open(path)
			if err != nil {
				return err
			}
			return errors.Join(directory.Sync(), directory.Close())
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func readBoundedSkillFile(path string, size int64) (_ []byte, resultErr error) {
	file, err := openUpdateRegularFile(path, size)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, size+1))
	if int64(len(data)) != size {
		return nil, errors.Join(privatefile.ErrChanged, err)
	}
	return data, err
}

func updateFileDigest(path string, maximum int64) (_ string, resultErr error) {
	file, err := openUpdateRegularFile(path, maximum)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	digest := sha256.New()
	count, err := io.Copy(digest, io.LimitReader(file, maximum+1))
	if err != nil || count == 0 || count > maximum {
		return "", errors.Join(privatefile.ErrUnsafe, err)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func openUpdateRegularFile(path string, maximum int64) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	var status unix.Stat_t
	if err := unix.Fstat(fd, &status); err != nil || status.Mode&unix.S_IFMT != unix.S_IFREG ||
		status.Uid != uint32(os.Geteuid()) || status.Nlink != 1 || status.Mode&0o022 != 0 || status.Size > maximum {
		return nil, errors.Join(privatefile.ErrUnsafe, err, file.Close())
	}
	return file, nil
}
