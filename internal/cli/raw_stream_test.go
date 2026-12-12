package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"mailcli/internal/mail"
)

// streamJSONString escapes content through jsonStringStream in chunks cut at
// the given offsets.
func streamJSONString(content []byte, cuts []int) ([]byte, bool) {
	var stream jsonStringStream
	var escaped []byte
	valid := true
	previous := 0
	for _, cut := range append(cuts, len(content)) {
		cut = min(max(cut, previous), len(content))
		chunk, chunkValid := stream.write(content[previous:cut])
		escaped = append(escaped, chunk...)
		valid = valid && chunkValid
		previous = cut
	}
	return escaped, valid && stream.complete()
}

func FuzzJSONStringStreamMatchesEncoder(f *testing.F) {
	for _, seed := range []string{
		"", "plain ascii", "Subject: Jörg \U0001F30D\r\n\r\n李  �",
		"<a>&\"\\\x00\x01\x1f\x7f\b\f\n\r\t", "\xff", "\xe2\x80", "\xe2\x80\xa8", "\xf0\x9f\x8c", "\xc0\xaf", "\xed\xa0\x80",
	} {
		f.Add([]byte(seed), uint8(1), uint8(2))
	}
	f.Fuzz(func(t *testing.T, content []byte, first, second uint8) {
		cuts := []int{int(first) % (len(content) + 1), int(first)%(len(content)+1) + int(second)%4}
		escaped, valid := streamJSONString(content, cuts)
		if valid != utf8.Valid(content) {
			t.Fatalf("stream validity = %v for %q split at %v", valid, content, cuts)
		}
		if !valid {
			return
		}
		want, err := marshalCLIJSON(string(content))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(escaped, want[1:len(want)-1]) {
			t.Fatalf("stream escaped %q as %q, encoder %q", content, escaped, want)
		}
	})
}

// runRawJSON runs messages raw --json through a JSONOutput as the process does.
func runRawJSON(t *testing.T, raw string, destination *bytes.Buffer, extra ...string) (int, string) {
	t.Helper()
	output := NewJSONOutput(destination)
	var stderr bytes.Buffer
	args := append([]string{"messages", "raw", "--ref", "msg_ref", "--json"}, extra...)
	code := Run(context.Background(), mail.NewService(&projectionGateway{raw: raw}), args, output, &stderr)
	return output.Finalize(args, code, nil, &stderr), stderr.String()
}

