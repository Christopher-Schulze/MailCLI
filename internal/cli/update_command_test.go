package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompareReleaseVersions(t *testing.T) {
	tests := []struct {
		name       string
		current    string
		latest     string
		comparison int
	}{
		{name: "newer release", current: "1.0.4", latest: "v1.0.5", comparison: -1},
		{name: "same release", current: "1.0.4", latest: "v1.0.4", comparison: 0},
		{name: "newer installed", current: "2.0.0", latest: "v1.9.9", comparison: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			latest, comparison, err := compareReleaseVersions(test.current, test.latest)
			if err != nil || latest != strings.TrimPrefix(test.latest, "v") || comparison != test.comparison {
				t.Fatalf("compareReleaseVersions() = %q, %d, %v", latest, comparison, err)
			}
		})
	}
}

func TestPerformUpdateAlreadyUpToDate(t *testing.T) {
	server := newUpdateTestServer(t, "1.0.4", nil, nil)
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	result, err := performUpdate(
		context.Background(), environment, newUpdateReporter(io.Discard, false, false),
	)
	if err != nil || result.Updated || result.LatestVersion != "1.0.4" {
		t.Fatalf("performUpdate() = %+v, %v", result, err)
	}
}

type recordingRoundTripper struct {
	next  http.RoundTripper
	mu    sync.Mutex
	paths []string
}

func (recorder *recordingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder.mu.Lock()
	recorder.paths = append(recorder.paths, request.URL.Path)
	recorder.mu.Unlock()
	return recorder.next.RoundTrip(request)
}

func checkOnlyUpdateEnvironment(
	t *testing.T,
	releaseVersion string,
	currentVersion string,
) (updateEnvironment, *recordingRoundTripper) {
	t.Helper()
	archive := buildTestUpdateArchive(t, releaseVersion)
	server := newUpdateTestServer(t, releaseVersion, archive,
		checksumFile("mailcli_"+releaseVersion+"_darwin_arm64.tar.gz", archive))
	t.Cleanup(server.Close)
	environment := updateTestEnvironment(t, server, currentVersion)
	recorder := &recordingRoundTripper{next: environment.client.Transport}
	if recorder.next == nil {
		recorder.next = http.DefaultTransport
	}
	environment.client.Transport = recorder
	environment.checkOnly = true
	environment.installPackage = func(context.Context, string, string, string, *os.File) error {
		t.Error("update --check must never call the installer")
		return nil
	}
	return environment, recorder
}

func TestUpdateCheckReportsAvailabilityWithoutInstalling(t *testing.T) {
	tests := []struct {
		name    string
		release string
		current string
		want    bool
	}{
		{name: "newer release", release: "1.0.5", current: "1.0.4", want: true},
		{name: "same release", release: "1.0.4", current: "1.0.4", want: false},
		{name: "newer installed", release: "1.0.3", current: "1.0.4", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			environment, recorder := checkOnlyUpdateEnvironment(t, test.release, test.current)
			var stdout, stderr bytes.Buffer
			if code := runUpdateWithEnvironment(context.Background(), true, environment, &stdout, &stderr); code != 0 {
				t.Fatalf("update --check exit code = %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
			}
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
				t.Fatalf("decode update --check: %v, output=%q", err, stdout.Bytes())
			}
			result := response.Data.UpdateResult
			if !response.OK || result == nil || result.Updated || result.UpdateAvailable == nil ||
				*result.UpdateAvailable != test.want || result.LatestVersion != test.release ||
				result.CurrentVersion != test.current {
				t.Fatalf("update --check result = %+v", response)
			}
			if len(recorder.paths) != 1 || recorder.paths[0] != "/latest" {
				t.Fatalf("update --check requests = %v, want only the release metadata", recorder.paths)
			}
			if _, err := os.Stat(filepath.Join(environment.homeDirectory, "Library")); !os.IsNotExist(err) {
				t.Fatalf("update --check created state under the home directory: %v", err)
			}
		})
	}
}

