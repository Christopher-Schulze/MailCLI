package statepaths

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveXDGPaths(t *testing.T) {
	for _, test := range []struct {
		name string
		home string
		base string
		want string
	}{
		{name: "default", home: "/home/mail", want: "/home/mail/.config/mailcli"},
		{name: "relative ignored", home: "/home/mail", base: "relative", want: "/home/mail/.config/mailcli"},
		{name: "explicit", home: "/home/mail", base: "/srv/private", want: "/srv/private/mailcli"},
		{name: "invalid home", home: "relative"},
	} {
		t.Run(test.name, func(t *testing.T) {
			paths, err := Resolve(test.home, func(string) string { return test.base })
			if test.want == "" {
				if err == nil {
					t.Fatal("relative home accepted")
				}
				return
			}
			if err != nil || paths.Config != test.want {
				t.Fatalf("paths=%+v error=%v", paths, err)
			}
			if test.base == "" && (paths.Data != filepath.Join(test.home, ".local/share/mailcli") ||
				paths.State != filepath.Join(test.home, ".local/state/mailcli") || paths.Cache != filepath.Join(test.home, ".cache/mailcli")) {
				t.Fatalf("incorrect defaults: %+v", paths)
			}
		})
	}
}

func TestResolveWithoutHomeNeedsEveryXDGBase(t *testing.T) {
	root := t.TempDir()
	variables := []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"}
	for _, test := range []struct {
		name, missing, relative string
	}{
		{name: "all absolute"},
		{name: "state unset", missing: "XDG_STATE_HOME"},
		{name: "cache relative", relative: "XDG_CACHE_HOME"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", "")
			for _, variable := range variables {
				base := filepath.Join(root, strings.ToLower(variable))
				if err := os.MkdirAll(base, 0o700); err != nil {
					t.Fatal(err)
				}
				switch variable {
				case test.missing:
					base = ""
				case test.relative:
					base = "relative"
				}
				t.Setenv(variable, base)
			}
			paths, err := Default()
			needed := test.missing + test.relative
			if needed == "" {
				if err != nil || filepath.Base(filepath.Dir(paths.State)) != "xdg_state_home" || filepath.Base(paths.Cache) != "mailcli" {
					t.Fatalf("absolute XDG paths without HOME = %+v, %v", paths, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), needed) || !strings.Contains(err.Error(), "HOME") {
				t.Fatalf("missing fallback base did not name %s: %+v, %v", needed, paths, err)
			}
		})
	}
}

func TestResolveDistinctXDGOverrides(t *testing.T) {
	environment := map[string]string{
		"XDG_CONFIG_HOME": "/config",
		"XDG_DATA_HOME":   "/data",
		"XDG_STATE_HOME":  "/state",
		"XDG_CACHE_HOME":  "/cache",
		"XDG_RUNTIME_DIR": "/run/other",
	}
	paths, err := Resolve("/home/mail", func(name string) string { return environment[name] })
	if err != nil || paths != (Paths{Config: "/config/mailcli", Data: "/data/mailcli", State: "/state/mailcli", Cache: "/cache/mailcli"}) {
		t.Fatalf("explicit paths %+v, error=%v", paths, err)
	}
}
