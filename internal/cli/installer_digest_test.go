//go:build darwin

package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// failingOpenSSL is a digest program that fails, so the installer must fall
// back to shasum for the whole run.
func failingOpenSSL(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "openssl")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// installerDigestFunctions returns install.sh's digest section, the code from
// the tool selection through tree_digest, so the test runs the shipped text.
func installerDigestFunctions(t *testing.T) string {
	t.Helper()
	installer, err := os.ReadFile(filepath.Join("..", "..", "scripts", "release", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(installer)
	start := strings.Index(text, "# SHA-256 comes from the base system's LibreSSL")
	end := strings.Index(text, "# Canonical skill digests")
	if start < 0 || end <= start {
		t.Fatal("install.sh has no digest section")
	}
	return text[start:end]
}

// Tree digests are stored and compared across installer versions, so the
// LibreSSL path must hash exactly the listing shasum produced: for plain
// names through the rewrite, and for names with spaces, a leading dash or
// non-ASCII characters through the shasum listing.
func TestInstallerTreeDigestMatchesTheShasumListing(t *testing.T) {
	functions := installerDigestFunctions(t)
	for name, files := range map[string][]string{
		"plain":   {"SKILL.md", "references/commands.md", "scripts/run-mailcli.sh"},
		"unusual": {"SKILL.md", "with space.md", "-dash.md", "ünïcode.md", "nested/second file.md"},
		"empty":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			tree := t.TempDir()
			for index, file := range files {
				path := filepath.Join(tree, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(strings.Repeat("content ", index+1)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			legacy, err := exec.Command("/bin/bash", "-c",
				`set -euo pipefail; (cd "$1" && find . -type f -exec shasum -a 256 {} +) | LC_ALL=C sort | shasum -a 256 | awk '{print $1}'`,
				"legacy", tree).Output()
			if err != nil {
				t.Fatal(err)
			}
			for tool, program := range map[string]string{"openssl": "/usr/bin/openssl", "shasum": failingOpenSSL(t)} {
				command := exec.Command("/bin/bash", "-c", "set -euo pipefail\n"+functions+
					`[[ "${DIGEST_TOOL}" == "$2" ]] || exit 9`+"\ntree_digest \"$1\"\n", "digest", tree, tool)
				command.Env = []string{"PATH=/usr/bin:/bin", "MAILCLI_INSTALL_OPENSSL=" + program}
				digest, err := command.Output()
				if err != nil || !bytes.Equal(digest, legacy) {
					t.Fatalf("%s tree digest %q, %v; shasum listing gives %q", tool, digest, err, legacy)
				}
			}
		})
	}
}

// With a failing digest program the installer completes through shasum and
// writes the same receipt as with LibreSSL.
func TestInstallerFallsBackToShasumWithIdenticalResults(t *testing.T) {
	t.Parallel()
	receipts := map[string]string{}
	for tool, program := range map[string]string{"openssl": "/usr/bin/openssl", "shasum": failingOpenSSL(t)} {
		fixture := newInstallerFixture(t)
		finishInstallerTestProcess(t, startInstallerTestProcess(t, fixture, "MAILCLI_INSTALL_OPENSSL="+program), true)
		if err := verifyBinaryVersion(context.Background(), fixture.environment.executablePath, "1.0.5"); err != nil {
			t.Fatalf("%s install: %v", tool, err)
		}
		matches, err := filepath.Glob(filepath.Join(filepath.Dir(fixture.lockPath), "skill-receipt-*"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("%s receipts = %v, %v", tool, matches, err)
		}
		receipt, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatal(err)
		}
		// The receipt name hashes the skill path, which differs per fixture;
		// the content holds the tree digest and is compared exactly once the
		// fixture root is replaced.
		receipts[tool] = strings.ReplaceAll(string(receipt), filepath.Dir(fixture.environment.homeDirectory), "FIXTURE")
	}
	if receipts["openssl"] != receipts["shasum"] {
		t.Fatalf("receipts differ between digest programs:\nopenssl: %q\nshasum:  %q", receipts["openssl"], receipts["shasum"])
	}
}

// A transaction interrupted under one digest program is recovered under the
// other: the shasum run writes what the previous installer wrote.
func TestInstallerRecoversAcrossDigestPrograms(t *testing.T) {
	t.Parallel()
	failing := failingOpenSSL(t)
	for name, programs := range map[string][2]string{
		"shasum then openssl": {failing, "/usr/bin/openssl"},
		"openssl then shasum": {"/usr/bin/openssl", failing},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newInstallerFixture(t)
			owner, processID, _ := pauseInstallerTestProcess(t, fixture, fixture.environment.executablePath,
				"MAILCLI_INSTALL_OPENSSL="+programs[0])
			if err := syscall.Kill(processID, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			finishInstallerTestProcess(t, owner, false)
			installerTestManifest(t, fixture)
			finishInstallerTestProcess(t, startInstallerTestProcess(t, fixture, "MAILCLI_INSTALL_OPENSSL="+programs[1]), true)
			if err := verifyBinaryVersion(context.Background(), fixture.environment.executablePath, "1.0.5"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