func TestUpdateCheckHumanOutputNamesTheOutcome(t *testing.T) {
	for _, test := range []struct {
		release string
		want    string
	}{
		{release: "1.0.5", want: "Update available: mailcli 1.0.4 -> 1.0.5; run `mailcli update` to install it.\n"},
		{release: "1.0.4", want: "Already up to date (mailcli 1.0.4).\n"},
	} {
		environment, _ := checkOnlyUpdateEnvironment(t, test.release, "1.0.4")
		var stdout, stderr bytes.Buffer
		if code := runUpdateWithEnvironment(context.Background(), false, environment, &stdout, &stderr); code != 0 ||
			!strings.HasSuffix(stdout.String(), test.want) {
			t.Fatalf("human update --check = %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	}
}

func TestUpdateCheckKeepsMetadataFailureCode(t *testing.T) {
	environment, _ := checkOnlyUpdateEnvironment(t, "1.0.5", "1.0.4")
	environment.metadataURL = strings.TrimSuffix(environment.metadataURL, "/latest") + "/missing"
	var stdout, stderr bytes.Buffer
	if code := runUpdateWithEnvironment(context.Background(), true, environment, &stdout, &stderr); code != 1 {
		t.Fatalf("update --check exit code = %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode update --check failure: %v, output=%q", err, stdout.Bytes())
	}
	if response.OK || response.Error == nil || response.Error.Code != "update_check_failed" {
		t.Fatalf("update --check failure = %+v", response)
	}
}

func TestUpdateFlagsExposeCheck(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runUpdate(context.Background(), []string{"--check", "--bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("update --check --bogus exit code = %d, stderr=%q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "flag provided but not defined: -check") {
		t.Fatalf("update does not define --check: %q", stderr.String())
	}
}

func TestPerformUpdateSkipsWhenSameOrNewerVersionWasInstalledDuringDownload(t *testing.T) {
	for _, installedVersion := range []string{"1.0.5", "1.0.6"} {
		t.Run(installedVersion, func(t *testing.T) {
			assertConcurrentVersionSkipsUpdate(t, installedVersion)
		})
	}
}

func assertConcurrentVersionSkipsUpdate(t *testing.T, installedVersion string) {
	t.Helper()
	fixture := newGatedUpdateFixture(t, "1.0.4", 1)
	installCount := countUpdateInstalls(&fixture.environment)
	updateContext, cancelUpdate := context.WithCancel(context.Background())
	defer cancelUpdate()
	attempts := startUpdateAttempts(updateContext, fixture.environment, 1)
	waitForArchiveStart(t, fixture.archiveStarted)
	installVersionDuringDownload(t, fixture.environment, installedVersion, "concurrent skill")
	fixture.releaseArchive()
	attempt := collectUpdateAttempts(t, attempts, 1)[0]
	if attempt.err != nil || attempt.result.Updated || attempt.result.CurrentVersion != installedVersion {
		t.Fatalf("stale update result = %+v, %v", attempt.result, attempt.err)
	}
	if installCount.Load() != 0 {
		t.Fatalf("stale update invoked installer %d times", installCount.Load())
	}
	if err := verifyBinaryVersion(context.Background(), fixture.environment.executablePath, installedVersion); err != nil {
		t.Fatalf("concurrently installed binary changed: %v", err)
	}
	skill, err := os.ReadFile(filepath.Join(fixture.environment.homeDirectory, ".agents", "skills", "mailcli", "SKILL.md"))
	if err != nil || string(skill) != "concurrent skill\n" {
		t.Fatalf("concurrently installed skill changed: %q, %v", skill, err)
	}
}

func TestPrepareUpdateKeepsVerifiedArchiveInMemory(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	server := newUpdateTestServer(t, "1.0.5", archive, checksumFile("mailcli_1.0.5_darwin_arm64.tar.gz", archive))
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	unavailableTemporaryRoot := filepath.Join(t.TempDir(), "not-created")
	t.Setenv("TMPDIR", unavailableTemporaryRoot)
	result, verifiedArchive, err := prepareUpdate(context.Background(), environment, newUpdateReporter(io.Discard, false, false))
	if err != nil || result.LatestVersion != "1.0.5" || !bytes.Equal(verifiedArchive, archive) {
		t.Fatalf("in-memory preparation = %+v, %v; archive matches=%v", result, err, bytes.Equal(verifiedArchive, archive))
	}
	if _, err := os.Lstat(unavailableTemporaryRoot); !os.IsNotExist(err) {
		t.Fatalf("preparation created temporary staging: %v", err)
	}
}

func TestPerformUpdateRejectsTamperedDownloadsBeforeLock(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	checksums := checksumFile("mailcli_1.0.5_darwin_arm64.tar.gz", archive)
	for _, test := range []struct {
		name             string
		archive          []byte
		checksums        []byte
		corruptSignature bool
		code             string
	}{
		{name: "archive", archive: append([]byte(nil), archive...), checksums: checksums, code: "update_checksum_mismatch"},
		{name: "checksums", archive: archive, checksums: append([]byte(nil), checksums...), code: "update_checksum_mismatch"},
		{name: "signature", archive: archive, checksums: checksums, corruptSignature: true, code: "update_signature_invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			switch test.name {
			case "archive":
				test.archive[len(test.archive)/2] ^= 0xff
			case "checksums":
				if test.checksums[0] == '0' {
					test.checksums[0] = '1'
				} else {
					test.checksums[0] = '0'
				}
			}
			server := newUpdateTestServerWithSignature(t, "1.0.5", test.archive, test.checksums, test.corruptSignature)
			defer server.Close()
			environment := updateTestEnvironment(t, server, "1.0.4")
			createInstalledUpdateFixture(t, environment, "1.0.4", "old skill")
			installs := countUpdateInstalls(&environment)
			lock, err := acquireUpdateLock(context.Background(), environment.homeDirectory)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := lock.Close(); err != nil {
					t.Error(err)
				}
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			result, err := performUpdate(ctx, environment, newUpdateReporter(io.Discard, false, false))
			if updateErrorCodeForTest(err) != test.code || result.Updated || installs.Load() != 0 {
				t.Fatalf("tampered update = %+v, %v; installer calls=%d", result, err, installs.Load())
			}
			if err := validateUpdateLock(lock); err != nil {
				t.Fatal(err)
			}
			for path, wanted := range map[string]string{
				environment.executablePath: testUpdateBinary("1.0.4"),
				filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli", "SKILL.md"):              "old skill\n",
				filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli", "agents", "openai.yaml"): "old agent\n",
			} {
				actual, err := os.ReadFile(path)
				if err != nil || string(actual) != wanted {
					t.Errorf("tampering changed installed payload at %s: %v", path, err)
				}
			}
		})
	}
}

func TestPerformUpdateRejectsChecksumMismatch(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	server := newUpdateTestServer(
		t, "1.0.5", archive,
		[]byte(strings.Repeat("0", 64)+"  mailcli_1.0.5_darwin_arm64.tar.gz\n"),
	)
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	createInstalledUpdateFixture(t, environment, "1.0.4", "old skill")

	_, err := performUpdate(
		context.Background(), environment, newUpdateReporter(io.Discard, false, false),
	)
	if updateErrorCodeForTest(err) != "update_checksum_mismatch" {
		t.Fatalf("performUpdate() error = %v", err)
	}
	if verifyErr := verifyBinaryVersion(context.Background(), environment.executablePath, "1.0.4"); verifyErr != nil {
		t.Fatalf("previous binary changed after checksum rejection: %v", verifyErr)
	}
}

func TestPerformUpdateRejectsInvalidReleaseSignature(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	checksums := checksumFile("mailcli_1.0.5_darwin_arm64.tar.gz", archive)
	server := newUpdateTestServerWithSignature(t, "1.0.5", archive, checksums, true)
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	createInstalledUpdateFixture(t, environment, "1.0.4", "old skill")

	_, err := performUpdate(
		context.Background(), environment, newUpdateReporter(io.Discard, false, false),
	)
	if updateErrorCodeForTest(err) != "update_signature_invalid" {
		t.Fatalf("performUpdate() error = %v", err)
	}
	if verifyErr := verifyBinaryVersion(context.Background(), environment.executablePath, "1.0.4"); verifyErr != nil {
		t.Fatalf("previous binary changed after signature rejection: %v", verifyErr)
	}
}

func TestPerformUpdatePreservesInstallationWhenInstallerFails(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	server := newUpdateTestServer(
		t, "1.0.5", archive, checksumFile("mailcli_1.0.5_darwin_arm64.tar.gz", archive),
	)
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	createInstalledUpdateFixture(t, environment, "1.0.4", "old skill")
	environment.installPackage = func(context.Context, string, string, string, *os.File) error {
		return errors.New("injected installer failure")
	}

	_, err := performUpdate(
		context.Background(), environment, newUpdateReporter(io.Discard, false, false),
	)
	if updateErrorCodeForTest(err) != "update_install_failed" {
		t.Fatalf("performUpdate() error = %v", err)
	}
	if verifyErr := verifyBinaryVersion(context.Background(), environment.executablePath, "1.0.4"); verifyErr != nil {
		t.Fatalf("previous binary was not restored: %v", verifyErr)
	}
	skill, readErr := os.ReadFile(filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli", "SKILL.md"))
	if readErr != nil || string(skill) != "old skill\n" {
		t.Fatalf("previous skill was not restored: %q, %v", skill, readErr)
	}
}

func TestUpdatePreInstallFailureOmitsPostInstallEvidence(t *testing.T) {
	archive := buildTestUpdateArchive(t, "1.0.5")
	server := newUpdateTestServer(t, "1.0.5", archive,
		[]byte(strings.Repeat("0", 64)+"  mailcli_1.0.5_darwin_arm64.tar.gz\n"))
	defer server.Close()
	environment := updateTestEnvironment(t, server, "1.0.4")
	createInstalledUpdateFixture(t, environment, "1.0.4", "old skill")
	var stdout, stderr bytes.Buffer
	code := runUpdateWithEnvironment(context.Background(), true, environment, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("update exit code = %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode update error: %v, output=%q", err, stdout.String())
	}
	if response.Data.UpdateResult != nil || response.Error == nil ||
		response.Error.Guidance.EffectCertainty != "none" || response.Error.Guidance.Recovery.Command != "" {
		t.Fatalf("pre-install error claimed post-install state: %+v", response)
	}
	if err := verifyBinaryVersion(context.Background(), environment.executablePath, "1.0.4"); err != nil {
		t.Fatalf("previous installed binary changed: %v", err)
	}
}

func TestDownloadUpdateResourceRejectsDeclaredOversize(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", fmt.Sprint(maximumChecksumFile+1))
		_, _ = writer.Write([]byte("too large"))
	}))
	defer server.Close()
	_, err := downloadUpdateResource(
		context.Background(), server.Client(), server.URL, maximumChecksumFile, assetFetchLimits,
	)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("downloadUpdateResource() error = %v", err)
	}
}

