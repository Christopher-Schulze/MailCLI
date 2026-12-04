//go:build darwin

package compose

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeComposeReportsCancellationDirectoryFailure(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	raw, err := nativeComposeEmail(`{}`, make(chan struct{}))
	if err == nil || raw != "" || !strings.Contains(err.Error(), "create compose cancellation directory") {
		t.Fatalf("nativeComposeEmail = %q, %v; want the cancellation directory error", raw, err)
	}
}

func TestRemoveComposeCancellationRootReportsFailure(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "cancellation")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requested"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(root, 0o700); err != nil {
			t.Error(err)
		}
	})
	err := removeComposeCancellationRoot(root)
	if err == nil || !strings.Contains(err.Error(), "remove compose cancellation directory") {
		t.Fatalf("removeComposeCancellationRoot = %v; want a wrapped removal error", err)
	}
}

func bridgeTestSwitchLinked(t *testing.T) bool {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.CommandContext(t.Context(), "go", "tool", "nm", executable).CombinedOutput()
	if err != nil {
		t.Fatalf("go tool nm: %v: %s", err, output)
	}
	return strings.Contains(string(output), "_mailcli_compose_test_outcome")
}
