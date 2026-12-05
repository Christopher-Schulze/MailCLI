package mailstore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestMIMEPlainTextTrimAndOwnership(t *testing.T) {
	inputs := [][]byte{nil, []byte(""), []byte(" \t\r\n"), []byte("  kept\ninside  ")}
	for character := rune(0); character <= utf8.MaxRune; character++ {
		if unicode.IsSpace(character) {
			inputs = append(inputs, []byte(string(character)+"kept"+string(character)))
		}
	}
	for value := 0; value < 256; value++ {
		inputs = append(inputs, []byte{' ', byte(value), 'x', byte(value), ' '})
	}
	inputs = append(inputs, []byte("\xff\xc0\x80 kept \xe2\x80"), []byte(strings.Repeat(" ", 1024*1024)+"kept"+strings.Repeat(" ", 1024*1024)))
	for index, input := range inputs {
		t.Run(fmt.Sprint(index), func(t *testing.T) {
			want := strings.TrimSpace(string(input))
			wantComplete := utf8.Valid(input)
			raw := append([]byte("Content-Type: text/plain\r\n\r\n"), input...)
			document, err := parseMIMEDocument(bytes.NewReader(raw), false, false, true)
			if err != nil || document.Complete != wantComplete || document.Content != want {
				t.Fatalf("trimmed text = %q, want %q, complete=%t, error=%v", document.Content, want, document.Complete, err)
			}
			clear(raw)
			clear(input)
			if document.Content != want {
				t.Fatal("owned result aliases mutable source storage")
			}
		})
	}
}

func TestMIMEMixedTextJoinsNonEmptyParts(t *testing.T) {
	part := func(body string) string {
		return "--b\r\nContent-Type: text/plain\r\n\r\n" + body + "\r\n"
	}
	for _, test := range []struct {
		name  string
		parts []string
		want  string
	}{
		{"single", []string{part("one")}, "one"},
		{"single between empty parts", []string{part(""), part("one"), part("")}, "one"},
		{"two", []string{part("one"), part("two")}, "one\n\ntwo"},
		{"three with empty", []string{part("one"), part(""), part("two"), part("three")}, "one\n\ntwo\n\nthree"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := "Content-Type: multipart/mixed; boundary=b\r\n\r\n" + strings.Join(test.parts, "") + "--b--\r\n"
			document, err := parseMIMEDocument(strings.NewReader(raw), false, false, true)
			if err != nil || document.Content != test.want {
				t.Fatalf("content = %q, want %q, error = %v", document.Content, test.want, err)
			}
		})
	}
}

func TestMIMETextPartSizeHintOnPartialAndCompleteSources(t *testing.T) {
	for _, test := range []struct {
		name    string
		body    string
		partial bool
	}{
		{"partial placeholder", "", true},
		{"partial with full content", strings.Repeat("z", 1024), true},
		{"complete exact", strings.Repeat("y", 1024), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := "Content-Type: text/plain\r\nX-Apple-Content-Length: 1024\r\n\r\n" + test.body
			document, err := parseMIMEDocument(strings.NewReader(raw), test.partial, false, true)
			if err != nil || document.Content != strings.TrimSpace(test.body) {
				t.Fatalf("content = %q, want %q, error = %v", document.Content, test.body, err)
			}
		})
	}
}

// firstReadSource returns its first result once, then EOF.
type firstReadSource struct {
	payload string
	err     error
	reads   int
}

func (s *firstReadSource) Read(buffer []byte) (int, error) {
	s.reads++
	if s.reads > 1 {
		return 0, io.EOF
	}
	return copy(buffer, s.payload), s.err
}

func TestMIMEBoundedPartFirstRead(t *testing.T) {
	const hint = 8 << 20
	failure := errors.New("source failed")
	body, truncated, err := readBoundedPartContext(t.Context(), &firstReadSource{payload: "x", err: failure}, hint, hint, true, false)
	if !errors.Is(err, failure) || truncated || string(body) != "x" || cap(body) >= hint {
		t.Fatalf("(1, error) first read = %q (cap %d), truncated %t, %v", body, cap(body), truncated, err)
	}
	short := &firstReadSource{payload: "short part", err: io.EOF}
	body, truncated, err = readBoundedPartContext(t.Context(), short, hint, hint, true, false)
	if err != nil || truncated || string(body) != "short part" || cap(body) >= hint || short.reads != 1 {
		t.Fatalf("(n, EOF) first read = %q (cap %d, %d reads), truncated %t, %v", body, cap(body), short.reads, truncated, err)
	}
}

func BenchmarkMIMETextPartBuffers(b *testing.B) {
	body := strings.Repeat("x", 1<<20)
	for _, fixture := range []struct {
		name    string
		raw     string
		partial bool
		want    int
	}{
		{"partial_placeholder_hint_1MiB", "Content-Type: text/plain\r\nX-Apple-Content-Length: 1048576\r\n\r\n", true, 0},
		{"complete_hint_1MiB", "Content-Type: text/plain\r\nX-Apple-Content-Length: 1048576\r\n\r\n" + body, false, len(body)},
		{"mixed_single_text_1MiB", "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\n" + body + "\r\n--b\r\nContent-Type: application/octet-stream\r\n\r\n\r\n--b--\r\n", false, len(body)},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			raw := []byte(fixture.raw)
			b.ReportAllocs()
			for b.Loop() {
				document, err := parseMIMEDocument(bytes.NewReader(raw), fixture.partial, false, true)
				if err != nil || len(document.Content) != fixture.want {
					b.Fatalf("content length = %d, want %d, error = %v", len(document.Content), fixture.want, err)
				}
			}
		})
	}
}

func BenchmarkMIMETextOwnership(b *testing.B) {
	for _, fixture := range []struct{ name, body, want string }{
		{"ordinary", "  kept  ", "kept"},
		{"trimmed_4MiB", strings.Repeat(" ", 2*1024*1024-2) + "kept" + strings.Repeat(" ", 2*1024*1024-2), "kept"},
		{"empty_4MiB", strings.Repeat(" ", 4*1024*1024), ""},
		{"untrimmed_4MiB", strings.Repeat("x", 4*1024*1024), strings.Repeat("x", 4*1024*1024)},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			raw := []byte("Content-Type: text/plain\r\n\r\n" + fixture.body)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			var document mimeDocument
			var err error
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				document, err = parseMIMEDocument(bytes.NewReader(raw), false, false, true)
				if err != nil || !document.Complete || document.Content != fixture.want {
					b.Fatalf("content length = %d, complete=%t, error=%v", len(document.Content), document.Complete, err)
				}
			}
			b.StopTimer()
			runtime.GC()
			runtime.ReadMemStats(&after)
			b.ReportMetric(float64(max(0, int64(after.HeapAlloc)-int64(before.HeapAlloc))), "retained_B")
			runtime.KeepAlive(document)
			runtime.KeepAlive(raw)
		})
	}
}