func TestExtractReleaseArchiveRejectsTraversal(t *testing.T) {
	archive := buildUpdateArchive(t, map[string]updateArchiveFile{
		"../escape": {content: "escape", mode: 0o600},
	})
	err := extractReleaseArchive(archive, t.TempDir(), "mailcli_1.0.5_darwin_arm64")
	if updateErrorCodeForTest(err) != "update_package_invalid" {
		t.Fatalf("extractReleaseArchive() error = %v", err)
	}
}

func TestDisabledUpdateReporterWritesNothing(t *testing.T) {
	var output bytes.Buffer
	err := newUpdateReporter(&output, false, false).step("Checking", func() error { return nil })
	if err != nil || output.Len() != 0 {
		t.Fatalf("step() output = %q, error = %v", output.String(), err)
	}
}

func TestUpdateRejectsInsecureReleaseURLs(t *testing.T) {
	if err := validateUpdateURL("http://github.com/release", false); err == nil {
		t.Fatal("validateUpdateURL(http) error = nil")
	}
	if err := validateUpdateURL("https://user@example.com/release", false); err == nil {
		t.Fatal("validateUpdateURL(credentials) error = nil")
	}
	if err := validateUpdateURL("https://github.com/release", false); err != nil {
		t.Fatalf("validateUpdateURL(https) error = %v", err)
	}
}

