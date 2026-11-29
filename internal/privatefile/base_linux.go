package privatefile

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// ResolveTrustedBase resolves aliases declared in HOME or an explicit XDG
// base. Callers append the private subtree only after resolving the base.
// Future directories are created by the ordinary pinned no-follow walk.
func ResolveTrustedBase(path string) (_ string, resultErr error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "", ErrUnsafe
	}
	current, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, unix.Close(current)) }()
	components := strings.Split(strings.TrimPrefix(filepath.Clean(path), "/"), "/")
	resolved := "/"
	privateAncestor := ""
	followed := 0
	for len(components) > 0 {
		name := components[0]
		components = components[1:]
		if name == "" || name == "." {
			continue
		}
		next, err := unix.Openat(current, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			if slices.Contains(components, "..") {
				return "", ErrUnsafe
			}
			return filepath.Join(resolved, name, strings.Join(components, "/")), nil
		}
		if err != nil {
			return "", err
		}
		var status unix.Stat_t
		if err := unix.Fstat(next, &status); err != nil {
			return "", errors.Join(err, unix.Close(next))
		}
		switch status.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if name == ".." && resolved == privateAncestor {
				privateAncestor = ""
			}
			protected, unsafe := checkPrivateAncestor(&status, privateAncestor != "")
			if unsafe != nil {
				unsafe.Path = filepath.Join(resolved, name)
				return "", errors.Join(unsafe, unix.Close(next))
			}
			closeErr := unix.Close(current)
			current = next
			if closeErr != nil {
				return "", closeErr
			}
			resolved = filepath.Join(resolved, name)
			if protected && privateAncestor == "" {
				privateAncestor = resolved
			}
		case unix.S_IFLNK:
			if followed == 40 || !trustedPathOwner(status.Uid) {
				return "", errors.Join(ErrUnsafe, unix.Close(next))
			}
			var parentFS unix.Statfs_t
			if err := unix.Fstatfs(current, &parentFS); err != nil || parentFS.Type == unix.PROC_SUPER_MAGIC {
				return "", errors.Join(ErrUnsafe, err, unix.Close(next))
			}
			target := make([]byte, unix.PathMax)
			size, err := unix.Readlinkat(next, "", target)
			if err := errors.Join(err, unix.Close(next)); err != nil {
				return "", err
			}
			if size == 0 || size == len(target) {
				return "", ErrUnsafe
			}
			followed++
			if target[0] == '/' {
				root, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if err != nil {
					return "", err
				}
				closeErr := unix.Close(current)
				current = root
				if closeErr != nil {
					return "", closeErr
				}
				resolved, privateAncestor = "/", ""
			}
			components = append(strings.Split(string(target[:size]), "/"), components...)
		default:
			return "", errors.Join(ErrUnsafe, unix.Close(next))
		}
	}
	return resolved, nil
}
