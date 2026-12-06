package cli

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"mailcli/internal/releaseauth"
)

const (
	latestReleaseURL          = "https://api.github.com/repos/Christopher-Schulze/MailCLI/releases/latest"
	maximumReleaseMetadata    = 2 * 1024 * 1024
	maximumChecksumFile       = 1024 * 1024
	maximumSignatureFile      = 4 * 1024
	maximumReleaseArchive     = 64 * 1024 * 1024
	maximumExtractedPackage   = 192 * 1024 * 1024
	maximumExtractedFileCount = 256
	maximumUpdateRedirects    = 10
	updateTimeout             = 5 * time.Minute
	updatePhaseInstaller      = "installer"
	updatePhaseVerification   = "installed_binary_verification"
	updatePhasePackageCleanup = "package_cleanup"
	updatePhaseLockValidation = "update_lock_validation"
	updatePhaseLockClose      = "update_lock_close"
)

type updateResult struct {
	CurrentVersion   string `json:"current_version"`
	LatestVersion    string `json:"latest_version"`
	Updated          bool   `json:"updated"`
	UpdateAvailable  *bool  `json:"update_available,omitempty"`
	ReleaseURL       string `json:"release_url"`
	BinaryPath       string `json:"binary_path"`
	FailedPhase      string `json:"failed_phase,omitempty"`
	SkillStatus      string `json:"skill_status,omitempty"`
	failureCertainty string `json:"-"`
}

