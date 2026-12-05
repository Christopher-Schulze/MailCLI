package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// hostRuntimeDirectoryVariable keeps the host XDG_RUNTIME_DIR that TestMain
// replaces on Linux; it is empty when the host had none.
const hostRuntimeDirectoryVariable = "MAILCLI_TEST_HOST_RUNTIME_DIR"

// TestMain gives the package a private TMPDIR: failed draft edits retain their
// candidate by design, and tests must not leave those in the user's TMPDIR.
func TestMain(m *testing.M) {
	os.Exit(runCLITestSuite(m))
}

func runCLITestSuite(m *testing.M) (code int) {
	const isolated = "MAILCLI_TEST_CLI_HOME_ISOLATED"
	if os.Getenv(isolated) == "1" {
		// A reexecuted test child keeps its parent's private TMPDIR, so a killed
		// child leaves no directory of its own behind.
		return m.Run()
	}
	root, err := os.MkdirTemp("", "mailcli-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test TMPDIR:", err)
		return 1
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			fmt.Fprintln(os.Stderr, "remove test TMPDIR:", err)
			if code == 0 {
				code = 1
			}
		}
	}()
	if err := os.Setenv("TMPDIR", root); err != nil {
		fmt.Fprintln(os.Stderr, "set test TMPDIR:", err)
		return 1
	}
	if runtime.GOOS == "linux" {
		// Reexecuted tests inherit this marker with their explicit fixture overrides.
		// The Go driver and compiler keep the real environment and central cache.
		runtimeDirectory := filepath.Join(root, "run")
		if err := os.Mkdir(runtimeDirectory, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "create test runtime directory:", err)
			return 1
		}
		// The systemd fixture reaches the host user manager through the
		// original runtime directory; every other test sees the private one.
		for _, variable := range []struct{ name, value string }{
			{hostRuntimeDirectoryVariable, os.Getenv("XDG_RUNTIME_DIR")},
			{"HOME", root},
			{"XDG_CONFIG_HOME", filepath.Join(root, "config")},
			{"XDG_DATA_HOME", filepath.Join(root, "data")},
			{"XDG_STATE_HOME", filepath.Join(root, "state")},
			{"XDG_CACHE_HOME", filepath.Join(root, "cache")},
			{"XDG_RUNTIME_DIR", runtimeDirectory},
			{isolated, "1"},
		} {
			if err := os.Setenv(variable.name, variable.value); err != nil {
				fmt.Fprintln(os.Stderr, "set test environment:", err)
				return 1
			}
		}
	}
	return m.Run()
}