func TestUpdateURLPolicyAcceptsTrustedHosts(t *testing.T) {
	for _, value := range []string{
		"https://api.github.com/repos/Christopher-Schulze/MailCLI/releases/latest",
		"https://github.com/Christopher-Schulze/MailCLI/releases/download/v1.3.0/archive",
		"https://objects.githubusercontent.com/release/archive",
		"https://release-assets.githubusercontent.com/release/archive?signature=redacted",
		"https://github.com:443/release",
	} {
		if err := validateUpdateURL(value, false); err != nil {
			t.Errorf("validateUpdateURL(%q) error = %v", value, err)
		}
	}
}

func TestUpdateURLPolicyRejectsUnsafeURLs(t *testing.T) {
	tests := []struct {
		name  string
		value string
		code  string
	}{
		{name: "untrusted host", value: "https://updates.example/release", code: "update_host_untrusted"},
		{name: "alternate port", value: "https://github.com:444/release", code: "update_url_invalid_port"},
		{name: "downgrade", value: "http://github.com/release", code: "update_url_insecure"},
		{name: "malformed", value: "https://github.com:bad/release", code: "update_url_invalid"},
		{name: "credentials", value: "https://user:secret@github.com/release", code: "update_url_invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateUpdateURL(test.value, false)
			if updateErrorCodeForTest(err) != test.code {
				t.Fatalf("validateUpdateURL() error = %v, want %s", err, test.code)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), test.value) {
				t.Fatalf("validateUpdateURL() leaked URL data: %v", err)
			}
		})
	}
}