type updateAsset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"browser_download_url"`
}

type updateURLPolicy struct {
	trustedHosts        map[string]struct{}
	allowHTTP           bool
	allowNonDefaultPort bool
}

func githubUpdateURLPolicy() updateURLPolicy {
	return updateURLPolicy{trustedHosts: map[string]struct{}{
		"api.github.com":                       {},
		"github.com":                           {},
		"objects.githubusercontent.com":        {},
		"release-assets.githubusercontent.com": {},
	}}
}

func (policy updateURLPolicy) validate(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed == nil || parsed.Scheme == "" || parsed.Host == "" ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" ||
		strings.ContainsAny(value, "\x00\r\n") {
		return updateFailure("update_url_invalid", "release URL is malformed or contains disallowed components")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && (scheme != "http" || !policy.allowHTTP) {
		return updateFailure("update_url_insecure", "release URL must use HTTPS")
	}
	if !policy.allowNonDefaultPort {
		expectedPort := "443"
		if scheme == "http" {
			expectedPort = "80"
		}
		if port := parsed.Port(); port != "" && port != expectedPort {
			return updateFailure("update_url_invalid_port", "release URL uses a non-default port")
		}
	}
	if _, ok := policy.trustedHosts[strings.ToLower(parsed.Hostname())]; !ok {
		return updateFailure("update_host_untrusted", "release URL host is outside the trusted update host policy")
	}
	return nil
}

type updateRelease struct {
	TagName string        `json:"tag_name"`
	HTMLURL string        `json:"html_url"`
	Assets  []updateAsset `json:"assets"`
}

type updateEnvironment struct {
	client               *http.Client
	metadataURL          string
	currentVersion       string
	checkOnly            bool
	readInstalledVersion func(context.Context, string) (string, error)
	executablePath       string
	homeDirectory        string
	operatingSystem      string
	architecture         string
	verifyManifest       func([]byte, string, string) error
	verifyPackage        func(context.Context, string, string) error
	installPackage       func(context.Context, string, string, string, *os.File) error
	installLinuxPackage  func(context.Context, string, string, string, string, *os.File) (string, error)
	recoverLinuxSkill    func(context.Context, string, string) error
	acquireInstallLock   func(context.Context, string) (*os.File, error)
	validateInstallPath  func(string) error
	verifyInstallation   func(context.Context, string, string) error
	removePackageRoot    func(string) error
	validateLock         func(*os.File) error
	closeLock            func(*os.File) error
	urlPolicy            updateURLPolicy
	releasePublicKey     ed25519.PublicKey
}

type updateError struct {
	code    string
	message string
	cause   error
}

func (e *updateError) Error() string {
	return e.message
}

func (e *updateError) ErrorCode() string {
	return e.code
}

func (e *updateError) Unwrap() error {
	return e.cause
}

func runUpdate(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	flags := newFlagSet("update", stderr)
	checkOnly := flags.Bool("check", false, "report whether a newer release exists without downloading or installing")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	environment, err := defaultUpdateEnvironment()
	if err != nil {
		return failCommand("update", *jsonOutput, err, stdout, stderr)
	}
	environment.checkOnly = *checkOnly
	return runUpdateWithEnvironment(ctx, *jsonOutput, environment, stdout, stderr)
}

func runUpdateWithEnvironment(
	ctx context.Context,
	jsonOutput bool,
	environment updateEnvironment,
	stdout io.Writer,
	stderr io.Writer,
) int {
	operationCtx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	reporter := newUpdateReporter(stdout, !jsonOutput, !jsonOutput && writerIsTerminal(stdout))
	if reporter.animated {
		writeFormat(stdout, "\n%s / update\n\n", reporter.paint("\x1b[1;36m", "MailCLI"))
	}
	result, err := performUpdate(operationCtx, environment, reporter)
	if err != nil {
		if result.FailedPhase != "" {
			if jsonOutput {
				return failCommandWithData("update", true, responseData{UpdateResult: &result}, err, stdout, stderr)
			}
			return failUpdateWithResult(result, err, stderr)
		}
		return failCommand("update", jsonOutput, err, stdout, stderr)
	}
	if jsonOutput {
		return writeSuccess(stdout, "update", responseData{UpdateResult: &result})
	}
	reporter.result(result)
	return 0
}

func failUpdateWithResult(result updateResult, err error, stderr io.Writer) int {
	writeLine(stderr, err)
	certainty := result.failureCertainty
	if certainty == "" {
		certainty = "unknown"
	}
	writeFormat(stderr,
		"update result: failed_phase=%s; binary_path=%q; target_version=%s; effect_certainty=%s\n",
		result.FailedPhase, result.BinaryPath, result.LatestVersion, certainty,
	)
	if certainty == "complete" {
		writeLine(stderr, "installed version was verified; recovery: run `mailcli version --json` to inspect the installed identity before any further update decision.")
	} else {
		writeLine(stderr, "installation outcome may be partial; recovery: run `mailcli version --json` to inspect the installed identity before considering another update. No rollback is claimed.")
	}
	return commandExitCode(err)
}

func defaultUpdateEnvironment() (updateEnvironment, error) {
	publicKey, err := parseReleasePublicKey(releaseauth.PublicKeyBase64)
	if err != nil {
		return updateEnvironment{}, contextualUpdateFailure("update_signature_invalid", "decode pinned release key", err)
	}
	executablePath, err := os.Executable()
	if err != nil {
		return updateEnvironment{}, contextualUpdateFailure("update_install_failed", "resolve installed MailCLI binary", err)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(executablePath); resolveErr == nil {
		executablePath = resolved
	}
	homeDirectory, err := os.UserHomeDir()
	if err != nil {
		return updateEnvironment{}, contextualUpdateFailure("update_install_failed", "resolve user home directory", err)
	}
	environment := updateEnvironment{
		// Per-request contexts bound each phase; the transport bounds the
		// connection setup and the wait for response headers.
		client: &http.Client{
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
				ForceAttemptHTTP2:     true,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
				IdleConnTimeout:       90 * time.Second,
				ExpectContinueTimeout: time.Second,
			},
			CheckRedirect: secureUpdateRedirect,
		},
		metadataURL: latestReleaseURL, currentVersion: version,
		readInstalledVersion: readInstalledBinaryVersion,
		executablePath:       executablePath, homeDirectory: homeDirectory,
		operatingSystem: runtime.GOOS, architecture: runtime.GOARCH,
		verifyInstallation: verifyInstalledBinary,
		urlPolicy:          githubUpdateURLPolicy(),
		releasePublicKey:   publicKey,
	}
	configurePlatformUpdateEnvironment(&environment)
	return environment, nil
}

func secureUpdateRedirect(request *http.Request, via []*http.Request) error {
	return secureUpdateRedirectWithPolicy(request, via, githubUpdateURLPolicy())
}

func secureUpdateRedirectWithPolicy(
	request *http.Request,
	via []*http.Request,
	policy updateURLPolicy,
) error {
	if len(via) >= maximumUpdateRedirects {
		return updateFailure("update_redirect_limit", "release download exceeded the maximum redirect count")
	}
	if request == nil || request.URL == nil {
		return updateFailure("update_redirect_invalid", "release download redirect is malformed")
	}
	return policy.validate(request.URL.String())
}

func supportsLinuxUpdateArchitecture(architecture string) bool {
	return architecture == "amd64" || architecture == "arm64"
}

func performUpdate(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
) (updateResult, error) {
	darwinARM64 := environment.operatingSystem == "darwin" && environment.architecture == "arm64"
	linuxNative := environment.operatingSystem == "linux" && supportsLinuxUpdateArchitecture(environment.architecture)
	if !darwinARM64 && !linuxNative {
		return updateResult{}, updateFailure(
			"update_unsupported_platform", "self-update requires macOS arm64 or Linux amd64/arm64",
		)
	}
	if linuxNative && (environment.verifyManifest == nil || environment.verifyPackage == nil || environment.installLinuxPackage == nil ||
		environment.acquireInstallLock == nil || environment.validateInstallPath == nil) {
		return updateResult{}, updateFailure("update_install_failed", "Linux update handlers are unavailable")
	}
	if linuxNative && !environment.checkOnly && environment.recoverLinuxSkill != nil {
		if err := environment.recoverLinuxSkill(ctx, environment.homeDirectory, environment.executablePath); err != nil {
			return updateResult{}, contextualUpdateFailure("update_install_failed", "recover the prior Linux Skill update", err)
		}
	}
	result, archive, err := prepareUpdate(ctx, environment, reporter)
	if err != nil {
		return updateResult{}, err
	}
	if archive == nil {
		return result, nil
	}
	return installUpdate(ctx, environment, reporter, result, archive)
}

func prepareUpdate(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
) (updateResult, []byte, error) {
	var release updateRelease
	if err := reporter.step("Checking for updates", func() error {
		var fetchErr error
		release, _, fetchErr = fetchLatestRelease(ctx, environment)
		return fetchErr
	}); err != nil {
		return updateResult{}, nil, err
	}
	latestVersion, comparison, err := compareReleaseVersions(environment.currentVersion, release.TagName)
	if err != nil {
		return updateResult{}, nil, err
	}
	result := updateResult{
		CurrentVersion: environment.currentVersion, LatestVersion: latestVersion,
		ReleaseURL: release.HTMLURL, BinaryPath: environment.executablePath,
	}
	if environment.checkOnly {
		available := comparison < 0
		if available && environment.operatingSystem == "linux" {
			archiveName := updateArchiveRoot(environment, latestVersion) + ".tar.gz"
			if _, _, _, err := validatedUpdateAssetURLs(environment, release, archiveName); err != nil {
				return updateResult{}, nil, err
			}
		}
		result.UpdateAvailable = &available
		return result, nil, nil
	}
	if comparison >= 0 {
		return result, nil, nil
	}
	archive, err := downloadUpdateAssets(
		ctx, environment, reporter, release, latestVersion,
	)
	if err != nil {
		return updateResult{}, nil, err
	}
	return result, archive, nil
}

func installUpdate(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
	result updateResult,
	archive []byte,
) (resultOut updateResult, resultErr error) {
	acquireLock := environment.acquireInstallLock
	if acquireLock == nil {
		acquireLock = acquireUpdateLock
	}
	installationLock, err := acquireLock(ctx, environment.homeDirectory)
	if err != nil {
		return updateResult{}, err
	}
	defer finishUpdateLock(environment, installationLock, &resultOut, &resultErr)
	return installUpdateWithLock(ctx, environment, reporter, result, archive, installationLock)
}

func installUpdateWithLock(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
	result updateResult,
	archive []byte,
	installationLock *os.File,
) (updateResult, error) {
	if environment.validateInstallPath != nil {
		if err := environment.validateInstallPath(environment.executablePath); err != nil {
			return updateResult{}, err
		}
	}
	installedVersion, err := environment.readInstalledVersion(ctx, environment.executablePath)
	if err != nil {
		return updateResult{}, contextualUpdateFailure("update_install_failed", "read installed version", errors.Join(ctx.Err(), err))
	}
	result.CurrentVersion = installedVersion
	_, installedComparison, err := compareReleaseVersions(installedVersion, result.LatestVersion)
	if err != nil {
		return updateResult{}, err
	}
	if installedComparison >= 0 {
		return result, nil
	}
	return installUpdateArchive(ctx, environment, reporter, result, archive, installationLock)
}

func installUpdateArchive(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
	result updateResult,
	archive []byte,
	installationLock *os.File,
) (updateResult, error) {
	outcome, err := installVerifiedArchive(
		ctx, environment, reporter, archive, result.LatestVersion, installationLock,
	)
	result.FailedPhase = outcome.failedPhase
	result.SkillStatus = outcome.skillStatus
	if outcome.verified {
		result.Updated = true
		result.failureCertainty = "complete"
	} else if outcome.attempted && outcome.failedPhase != "" {
		result.failureCertainty = "unknown"
	}
	if err != nil {
		if result.FailedPhase != "" {
			return result, err
		}
		return updateResult{}, err
	}
	return result, nil
}

func finishUpdateLock(
	environment updateEnvironment,
	installationLock *os.File,
	result *updateResult,
	resultErr *error,
) {
	validationErr := validateUpdateLockForEnvironment(environment, installationLock)
	closeErr := closeUpdateLockForEnvironment(environment, installationLock)
	if result.Updated && result.FailedPhase == "" {
		switch {
		case validationErr != nil:
			result.FailedPhase = updatePhaseLockValidation
		case closeErr != nil:
			result.FailedPhase = updatePhaseLockClose
		}
		if result.FailedPhase != "" {
			result.failureCertainty = "complete"
		}
	}
	*resultErr = errors.Join(*resultErr, validationErr, closeErr)
}

func downloadUpdateAssets(
	ctx context.Context,
	environment updateEnvironment,
	reporter *updateReporter,
	release updateRelease,
	latestVersion string,
) ([]byte, error) {
	archiveName := updateArchiveRoot(environment, latestVersion) + ".tar.gz"
	archiveURL, checksumURL, signatureURL, err := validatedUpdateAssetURLs(environment, release, archiveName)
	if err != nil {
		return nil, err
	}
	checksums, _, err := downloadAndVerifyUpdateManifest(ctx, environment, checksumURL, signatureURL, reporter)
	if err != nil {
		return nil, err
	}
	if environment.verifyManifest != nil {
		if err := environment.verifyManifest(checksums, latestVersion, archiveName); err != nil {
			return nil, err
		}
	}
	return downloadAndVerifyUpdateArchive(ctx, environment, archiveURL, archiveName, latestVersion, checksums, reporter)
}

func validatedUpdateAssetURLs(
	environment updateEnvironment,
	release updateRelease,
	archiveName string,
) (string, string, string, error) {
	archiveURL, checksumURL, signatureURL, err := releaseAssetURLs(release.Assets, archiveName)
	if err != nil {
		return "", "", "", err
	}
	for _, asset := range []struct {
		name string
		url  string
	}{
		{name: "archive", url: archiveURL},
		{name: "checksum", url: checksumURL},
		{name: "signature", url: signatureURL},
	} {
		if err := environment.urlPolicy.validate(asset.url); err != nil {
			return "", "", "", contextualUpdateFailure(
				"update_package_invalid", "invalid release "+asset.name+" URL", err,
			)
		}
	}
	return archiveURL, checksumURL, signatureURL, nil
}

func downloadAndVerifyUpdateManifest(
	ctx context.Context,
	environment updateEnvironment,
	checksumURL string,
	signatureURL string,
	reporter *updateReporter,
) ([]byte, []byte, error) {
	checksums, err := downloadUpdateResource(ctx, environment.client, checksumURL, maximumChecksumFile, assetFetchLimits)
	if err != nil {
		return nil, nil, contextualUpdateFailure("update_download_failed", "download release checksums", err)
	}
	signature, err := downloadUpdateResource(ctx, environment.client, signatureURL, maximumSignatureFile, assetFetchLimits)
	if err != nil {
		return nil, nil, contextualUpdateFailure("update_download_failed", "download release signature", err)
	}
	if err := reporter.step("Verifying release signature", func() error {
		return verifyReleaseSignature(checksums, signature, environment.releasePublicKey)
	}); err != nil {
		return nil, nil, err
	}
	return checksums, signature, nil
}

func downloadAndVerifyUpdateArchive(
	ctx context.Context,
	environment updateEnvironment,
	archiveURL string,
	archiveName string,
	latestVersion string,
	checksums []byte,
	reporter *updateReporter,
) ([]byte, error) {
	var archive []byte
	if err := reporter.step("Downloading mailcli "+latestVersion, func() error {
		var downloadErr error
		archive, downloadErr = downloadUpdateResource(ctx, environment.client, archiveURL, maximumReleaseArchive, assetFetchLimits)
		return downloadErr
	}); err != nil {
		return nil, contextualUpdateFailure("update_download_failed", "download release archive", err)
	}
	if err := reporter.step("Verifying release checksum", func() error {
		return verifyReleaseChecksum(archiveName, archive, checksums)
	}); err != nil {
		return nil, err
	}
	return archive, nil
}

func contextualUpdateFailure(fallbackCode string, context string, err error) error {
	code, message := fallbackCode, err.Error()
	if typed, ok := errors.AsType[*updateError](err); ok {
		if typed.code != "" {
			code = typed.code
		}
		message = typed.message
	}
	return &updateError{code: code, message: fmt.Sprintf("%s: %s", context, message), cause: err}
}

func sanitizeUpdateRequestError(err error) error {
	if typed, ok := errors.AsType[*updateError](err); ok {
		return &updateError{code: typed.code, message: typed.message, cause: err}
	}
	message := "release request failed"
	if errors.Is(err, context.Canceled) {
		message = context.Canceled.Error()
	} else if errors.Is(err, context.DeadlineExceeded) {
		message = context.DeadlineExceeded.Error()
	}
	return &updateError{message: message, cause: err}
}

func updateFailure(code string, format string, values ...any) error {
	return &updateError{code: code, message: fmt.Sprintf(format, values...)}
}
