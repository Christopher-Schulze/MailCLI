package mailstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
)

func TestRawHeaderBlockAllocatesAboutItsSize(t *testing.T) {
	source := strings.Repeat("X-Trace: "+strings.Repeat("v", 60)+"\r\n", (maximumHeaderBytes-2)/71) + "\r\n"
	parsed, err := readRawHeaders(strings.NewReader(source + "body"))
	if err != nil || parsed != source {
		t.Fatalf("readRawHeaders() length = %d, error = %v; want %d", len(parsed), err, len(source))
	}
	allocated := averageAllocatedBytes(t, func() {
		if _, err := readRawHeaders(strings.NewReader(source)); err != nil {
			t.Fatal(err)
		}
	})
	if limit := 1.2 * (1 << 20); allocated >= limit {
		t.Fatalf("readRawHeaders on a %d-byte block allocates %.0f bytes, want below %.0f", len(source), allocated, limit)
	}
}

func TestChunkedTextPartAllocatesAboutTwiceItsSize(t *testing.T) {
	const size = 4 << 20
	body := bytes.Repeat([]byte("x"), size)
	got, truncated, err := readBoundedPartContext(t.Context(), bytes.NewReader(body), maximumTextPartBytes, 0, false, false)
	if err != nil || truncated || !bytes.Equal(got, body) {
		t.Fatalf("readBoundedPartContext() length = %d, truncated %t, error %v", len(got), truncated, err)
	}
	allocated := averageAllocatedBytes(t, func() {
		if _, _, err := readBoundedPartContext(t.Context(), bytes.NewReader(body), maximumTextPartBytes, 0, false, false); err != nil {
			t.Fatal(err)
		}
	})
	if limit := 2.5 * size; allocated >= limit {
		t.Fatalf("a %d-byte text part allocates %.0f bytes, want below %.0f", size, allocated, limit)
	}
}

func TestChunkedTextPartKeepsBytesBeforeAnError(t *testing.T) {
	failure := errors.New("source failed")
	source := io.MultiReader(strings.NewReader(strings.Repeat("y", 3*mimeTextFirstChunkBytes)), &failingReader{err: failure})
	got, truncated, err := readBoundedPartContext(t.Context(), source, maximumTextPartBytes, 0, false, false)
	if !errors.Is(err, failure) || truncated || string(got) != strings.Repeat("y", 3*mimeTextFirstChunkBytes) {
		t.Fatalf("readBoundedPartContext() length = %d, truncated %t, error %v", len(got), truncated, err)
	}
	got, truncated, err = readBoundedPartContext(t.Context(), strings.NewReader("abcdef"), 4, 0, false, false)
	if err != nil || !truncated || string(got) != "abcd" {
		t.Fatalf("truncated part = %q, truncated %t, error %v", got, truncated, err)
	}
}

func TestMIMECancellationCloseStartsNoGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		closer := &closeCountingReader{}
		before := runtime.NumGoroutine()
		stop := closeMIMEReaderOnCancel(ctx, closer)
		if during := runtime.NumGoroutine(); during != before {
			t.Fatalf("goroutines during parse = %d, want %d", during, before)
		}
		stop()
		cancel()
		synctest.Wait()
		if closer.closes != 0 {
			t.Fatalf("reader closed %d times after a completed parse", closer.closes)
		}
		ctx, cancel = context.WithCancel(t.Context())
		stop = closeMIMEReaderOnCancel(ctx, closer)
		cancel()
		synctest.Wait()
		stop()
		if closer.closes != 1 {
			t.Fatalf("reader closed %d times on cancellation, want 1", closer.closes)
		}
	})
}

type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }

type closeCountingReader struct{ closes int }

func (r *closeCountingReader) Read([]byte) (int, error) { return 0, io.EOF }

func (r *closeCountingReader) Close() error {
	r.closes++
	return nil
}

func averageAllocatedBytes(t *testing.T, run func()) float64 {
	t.Helper()
	const runs = 5
	run()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		run()
	}
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / runs
}