func TestUpdateRedirectRejectsCredentials(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "https://user@example.com/release", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := secureUpdateRedirect(request, []*http.Request{{}}); err == nil {
		t.Fatal("secureUpdateRedirect(credentials) error = nil")
	}
}

func TestUpdateRedirectRejectsUntrustedHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, "https://updates.example/release", http.StatusFound)
	}))
	defer server.Close()
	policy := testUpdateURLPolicy(t, server.URL)
	client := server.Client()
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return secureUpdateRedirectWithPolicy(request, via, policy)
	}
	_, err := downloadUpdateResource(
		context.Background(), client, server.URL, maximumChecksumFile, assetFetchLimits,
	)
	if updateErrorCodeForTest(err) != "update_host_untrusted" {
		t.Fatalf("downloadUpdateResource() error = %v", err)
	}
	if strings.Contains(err.Error(), "updates.example") {
		t.Fatalf("redirect error leaked untrusted URL: %v", err)
	}
}

func TestUpdateRedirectRejectsDowngrade(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "http://github.com/release", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := secureUpdateRedirect(request, nil); updateErrorCodeForTest(err) != "update_url_insecure" {
		t.Fatalf("secureUpdateRedirect(downgrade) error = %v", err)
	}
}

func TestUpdateRedirectLoopIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		target := "/a"
		if request.URL.Path == "/a" {
			target = "/b"
		}
		http.Redirect(writer, request, target, http.StatusFound)
	}))
	defer server.Close()
	policy := testUpdateURLPolicy(t, server.URL)
	client := server.Client()
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return secureUpdateRedirectWithPolicy(request, via, policy)
	}
	_, err := downloadUpdateResource(
		context.Background(), client, server.URL+"/a", maximumChecksumFile, assetFetchLimits,
	)
	if updateErrorCodeForTest(err) != "update_redirect_limit" {
		t.Fatalf("downloadUpdateResource() error = %v", err)
	}
}

func TestUpdateInstallerEnvironmentDropsShellInjection(t *testing.T) {
	environment := updateInstallerEnvironment([]string{
		"PATH=/tmp/injected", "BASH_ENV=/tmp/inject", "ENV=/tmp/inject",
		"MAILCLI_SKILL_DESTINATION=/tmp/skill", "BASH_FUNC_mv%%=() { false; }",
		"MAILCLI_INSTALL_PACKAGE_ROOT=/tmp/alternate", "MAILCLI_INSTALL_PACKAGE_ROOT=",
		"MAILCLI_INSTALL_OPENSSL=/tmp/inject",
		"DYLD_INSERT_LIBRARIES=/tmp/inject.dylib", "LD_PRELOAD=/tmp/inject.so",
	}, "/Users/test", "/Users/test/.local/bin/mailcli")
	joined := strings.Join(environment, "\n")
	for _, forbidden := range []string{
		"PATH=/tmp/injected", "BASH_ENV=", "ENV=", "MAILCLI_SKILL_DESTINATION=", "BASH_FUNC_",
		"MAILCLI_INSTALL_PACKAGE_ROOT=", "MAILCLI_INSTALL_OPENSSL=", "DYLD_", "LD_",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("installer environment retained %q: %q", forbidden, joined)
		}
	}
	for _, required := range []string{
		"PATH=/usr/bin:/bin", "HOME=/Users/test",
		"MAILCLI_BINARY_DESTINATION=/Users/test/.local/bin/mailcli",
	} {
		if !strings.Contains(joined, required) {
			t.Fatalf("installer environment is missing %q: %q", required, joined)
		}
	}
}

func TestUpdateLockRejectsSymbolicLink(t *testing.T) {
	home := t.TempDir()
	stateParent := filepath.Join(home, "Library", "Application Support")
	if err := os.MkdirAll(stateParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(stateParent, "MailCLI")); err != nil {
		t.Fatal(err)
	}
	_, err := acquireUpdateLock(context.Background(), home)
	if updateErrorCodeForTest(err) != "update_lock_failed" {
		t.Fatalf("acquireUpdateLock() error = %v", err)
	}
}

