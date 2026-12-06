package cli

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// pacedBody delivers one byte after each gap and honors the request context
// the way a real transport body does.
type pacedBody struct {
	ctx  context.Context
	gaps []time.Duration
}

func (b *pacedBody) Read(buffer []byte) (int, error) {
	if len(b.gaps) == 0 {
		return 0, io.EOF
	}
	select {
	case <-time.After(b.gaps[0]):
	case <-b.ctx.Done():
		return 0, b.ctx.Err()
	}
	b.gaps = b.gaps[1:]
	buffer[0] = 'x'
	return 1, nil
}

func (b *pacedBody) Close() error { return nil }

func pacedClient(gaps ...time.Duration) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{}, ContentLength: -1,
			Body: &pacedBody{ctx: request.Context(), gaps: append([]time.Duration(nil), gaps...)},
		}, nil
	})}
}

func statusClient(status int, header http.Header) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status, Status: strconv.Itoa(status) + " " + http.StatusText(status), Header: header,
			ContentLength: 0, Body: io.NopCloser(strings.NewReader("")),
		}, nil
	})}
}

func TestUpdateFetchLimitsSeparateStallsFromSlowProgress(t *testing.T) {
	t.Run("stalled metadata ends at the metadata limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				<-request.Context().Done()
				return nil, request.Context().Err()
			})}
			start := time.Now()
			_, err := downloadUpdateResource(context.Background(), client, "https://example.test/latest", 1024, metadataFetchLimits)
			if err == nil || time.Since(start) != metadataFetchLimits.total {
				t.Fatalf("stalled metadata error = %v after %v, want failure after %v", err, time.Since(start), metadataFetchLimits.total)
			}
		})
	})
	t.Run("slow steady download completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			gaps := make([]time.Duration, 12)
			for index := range gaps {
				gaps[index] = assetFetchLimits.stall - time.Second
			}
			payload, err := downloadUpdateResource(context.Background(), pacedClient(gaps...), "https://example.test/archive", 1024, assetFetchLimits)
			if err != nil || len(payload) != len(gaps) {
				t.Fatalf("slow download = %d bytes, error = %v", len(payload), err)
			}
		})
	})
	t.Run("stalled download ends at the stall limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			_, err := downloadUpdateResource(context.Background(), pacedClient(time.Second, time.Second, time.Hour), "https://example.test/archive", 1024, assetFetchLimits)
			elapsed := time.Since(start)
			if err == nil || !strings.Contains(err.Error(), "made no progress for 30 seconds") || elapsed != 2*time.Second+assetFetchLimits.stall {
				t.Fatalf("stalled download error = %v after %v", err, elapsed)
			}
			if code := errorCode(contextualUpdateFailure("update_download_failed", "download release archive", err)); code != "update_download_failed" {
				t.Fatalf("stalled download code = %q", code)
			}
		})
	})
}

func TestUpdateRateLimitTellsTheAgentHowLongToWait(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		header func() http.Header
		code   string
		wait   int
	}{
		{name: "429 with Retry-After", status: http.StatusTooManyRequests, header: func() http.Header { return http.Header{"Retry-After": {"30"}} }, code: "update_rate_limited", wait: 30},
		{name: "403 with exhausted quota", status: http.StatusForbidden, header: func() http.Header {
			return http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {strconv.FormatInt(time.Now().Add(120*time.Second).Unix(), 10)}}
		}, code: "update_rate_limited", wait: 120},
		{name: "429 with an excessive wait", status: http.StatusTooManyRequests, header: func() http.Header { return http.Header{"Retry-After": {"86400"}} }, code: "update_rate_limited", wait: int(maximumRateLimitWait / time.Second)},
		{name: "plain 403", status: http.StatusForbidden, header: func() http.Header { return http.Header{} }, code: "update_check_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, err := downloadUpdateResource(context.Background(), statusClient(test.status, test.header()), "https://example.test/latest", 1024, metadataFetchLimits)
				err = contextualUpdateFailure("update_check_failed", "check latest GitHub release", err)
				failure := newErrorData("update", responseData{}, err)
				next := failureNextAction(failure, nil)
				if failure.Code != test.code {
					t.Fatalf("code = %q, want %q (error %v)", failure.Code, test.code, err)
				}
				if test.wait == 0 {
					if next.WaitSeconds > 1 {
						t.Fatalf("plain failure wait = %d", next.WaitSeconds)
					}
					return
				}
				if next.Do != "retry" || next.WaitSeconds != test.wait {
					t.Fatalf("next = %+v, want retry after %d seconds", next, test.wait)
				}
			})
		})
	}
}
