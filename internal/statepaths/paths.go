// Package statepaths resolves the Linux product's persistent XDG locations.
package statepaths

import (
	"errors"
	"fmt"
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

// Default resolves the paths from the process environment. HOME is needed
// only for an XDG variable that is unset or relative.
func Default() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	return Resolve(home, os.Getenv)
}

// Resolve uses home only as the fallback base for an XDG variable that is
// unset or relative; an empty home means HOME is unavailable.
func Resolve(home string, getenv func(string) string) (Paths, error) {
	if strings.ContainsRune(home, 0) || getenv == nil {
		return Paths{}, errors.New("XDG resolution requires a valid home and environment reader")
	}
	var paths Paths
	var canonicalHome string
	for _, location := range []struct {
		variable string
		fallback string
		path     *string
	}{
		{"XDG_CONFIG_HOME", ".config", &paths.Config},
		{"XDG_DATA_HOME", ".local/share", &paths.Data},
		{"XDG_STATE_HOME", ".local/state", &paths.State},
		{"XDG_CACHE_HOME", ".cache", &paths.Cache},
	} {
		base := getenv(location.variable)
		if filepath.IsAbs(base) {
			resolved, err := resolveHomeOrXDGBase(base)
			if err != nil {
				return Paths{}, fmt.Errorf("resolve %s: %w", location.variable, err)
			}
			*location.path = filepath.Join(resolved, "mailcli")
			continue
		}
		if canonicalHome == "" {
			if !filepath.IsAbs(home) {
				return Paths{}, fmt.Errorf("resolve %s: it is unset or relative, and HOME is not an absolute path", location.variable)
			}
			var err error
			canonicalHome, err = resolveHomeOrXDGBase(home)
			if err != nil {
				return Paths{}, fmt.Errorf("resolve HOME: %w", err)
			}
		}
		*location.path = filepath.Join(canonicalHome, location.fallback, "mailcli")
	}
	return paths, nil
}
