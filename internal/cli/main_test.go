package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestMain gives the package a private TMPDIR: failed draft edits retain their
// candidate by design, and tests must not leave those in the user's TMPDIR.
func TestMain(m *testing.M) {
	os.Exit(runCLITestSuite(m))
}

func runCLITestSuite(m *testing.M) (code int) {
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
	const isolated = "MAILCLI_TEST_CLI_HOME_ISOLATED"
	if runtime.GOOS == "linux" && os.Getenv(isolated) != "1" {
		// Reexecuted tests inherit this marker with their explicit fixture overrides.
		// The Go driver and compiler keep the real environment and central cache.
		runtimeDirectory := filepath.Join(root, "run")
		if err := os.Mkdir(runtimeDirectory, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "create test runtime directory:", err)
			return 1
		}
		for _, variable := range []struct{ name, value string }{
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