func TestUpdateLockSerializesConcurrentInstallers(t *testing.T) {
	home := t.TempDir()
	release, err := acquireUpdateLock(context.Background(), home)
	if err != nil {
		t.Fatalf("first acquireUpdateLock() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = acquireUpdateLock(ctx, home)
	if updateErrorCodeForTest(err) != "update_busy" {
		t.Fatalf("second acquireUpdateLock() error = %v", err)
	}
	if err := release.Close(); err != nil {
		t.Fatalf("release update lock error = %v", err)
	}
}

type updateTestServer struct {
	*httptest.Server
	publicKey ed25519.PublicKey
}

type updateAttemptResult struct {
	result updateResult
	err    error
}

type gatedUpdateFixture struct {
	environment    updateEnvironment
	archiveStarted chan time.Time
	archiveGate    chan struct{}
	archiveOnce    sync.Once
}

func newGatedUpdateFixture(t *testing.T, currentVersion string, attemptCount int) *gatedUpdateFixture {
	t.Helper()
	archive := buildTestUpdateArchive(t, "1.0.5")
	checksums := checksumFile("mailcli_1.0.5_darwin_arm64.tar.gz", archive)
	fixture := &gatedUpdateFixture{
		archiveStarted: make(chan time.Time, attemptCount),
		archiveGate:    make(chan struct{}),
	}
	server := newGatedUpdateTestServer(
		t, "1.0.5", archive, checksums, fixture.archiveStarted, fixture.archiveGate,
	)
	fixture.environment = updateTestEnvironment(t, server, currentVersion)
	createInstalledUpdateFixture(t, fixture.environment, currentVersion, "old skill")
	t.Cleanup(func() {
		fixture.releaseArchive()
		server.Close()
	})
	return fixture
}

func (fixture *gatedUpdateFixture) releaseArchive() {
	fixture.archiveOnce.Do(func() { close(fixture.archiveGate) })
}

func countUpdateInstalls(environment *updateEnvironment) *atomic.Int32 {
	var installs atomic.Int32
	install := environment.installPackage
	environment.installPackage = func(
		ctx context.Context,
		installerPath string,
		binaryPath string,
		homeDirectory string,
		installationLock *os.File,
	) error {
		installs.Add(1)
		return install(ctx, installerPath, binaryPath, homeDirectory, installationLock)
	}
	return &installs
}

func startUpdateAttempts(
	ctx context.Context,
	environment updateEnvironment,
	attemptCount int,
) <-chan updateAttemptResult {
	results := make(chan updateAttemptResult, attemptCount)
	for range attemptCount {
		go func() {
			result, err := performUpdate(ctx, environment, newUpdateReporter(io.Discard, false, false))
			results <- updateAttemptResult{result: result, err: err}
		}()
	}
	return results
}

func collectUpdateAttempts(
	t *testing.T,
	results <-chan updateAttemptResult,
	attemptCount int,
) []updateAttemptResult {
	t.Helper()
	attempts := make([]updateAttemptResult, 0, attemptCount)
	// Hang guard only: real installer subprocesses run under parallel package load.
	timeout := time.NewTimer(60 * time.Second)
	defer timeout.Stop()
	for range attemptCount {
		select {
		case attempt := <-results:
			attempts = append(attempts, attempt)
		case <-timeout.C:
			t.Fatalf("timed out waiting for %d update attempts", attemptCount)
		}
	}
	return attempts
}

func installVersionDuringDownload(
	t *testing.T,
	environment updateEnvironment,
	version string,
	skill string,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lock, err := acquireUpdateLock(ctx, environment.homeDirectory)
	if err != nil {
		t.Fatalf("acquire competing update lock: %v", err)
	}
	defer func() {
		if err := lock.Close(); err != nil {
			t.Errorf("close competing update lock: %v", err)
		}
	}()
	createInstalledUpdateFixture(t, environment, version, skill)
}

func waitForArchiveStart(t *testing.T, archiveStarted <-chan time.Time) time.Time {
	t.Helper()
	select {
	case startedAt := <-archiveStarted:
		return startedAt
	case <-time.After(60 * time.Second):
		t.Fatal("update did not reach its delayed archive request")
		return time.Time{}
	}
}

func newUpdateTestServer(
	t *testing.T,
	releaseVersion string,
	archive []byte,
	checksums []byte,
) *updateTestServer {
	return newUpdateTestServerWithSignature(t, releaseVersion, archive, checksums, false)
}

func newUpdateTestServerWithSignature(
	t *testing.T,
	releaseVersion string,
	archive []byte,
	checksums []byte,
	corruptSignature bool,
) *updateTestServer {
	return newUpdateTestServerFixture(t, releaseVersion, archive, checksums, corruptSignature, nil)
}

func newGatedUpdateTestServer(
	t *testing.T,
	releaseVersion string,
	archive []byte,
	checksums []byte,
	archiveStarted chan<- time.Time,
	archiveGate <-chan struct{},
) *updateTestServer {
	return newUpdateTestServerFixture(t, releaseVersion, archive, checksums, false, func() {
		archiveStarted <- time.Now()
		<-archiveGate
	})
}

func newUpdateTestServerFixture(
	t *testing.T,
	releaseVersion string,
	archive []byte,
	checksums []byte,
	corruptSignature bool,
	beforeArchiveWrite func(),
) *updateTestServer {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(privateKey, checksums)
	if corruptSignature {
		signature[0] ^= 0xff
	}
	encodedSignature := []byte(base64.StdEncoding.EncodeToString(signature) + "\n")
	archiveName := "mailcli_" + releaseVersion + "_darwin_arm64.tar.gz"
	var server *httptest.Server
	// The in-memory network keeps parallel archive downloads off the loopback
	// interface, where macOS can run out of kernel buffers and cut a body short.
	server = httptest.NewTestServer(t, updateTestHandler(
		func() string { return server.URL }, releaseVersion, archiveName, archive, checksums, encodedSignature,
		beforeArchiveWrite,
	))
	// Client starts the in-memory network and sets server.URL, which the
	// handler and every update environment read.
	_ = server.Client()
	return &updateTestServer{Server: server, publicKey: publicKey}
}

func updateTestHandler(
	serverURL func() string,
	releaseVersion string,
	archiveName string,
	archive []byte,
	checksums []byte,
	encodedSignature []byte,
	beforeArchiveWrite func(),
) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/latest":
			writer.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(
				writer,
				`{"tag_name":"v%s","html_url":"%s/release","assets":[`+
					`{"name":"%s","browser_download_url":"%s/archive"},`+
					`{"name":"SHA256SUMS","browser_download_url":"%s/checksums"},`+
					`{"name":"SHA256SUMS.sig","browser_download_url":"%s/signature"}]}`,
				releaseVersion, serverURL(), archiveName, serverURL(), serverURL(), serverURL(),
			)
		case "/archive":
			if beforeArchiveWrite != nil {
				beforeArchiveWrite()
			}
			_, _ = writer.Write(archive)
		case "/checksums":
			_, _ = writer.Write(checksums)
		case "/signature":
			_, _ = writer.Write(encodedSignature)
		default:
			http.NotFound(writer, request)
		}
	})
}

