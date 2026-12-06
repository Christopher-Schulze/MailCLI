package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// updateFetchLimits bounds one release request. A positive total caps the
// whole request; a positive stall caps the time without body progress once
// the response started, so a slow but progressing download is never cut off.
type updateFetchLimits struct {
	total time.Duration
	stall time.Duration
}

var (
	metadataFetchLimits = updateFetchLimits{total: 20 * time.Second}
	assetFetchLimits    = updateFetchLimits{stall: 30 * time.Second}
)

const (
	defaultRateLimitWait = time.Minute
	maximumRateLimitWait = 15 * time.Minute
)

var errUpdateDownloadStalled = errors.New("release download made no progress")

// updateRateLimit is the release host's request to wait before retrying.
type updateRateLimit struct {
	wait time.Duration
}

func (l *updateRateLimit) Error() string {
	return fmt.Sprintf("release host rate limit; retry after %d seconds", l.RetryAfterSeconds())
}

func (l *updateRateLimit) RetryAfterSeconds() int {
	return int(l.wait / time.Second)
}

// releaseRateLimit reports a 429, or a 403 that carries GitHub's rate-limit
// evidence, with the advertised wait capped to maximumRateLimitWait. A 403
// without that evidence is an ordinary failure.
func releaseRateLimit(response *http.Response, now time.Time) (*updateRateLimit, bool) {
	retryAfter := strings.TrimSpace(response.Header.Get("Retry-After"))
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
	case response.StatusCode == http.StatusForbidden &&
		(retryAfter != "" || strings.TrimSpace(response.Header.Get("X-RateLimit-Remaining")) == "0"):
	default:
		return nil, false
	}
	wait := defaultRateLimitWait
	if seconds, err := strconv.ParseInt(retryAfter, 10, 64); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(retryAfter); err == nil {
		wait = at.Sub(now)
	} else if reset, err := strconv.ParseInt(strings.TrimSpace(response.Header.Get("X-RateLimit-Reset")), 10, 64); err == nil {
		wait = time.Unix(reset, 0).Sub(now)
	}
	return &updateRateLimit{wait: min(max(wait.Round(time.Second), time.Second), maximumRateLimitWait)}, true
}

// progressReader rearms the stall timer whenever the body delivers bytes.
type progressReader struct {
	reader io.Reader
	timer  *time.Timer
	stall  time.Duration
}

func (r *progressReader) Read(buffer []byte) (int, error) {
	count, err := r.reader.Read(buffer)
	if count > 0 {
		r.timer.Reset(r.stall)
	}
	return count, err
}

func updateArchiveRoot(environment updateEnvironment, releaseVersion string) string {
	return fmt.Sprintf("mailcli_%s_%s_%s", releaseVersion, environment.operatingSystem, environment.architecture)
}

func fetchLatestRelease(ctx context.Context, environment updateEnvironment) (updateRelease, []byte, error) {
	if err := environment.urlPolicy.validate(environment.metadataURL); err != nil {
		return updateRelease{}, nil, contextualUpdateFailure("update_check_failed", "invalid release metadata URL", err)
	}
	payload, err := downloadUpdateResource(
		ctx, environment.client, environment.metadataURL, maximumReleaseMetadata, metadataFetchLimits,
	)
	if err != nil {
		return updateRelease{}, nil, contextualUpdateFailure("update_check_failed", "check latest GitHub release", err)
	}
	var release updateRelease
	if err := json.Unmarshal(payload, &release); err != nil {
		return updateRelease{}, nil, contextualUpdateFailure("update_package_invalid", "decode latest GitHub release", err)
	}
	if release.TagName == "" || release.HTMLURL == "" {
		return updateRelease{}, nil, updateFailure("update_package_invalid", "latest GitHub release metadata is incomplete")
	}
	if err := environment.urlPolicy.validate(release.HTMLURL); err != nil {
		return updateRelease{}, nil, contextualUpdateFailure("update_check_failed", "invalid release page URL", err)
	}
	return release, payload, nil
}

func compareReleaseVersions(current string, releaseTag string) (string, int, error) {
	currentParts, _, err := parseReleaseVersion(current)
	if err != nil {
		return "", 0, contextualUpdateFailure("update_package_invalid", "installed version is invalid", err)
	}
	releaseParts, normalizedRelease, err := parseReleaseVersion(releaseTag)
	if err != nil {
		return "", 0, contextualUpdateFailure("update_package_invalid", "latest release version is invalid", err)
	}
	for index := range currentParts {
		if currentParts[index] > releaseParts[index] {
			return normalizedRelease, 1, nil
		}
		if currentParts[index] < releaseParts[index] {
			return normalizedRelease, -1, nil
		}
	}
	return normalizedRelease, 0, nil
}

