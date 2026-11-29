//go:build !linux

package statepaths

import (
	"errors"
	"strings"
)

func resolveHomeOrXDGBase(path string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", errors.New("XDG state path contains a NUL byte")
	}
	return path, nil
}