func updateTestEnvironment(t *testing.T, server *updateTestServer, currentVersion string) updateEnvironment {
	t.Helper()
	testRoot := t.TempDir()
	policy := testUpdateURLPolicy(t, server.URL)
	// httptest returns the same client on every call, and parallel subtests
	// share one server, so each environment changes only its own copy.
	client := *server.Client()
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return secureUpdateRedirectWithPolicy(request, via, policy)
	}
	environment := updateEnvironment{
		client: &client, metadataURL: server.URL + "/latest", currentVersion: currentVersion,
		readInstalledVersion: readInstalledBinaryVersion,
		executablePath:       filepath.Join(testRoot, "bin", "mailcli"), homeDirectory: filepath.Join(testRoot, "home"),
		operatingSystem: "darwin", architecture: "arm64",
		urlPolicy:     policy,
		verifyPackage: verifyBinaryVersion, installPackage: runReleaseInstaller,
		verifyInstallation: verifyBinaryVersion,
		releasePublicKey:   server.publicKey,
	}
	if err := os.MkdirAll(environment.homeDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	return environment
}

func testUpdateURLPolicy(t *testing.T, serverURL string) updateURLPolicy {
	t.Helper()
	parsed, err := url.Parse(serverURL)
	if err != nil || parsed.Hostname() == "" {
		t.Fatalf("parse update test server URL: %v", err)
	}
	return updateURLPolicy{
		trustedHosts:        map[string]struct{}{strings.ToLower(parsed.Hostname()): {}},
		allowHTTP:           true,
		allowNonDefaultPort: true,
	}
}

func createInstalledUpdateFixture(
	t *testing.T,
	environment updateEnvironment,
	installedVersion string,
	skillContent string,
) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(environment.executablePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		environment.executablePath, []byte(testUpdateBinary(installedVersion)), 0o755,
	); err != nil {
		t.Fatal(err)
	}
	skillRoot := filepath.Join(environment.homeDirectory, ".agents", "skills", "mailcli")
	if err := os.MkdirAll(filepath.Join(skillRoot, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillRoot, "SKILL.md"), []byte(skillContent+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillRoot, "agents", "openai.yaml"), []byte("old agent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if environment.operatingSystem != "linux" {
		recordInstalledSkillReceipt(t, environment, skillRoot)
	}
}

