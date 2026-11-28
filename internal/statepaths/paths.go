// Package statepaths resolves the Linux product's persistent XDG locations.
package statepaths

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

type Paths struct {
	Config string
	Data   string
	State  string
	Cache  string
}

func Default() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, err
	}
	return Resolve(home, os.Getenv)
}

func Resolve(home string, getenv func(string) string) (Paths, error) {
	if !filepath.IsAbs(home) || strings.ContainsRune(home, 0) || getenv == nil {
		return Paths{}, errors.New("XDG resolution requires an absolute home and environment reader")
	}
	root := func(variable, fallback string) string {
		base := getenv(variable)
		if !filepath.IsAbs(base) {
			base = filepath.Join(home, fallback)
		}
		return filepath.Join(base, "mailcli")
	}
	paths := Paths{
		Config: root("XDG_CONFIG_HOME", ".config"),
		Data:   root("XDG_DATA_HOME", ".local/share"),
		State:  root("XDG_STATE_HOME", ".local/state"),
		Cache:  root("XDG_CACHE_HOME", ".cache"),
	}
	for _, path := range []string{paths.Config, paths.Data, paths.State, paths.Cache} {
		if strings.ContainsRune(path, 0) {
			return Paths{}, errors.New("XDG state path contains a NUL byte")
		}
	}
	return paths, nil
}