func canonicalRawEnvelope(t *testing.T, raw string) []byte {
	t.Helper()
	options := outputOptions{target: projectionTargetRaw, view: outputViewFull}
	want, err := marshalEnvelope(envelope{
		SchemaVersion: schemaVersion, OK: true, Command: "messages.raw",
		Data: dataForProjection(responseData{RawSource: &raw}, options, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	return want
}

func TestStreamedRawJSONMatchesCanonicalEnvelope(t *testing.T) {
	for name, raw := range map[string]string{
		"ascii":       strings.Repeat("Received: from example\r\n", 8000),
		"utf8":        strings.Repeat("Jörg \U0001F30D 李  � ", 9000),
		"crlf":        strings.Repeat("\r\n", 70000),
		"controls":    strings.Repeat("<a>&\"\\\x00\x01\x1f\x7f\t", 9000),
		"memory-edge": strings.Repeat("x", rawSpoolMemoryCeiling),
		"spill-edge":  strings.Repeat("x", rawSpoolMemoryCeiling+1),
		"spilled":     strings.Repeat("Jörg \U0001F30D <&> \"\\\x00\r\n", 70000),
	} {
		var destination bytes.Buffer
		code, stderr := runRawJSON(t, raw, &destination, "--max-bytes", strconv.FormatInt(maximumJSONOutputBytes, 10))
		if code != 0 || stderr != "" || !bytes.Equal(destination.Bytes(), canonicalRawEnvelope(t, raw)) {
			t.Fatalf("%s: code=%d stderr=%q, output differs from the canonical envelope (%d bytes)", name, code, stderr, destination.Len())
		}
	}
}

func TestStreamedRawJSONBudgetIsExact(t *testing.T) {
	raw := strings.Repeat("<a>&李\n\x00 \\\"", 10000)
	want := canonicalRawEnvelope(t, raw)
	for _, delta := range []int{-1, 0, 1} {
		var destination bytes.Buffer
		code, stderr := runRawJSON(t, raw, &destination, "--max-bytes", strconv.Itoa(len(want)+delta))
		if delta >= 0 {
			if code != 0 || stderr != "" || !bytes.Equal(destination.Bytes(), want) {
				t.Fatalf("boundary %d: code=%d stderr=%q bytes=%d want %d", delta, code, stderr, destination.Len(), len(want))
			}
			continue
		}
		var refused envelope
		if err := json.Unmarshal(destination.Bytes(), &refused); err != nil || code != 1 || refused.Error == nil ||
			refused.Error.Code != "output_too_large" || refused.Data.RequiredBytes == nil || *refused.Data.RequiredBytes != int64(len(want)) ||
			refused.Data.Measured != string(outputSizeExact) || refused.Data.RawSource != nil {
			t.Fatalf("refusal: code=%d error=%v output=%.300s", code, err, destination.Bytes())
		}
	}
}

// The source passes the default limit long before its invalid tail, so the
// spool is only counting when the invalid bytes arrive; validity still wins
// over the size refusal.
func TestLargeInvalidRawSourceIsRefusedBeforeOutput(t *testing.T) {
	raw := strings.Repeat("x", 3*rawSpoolMemoryCeiling) + "\xe2\x80"
	var destination bytes.Buffer
	code, _ := runRawJSON(t, raw, &destination)
	var response envelope
	if err := json.Unmarshal(destination.Bytes(), &response); err != nil || code != 1 || response.Error == nil ||
		response.Error.Code != "raw_source_invalid_utf8" || response.Data.RawSource != nil {
		t.Fatalf("invalid large source: code=%d error=%v output=%.300s", code, err, destination.Bytes())
	}
}

// countRawSpoolFiles counts the spool files created while the test runs.
func countRawSpoolFiles(t *testing.T) *int {
	t.Helper()
	created := new(int)
	original := createRawSpoolFile
	createRawSpoolFile = func() (*os.File, error) {
		*created++
		return original()
	}
	t.Cleanup(func() { createRawSpoolFile = original })
	return created
}

// A source past the output limit is refused for its exact encoded size
// without a temporary file: below the memory ceiling, past it with the
// default limit, and after a file already existed under a higher limit.
func TestOversizedRawSourceIsCountedWithoutSpoolFile(t *testing.T) {
	escapes := strings.Repeat("<\"\\\x01 ü>", (3<<20)/12)
	for _, test := range []struct {
		name  string
		raw   string
		limit int64
		files int
	}{
		{"below the memory ceiling", escapes[:600<<10], 512 << 10, 0},
		{"past the default limit", escapes, defaultJSONOutputBytes, 0},
		{"after a spilled prefix", escapes, 3 << 20, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			created := countRawSpoolFiles(t)
			var destination bytes.Buffer
			code, stderr := runRawJSON(t, test.raw, &destination, "--max-bytes", strconv.FormatInt(test.limit, 10))
			var refused envelope
			if err := json.Unmarshal(destination.Bytes(), &refused); err != nil || code != 1 || stderr != "" || refused.Error == nil ||
				refused.Error.Code != "output_too_large" || refused.Data.RequiredBytes == nil ||
				*refused.Data.RequiredBytes != int64(len(canonicalRawEnvelope(t, test.raw))) ||
				refused.Data.Measured != string(outputSizeExact) || refused.Data.RawSource != nil {
				t.Fatalf("refusal: code=%d stderr=%q error=%v output=%.300s", code, stderr, err, destination.Bytes())
			}
			if *created != test.files {
				t.Fatalf("spool files = %d, want %d", *created, test.files)
			}
		})
	}
}

// An 8 MiB source streams through fixed buffers instead of the source string
// plus a buffered response.
func TestStreamedRawJSONAllocatesFixedBuffers(t *testing.T) {
	raw := strings.Repeat("Line of a large message body <&> ü\r\n", (8<<20)/39)
	want := canonicalRawEnvelope(t, raw)
	var destination bytes.Buffer
	destination.Grow(len(want) + 1)
	limit := strconv.FormatInt(maximumJSONOutputBytes, 10)
	if code, stderr := runRawJSON(t, raw, &destination, "--max-bytes", limit); code != 0 || stderr != "" || !bytes.Equal(destination.Bytes(), want) {
		t.Fatalf("warm-up run: code=%d stderr=%q", code, stderr)
	}
	allocated := allocatedBytes(func() {
		destination.Reset()
		if code, _ := runRawJSON(t, raw, &destination, "--max-bytes", limit); code != 0 {
			t.Errorf("streamed run exit %d", code)
		}
	})
	// The streaming buffers stay below 1 MiB; the memory spool's doubling
	// growth up to rawSpoolMemoryCeiling before the spill adds at most twice
	// that ceiling. A race-instrumented binary allocates beyond that on its
	// own, so only an uninstrumented run checks the bound.
	if bound := int64(1<<20 + 2*rawSpoolMemoryCeiling); !raceDetectorEnabled && int64(allocated) > bound {
		t.Fatalf("streaming an %d-byte source allocated %d bytes, want at most %d", len(raw), allocated, bound)
	}
}

type failAfterWriter struct {
	remaining int
	written   bytes.Buffer
}

func (w *failAfterWriter) Write(payload []byte) (int, error) {
	if len(payload) > w.remaining {
		w.written.Write(payload[:w.remaining])
		count := w.remaining
		w.remaining = 0
		return count, errors.New("stdout closed")
	}
	w.remaining -= len(payload)
	return w.written.Write(payload)
}

func TestStreamedRawJSONFailureAfterFirstByteIsNotASuccess(t *testing.T) {
	raw := strings.Repeat("y", 4*rawSpoolMemoryCeiling)
	destination := &failAfterWriter{remaining: 200 << 10}
	output := NewJSONOutput(destination)
	var stderr bytes.Buffer
	args := []string{"messages", "raw", "--ref", "msg_ref", "--max-bytes", strconv.FormatInt(maximumJSONOutputBytes, 10), "--json"}
	code := output.Finalize(args, Run(context.Background(), mail.NewService(&projectionGateway{raw: raw}), args, output, &stderr), nil, &stderr)
	if code != 1 || destination.written.Len() != 200<<10 || json.Valid(destination.written.Bytes()) ||
		!strings.Contains(stderr.String(), "JSON output stopped after 204800 of") {
		t.Fatalf("mid-stream failure: code=%d written=%d stderr=%q", code, destination.written.Len(), stderr.String())
	}
}

func TestStreamedRawJSONReportsTeardownFailureOnStderr(t *testing.T) {
	raw := strings.Repeat("z", 2*rawSpoolMemoryCeiling)
	var destination bytes.Buffer
	output := NewJSONOutput(&destination)
	var stderr bytes.Buffer
	args := []string{"messages", "raw", "--ref", "msg_ref", "--max-bytes", strconv.FormatInt(maximumJSONOutputBytes, 10), "--json"}
	code := Run(context.Background(), mail.NewService(&projectionGateway{raw: raw}), args, output, &stderr)
	if final := output.Finalize(args, code, errors.New("close failed"), &stderr); final != 1 ||
		!bytes.Equal(destination.Bytes(), canonicalRawEnvelope(t, raw)) || stderr.String() != "close Mail resources: close failed\n" {
		t.Fatalf("teardown after stream: code=%d stderr=%q", final, stderr.String())
	}
}

func TestStreamRawEnvelopeStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var destination bytes.Buffer
	err := streamRawEnvelope(ctx, &destination, []byte(`{"a":"`), []byte(`"}`), strings.NewReader("content"))
	if !errors.Is(err, context.Canceled) || json.Valid(destination.Bytes()) {
		t.Fatalf("canceled stream: err=%v output=%q", err, destination.Bytes())
	}
}