// recordInstalledSkillReceipt writes the ownership receipt the macOS installer
// leaves after installing skillRoot; without it the fixture skill is foreign.
func recordInstalledSkillReceipt(t *testing.T, environment updateEnvironment, skillRoot string) {
	t.Helper()
	entries := make(map[string]string)
	err := filepath.WalkDir(skillRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || path == skillRoot {
			return walkErr
		}
		name := strings.TrimPrefix(path, skillRoot+"/")
		if entry.IsDir() {
			entries[name] = "d  ./" + name + "\n"
			return nil
		}
		content, err := os.ReadFile(path)
		entries[name] = fmt.Sprintf("f %x  ./%s\n", sha256.Sum256(content), name)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	digest := sha256.New()
	for _, name := range names {
		digest.Write([]byte(entries[name]))
	}
	stateRoot := filepath.Join(environment.homeDirectory, "Library", "Application Support", "MailCLI")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	receipt := fmt.Sprintf("2\nmanaged\n%s\n%s\n%x\n", environment.executablePath, skillRoot, digest.Sum(nil))
	name := fmt.Sprintf("skill-receipt-%x", sha256.Sum256([]byte(skillRoot)))
	if err := os.WriteFile(filepath.Join(stateRoot, name), []byte(receipt), 0o600); err != nil {
		t.Fatal(err)
	}
}

func buildTestUpdateArchive(t *testing.T, releaseVersion string) []byte {
	t.Helper()
	installer, err := os.ReadFile(filepath.Join("..", "..", "scripts", "release", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	root := "mailcli_" + releaseVersion + "_darwin_arm64"
	return buildUpdateArchive(t, map[string]updateArchiveFile{
		root + "/bin/mailcli":                       {content: testUpdateBinary(releaseVersion), mode: 0o755},
		root + "/skills/mailcli/SKILL.md":           {content: "new skill\n", mode: 0o600},
		root + "/skills/mailcli/agents/openai.yaml": {content: "new agent\n", mode: 0o600},
		root + "/install.sh":                        {content: string(installer), mode: 0o755},
		root + "/README.md":                         {content: "readme\n", mode: 0o600},
		root + "/LICENSE":                           {content: "license\n", mode: 0o600},
	})
}

type updateArchiveFile struct {
	content string
	mode    int64
}

func buildUpdateArchive(t *testing.T, files map[string]updateArchiveFile) []byte {
	t.Helper()
	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := files[name]
		header := &tar.Header{Name: name, Mode: file.mode, Size: int64(len(file.content)), Typeflag: tar.TypeReg}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write([]byte(file.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func checksumFile(archiveName string, archive []byte) []byte {
	digest := sha256.Sum256(archive)
	return []byte(fmt.Sprintf("%x  %s\n", digest, archiveName))
}

// testUpdateBinary mirrors the real CLI: `version` prints JSON on a pipe unless
// MAILCLI_OUTPUT=human asks for the plain `mailcli X.Y.Z` line.
func testUpdateBinary(releaseVersion string) string {
	return "#!/bin/sh\nif [ \"${1:-}\" = version ]; then\n" +
		"if [ \"${MAILCLI_OUTPUT:-}\" = human ]; then printf 'mailcli " + releaseVersion + "\\n'; exit 0; fi\n" +
		"printf '{\"schema_version\":1,\"ok\":true,\"command\":\"version\",\"data\":{\"name\":\"mailcli\",\"version\":\"" + releaseVersion + "\"}}\\n'; exit 0\nfi\nexit 2\n"
}

func TestReadInstalledBinaryVersionRequestsHumanOutput(t *testing.T) {
	for _, callerMode := range []string{"", "json", "human"} {
		t.Run("caller="+callerMode, func(t *testing.T) {
			t.Setenv("MAILCLI_OUTPUT", callerMode)
			binary := filepath.Join(t.TempDir(), "mailcli")
			if err := os.WriteFile(binary, []byte(testUpdateBinary("1.2.3")), 0o755); err != nil {
				t.Fatal(err)
			}
			version, err := readInstalledBinaryVersion(context.Background(), binary)
			if err != nil || version != "1.2.3" {
				t.Fatalf("readInstalledBinaryVersion() = %q, %v", version, err)
			}
		})
	}
}

func updateErrorCodeForTest(err error) string {
	if coded, ok := errors.AsType[codedError](err); ok {
		return coded.ErrorCode()
	}
	return ""
}