func parseReleaseVersion(value string) ([3]int, string, error) {
	value = strings.TrimPrefix(strings.TrimSpace(value), "v")
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return [3]int{}, "", fmt.Errorf("expected MAJOR.MINOR.PATCH, got %q", value)
	}
	var parsed [3]int
	for index, part := range parts {
		if part == "" || (len(part) > 1 && strings.HasPrefix(part, "0")) {
			return [3]int{}, "", fmt.Errorf("invalid numeric component %q", part)
		}
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return [3]int{}, "", fmt.Errorf("invalid numeric component %q", part)
			}
		}
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 {
			return [3]int{}, "", fmt.Errorf("invalid numeric component %q", part)
		}
		parsed[index] = number
	}
	return parsed, value, nil
}

func releaseAssetURLs(assets []updateAsset, archiveName string) (string, string, string, error) {
	var archiveURL string
	var checksumURL string
	var signatureURL string
	for _, asset := range assets {
		switch asset.Name {
		case archiveName:
			if archiveURL != "" {
				return "", "", "", updateFailure("update_package_invalid", "release contains duplicate %s assets", archiveName)
			}
			archiveURL = asset.DownloadURL
		case "SHA256SUMS":
			if checksumURL != "" {
				return "", "", "", updateFailure("update_package_invalid", "release contains duplicate SHA256SUMS assets")
			}
			checksumURL = asset.DownloadURL
		case "SHA256SUMS.sig":
			if signatureURL != "" {
				return "", "", "", updateFailure("update_package_invalid", "release contains duplicate SHA256SUMS.sig assets")
			}
			signatureURL = asset.DownloadURL
		}
	}
	if archiveURL == "" || checksumURL == "" || signatureURL == "" {
		return "", "", "", updateFailure(
			"update_package_missing", "latest release is missing %s, SHA256SUMS, or SHA256SUMS.sig", archiveName,
		)
	}
	return archiveURL, checksumURL, signatureURL, nil
}

func downloadUpdateResource(
	ctx context.Context,
	client *http.Client,
	resourceURL string,
	maximumBytes int64,
	limits updateFetchLimits,
) ([]byte, error) {
	if limits.total > 0 {
		var cancelTotal context.CancelFunc
		ctx, cancelTotal = context.WithTimeout(ctx, limits.total)
		defer cancelTotal()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return nil, sanitizeUpdateRequestError(err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "MailCLI/"+version)
	response, err := client.Do(request)
	if err != nil {
		return nil, sanitizeUpdateRequestError(err)
	}
	if limit, limited := releaseRateLimit(response, time.Now()); limited {
		closeErr := response.Body.Close()
		return nil, errors.Join(&updateError{code: "update_rate_limited", message: limit.Error(), cause: limit}, closeErr)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		closeErr := response.Body.Close()
		return nil, errors.Join(fmt.Errorf("HTTP %s", response.Status), closeErr)
	}
	if response.ContentLength > maximumBytes {
		closeErr := response.Body.Close()
		return nil, errors.Join(updateFailure("update_package_invalid", "response exceeds %d bytes", maximumBytes), closeErr)
	}
	var body io.Reader = response.Body
	if limits.stall > 0 {
		timer := time.AfterFunc(limits.stall, func() { cancel(errUpdateDownloadStalled) })
		defer timer.Stop()
		body = &progressReader{reader: response.Body, timer: timer, stall: limits.stall}
	}
	payload, readErr := io.ReadAll(io.LimitReader(body, maximumBytes+1))
	closeErr := response.Body.Close()
	if readErr != nil && errors.Is(context.Cause(ctx), errUpdateDownloadStalled) {
		return nil, &updateError{
			message: fmt.Sprintf("%s for %d seconds", errUpdateDownloadStalled, int(limits.stall/time.Second)),
			cause:   errors.Join(errUpdateDownloadStalled, readErr),
		}
	}
	if readErr != nil || closeErr != nil {
		return nil, sanitizeUpdateRequestError(errors.Join(readErr, closeErr))
	}
	if int64(len(payload)) > maximumBytes {
		return nil, updateFailure("update_package_invalid", "response exceeds %d bytes", maximumBytes)
	}
	return payload, nil
}
