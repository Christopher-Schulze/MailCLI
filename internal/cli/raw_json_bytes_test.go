package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

func rawByteTestRefs(t *testing.T) []string {
	t.Helper()
	server, err := mailref.EncodeServer(mailref.Server{AccountID: "account", MailboxPath: []string{"INBOX"}, UIDValidity: 7, UID: 42})
	if err != nil {
		t.Fatal(err)
	}
	return []string{"msg_ref", server}
}

func TestRawJSONRejectsInvalidUTF8WithoutRepair(t *testing.T) {
	for _, ref := range rawByteTestRefs(t) {
		for _, body := range []string{"\xff", "\xc0\xaf", "\xed\xa0\x80", "\xe2\x82", "\x80"} {
			t.Run(ref+"/"+body, func(t *testing.T) {
				raw := "Subject: private source\r\n\r\n" + body
				code, output, stderr := runProjectionCommand(t, &projectionGateway{raw: raw}, "messages", "raw", "--ref", ref, "--json")
				var response envelope
				if err := json.Unmarshal([]byte(output), &response); err != nil {
					t.Fatal(err)
				}
				if code != 1 || stderr != "" || response.OK || response.Error == nil || response.Error.Code != "raw_source_invalid_utf8" || response.Data.RawSource != nil {
					t.Fatalf("invalid raw bytes silently repaired: code=%d, output=%s, stderr=%s", code, output, stderr)
				}
				if response.Error.Guidance.EffectCertainty != mail.EffectNone || response.Error.Guidance.ReplayAllowed || response.Next == nil || response.Next.Do != "fix_input" || !strings.Contains(response.Error.Guidance.Recovery.Instruction, "messages raw --ref REF --human") || !strings.Contains(response.Error.Guidance.Recovery.Instruction, "--export") || strings.Contains(output, "private source") {
					t.Fatalf("refusal lacks byte-preserving recovery: %s", output)
				}
			})
		}
	}
}

func TestRawJSONRoundTripsValidUTF8Exactly(t *testing.T) {
	for _, ref := range rawByteTestRefs(t) {
		for _, raw := range []string{"", "Subject: Jörg 🌍\r\n\r\n李\u2028\u2029�", "Content-Type: text/plain\r\n\r\n\x00\t\n"} {
			code, output, stderr := runProjectionCommand(t, &projectionGateway{raw: raw}, "messages", "raw", "--ref", ref, "--json")
			var response envelope
			if err := json.Unmarshal([]byte(output), &response); err != nil || code != 0 || stderr != "" || response.Data.RawSource == nil || *response.Data.RawSource != raw {
				t.Fatalf("valid UTF-8 source changed: error=%v, code=%d, output=%s", err, code, output)
			}
		}
	}
}

type shortRawStringWriter struct{ bytes.Buffer }

func (w *shortRawStringWriter) WriteString(s string) (int, error) {
	return w.Buffer.WriteString(s[:len(s)/2])
}
func TestRawCountingWriterForwardsStringsAndErrors(t *testing.T) {
	var dest shortRawStringWriter
	track := &errorTrackingWriter{writer: &dest}
	counter := &countingWriter{writer: track}
	n, err := io.WriteString(counter, "abcdef")
	if n != 3 || !errors.Is(err, io.ErrShortWrite) || counter.written != 3 || dest.String() != "abc" {
		t.Fatalf("write: %d %v %d %q", n, err, counter.written, dest.String())
	}
	if _, err := counter.Write([]byte("!")); err != nil || counter.written != 4 || !errors.Is(track.err, io.ErrShortWrite) {
		t.Fatalf("sticky failure: %v %v %d", err, track.err, counter.written)
	}
}

func TestLargeRawResponseBudgetMatchesCanonicalEnvelope(t *testing.T) {
	for _, raw := range []string{strings.Repeat("x", 65536), strings.Repeat("<a>&李\n\x00\u2028\\\"", 10000)} {
		data := responseData{RawSource: &raw}
		options := outputOptions{target: projectionTargetRaw, maxBytes: 1 << 24}
		projected := dataForProjection(data, options, false)
		want, err := marshalEnvelope(envelope{SchemaVersion: schemaVersion, OK: true, Command: "messages.raw", Data: projected})
		if err != nil {
			t.Fatal(err)
		}
		for _, delta := range []int64{-1, 0, 1} {
			options.maxBytes = int64(len(want)) + delta
			var out bytes.Buffer
			track := &errorTrackingWriter{writer: &out}
			counter := &countingWriter{writer: track}
			code := writeProjectedSuccess(counter, "messages.raw", data, options)
			if counter.written != int64(out.Len()) || track.err != nil {
				t.Fatalf("incorrect count or error: %d %v", counter.written, track.err)
			}
			if delta >= 0 {
				if code != 0 || !bytes.Equal(out.Bytes(), want) {
					t.Fatalf("boundary %d: status %d, bytes %d vs %d", delta, code, out.Len(), len(want))
				}
				continue
			}
			var refused envelope
			if err := json.Unmarshal(out.Bytes(), &refused); err != nil || code == 0 || refused.Error == nil || refused.Error.Code != "output_too_large" || refused.Data.RequiredBytes == nil || *refused.Data.RequiredBytes != int64(len(want)) {
				t.Fatalf("refusal: status=%d length=%d error=%v", code, len(want), err)
			}
		}
	}
}

func TestRawNonUTF8StreamingAndExportRemainExact(t *testing.T) {
	for _, ref := range rawByteTestRefs(t) {
		raw := "Content-Type: application/octet-stream\r\n\r\n\xff\x80\x00\r\n"
		gateway := &projectionGateway{raw: raw}
		code, output, stderr := runProjectionCommand(t, gateway, "messages", "raw", "--ref", ref)
		if code != 0 || stderr != "" || !bytes.Equal([]byte(output), []byte(raw)) {
			t.Fatalf("stream changed bytes: code=%d, output=%q, stderr=%s", code, output, stderr)
		}
		path := filepath.Join(t.TempDir(), "raw.eml")
		code, output, stderr = runProjectionCommand(t, gateway, "messages", "raw", "--ref", ref, "--export", path, "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("byte-exact export failed: code=%d, output=%s, stderr=%s", code, output, stderr)
		}
		assertExportFile(t, path, []byte(raw), output)
		code, _, _ = runProjectionCommand(t, gateway, "messages", "raw", "--ref", ref, "--export", path, "--json")
		retained, err := os.ReadFile(path)
		if code == 0 || err != nil || string(retained) != raw {
			t.Fatalf("existing export overwritten: code=%d, error=%v, content=%q", code, err, retained)
		}
	}
}
