package mailstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMessageBucket(t *testing.T) {
	t.Parallel()
	tests := []struct {
		rowID int64
		want  []string
	}{
		{rowID: 1},
		{rowID: 999},
		{rowID: 1000, want: []string{"1"}},
		{rowID: 12345, want: []string{"2", "1"}},
		{rowID: 73598, want: []string{"3", "7"}},
	}
	for _, test := range tests {
		t.Run(fmt.Sprintf("row-%d", test.rowID), func(t *testing.T) {
			t.Parallel()
			if got := messageBucket(test.rowID); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("messageBucket(%d) = %#v, want %#v", test.rowID, got, test.want)
			}
		})
	}
}

func TestValidateEMLXFrameExposesOnlyDeclaredSource(t *testing.T) {
	t.Parallel()
	source := []byte("From: sender@example.com\nSubject: Test\n\nBody\n")
	path := writeTestEMLX(t, source, validPlistTrailer())
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	closeTestResource(t, file, "EMLX fixture")
	info, err := file.Stat()
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	length, err := validateEMLXFrame(context.Background(), file, info.Size())
	if err != nil {
		t.Fatalf("validateEMLXFrame() error = %v", err)
	}
	got, err := io.ReadAll(io.NewSectionReader(file, emlxPrefixBytes, length))
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if !reflect.DeepEqual(got, source) {
		t.Fatalf("RFC source = %q, want %q", got, source)
	}
}

func TestValidateEMLXFrameRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content []byte
	}{
		{name: "short", content: []byte("1\n")},
		{name: "invalid length", content: append([]byte("abc       \n"), validPlistTrailer()...)},
		{name: "short source", content: append([]byte("999       \nshort"), validPlistTrailer()...)},
		{name: "invalid trailer", content: append([]byte("1         \nx"), []byte("not plist")...)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "test.emlx")
			if err := os.WriteFile(path, test.content, 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			file, err := os.Open(path)
			if err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			closeTestResource(t, file, "EMLX fixture")
			info, err := file.Stat()
			if err != nil {
				t.Fatalf("Stat() error = %v", err)
			}
			if _, err := validateEMLXFrame(context.Background(), file, info.Size()); err == nil {
				t.Fatal("validateEMLXFrame() error = nil")
			}
		})
	}
}

// expiringContext reports its deadline after a fixed number of Err calls, so
// it expires in the middle of a read sequence.
type expiringContext struct {
	context.Context
	remaining int
}

func (c *expiringContext) Err() error {
	if c.remaining == 0 {
		return context.DeadlineExceeded
	}
	c.remaining--
	return nil
}

func TestValidateEMLXFrameStopsAtDeadlineInsideLargePlist(t *testing.T) {
	t.Parallel()
	entry := "<key>k</key><string>" + strings.Repeat("v", 1000) + "</string>"
	trailer := []byte(`<?xml version="1.0"?><plist version="1.0"><dict>` + strings.Repeat(entry, 4096) + `</dict></plist>`)
	path := writeTestEMLX(t, []byte("Subject: Test\n\nBody\n"), trailer)
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, file, "EMLX fixture")
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := validateEMLXFrame(context.Background(), file, info.Size()); err != nil {
		t.Fatalf("validateEMLXFrame(live context) error = %v", err)
	}
	ctx := &expiringContext{Context: context.Background(), remaining: 8}
	if _, err := validateEMLXFrame(ctx, file, info.Size()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("validateEMLXFrame(expiring context) error = %v, want deadline", err)
	}
	if ctx.remaining != 0 {
		t.Fatalf("context checks left = %d, want the validation to stop at the deadline", ctx.remaining)
	}
}

func TestValidateXMLPlistRequiresSingleRoot(t *testing.T) {
	t.Parallel()
	valid := string(validPlistTrailer())
	tests := []struct {
		name    string
		source  string
		wantErr bool
	}{
		{name: "minimal plist", source: `<plist><dict/></plist>`},
		{name: "standard plist", source: valid},
		{name: "namespaced root and attributes", source: `<p:plist xmlns:p="urn:mail" version="1.0" custom="accepted"><p:dict/></p:plist>`},
		{name: "doctype before root", source: `<?xml version="1.0"?><!DOCTYPE plist><plist version="1.0"><dict/></plist>`},
		{name: "wrong root", source: `<wrapper><plist><dict/></plist></wrapper>`, wantErr: true},
		{name: "wrong child", source: `<plist version="1.0"><array/></plist>`, wantErr: true},
		{name: "unsupported version", source: `<plist version="2.0"><dict/></plist>`, wantErr: true},
		{name: "nested plist", source: `<plist><dict><key>nested</key><plist><dict/></plist></dict></plist>`, wantErr: true},
		{name: "duplicate root", source: valid + valid, wantErr: true},
		{name: "trailing text", source: valid + "trailing", wantErr: true},
		{name: "trailing element", source: valid + `<extra/>`, wantErr: true},
		{name: "malformed XML", source: `<plist><dict></plist>`, wantErr: true},
		{name: "invalid encoding", source: `<?xml version="1.0" encoding="ISO-8859-1"?><plist><dict/></plist>`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			err := validateXMLPlist(strings.NewReader(test.source))
			if test.wantErr {
				if err == nil {
					t.Fatal("validateXMLPlist() error = nil, want error")
				}
				if errorCodeForTest(err) != "invalid_emlx" {
					t.Fatalf("validateXMLPlist() error = %v, want invalid_emlx", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateXMLPlist() error = %v", err)
			}
		})
	}
}

func TestValidateXMLPlistSizeLimit(t *testing.T) {
	t.Parallel()
	source := string(validPlistTrailer()) + strings.Repeat(" ", int(maximumPlistBytes))
	err := validateXMLPlist(strings.NewReader(source))
	if errorCodeForTest(err) != "invalid_emlx" {
		t.Fatalf("validateXMLPlist() error = %v, want invalid_emlx", err)
	}
}

func FuzzValidateXMLPlist(f *testing.F) {
	f.Add(string(validPlistTrailer()))
	f.Add(`<wrapper><plist><dict/></plist></wrapper>`)
	f.Add(`<plist><dict>`)
	f.Add(`<plist><dict><key>a</key>` + strings.Repeat("<array>", 64) + strings.Repeat("</array>", 64) + `</dict></plist>`)
	f.Fuzz(func(t *testing.T, source string) {
		if err := validateXMLPlist(strings.NewReader(source)); err != nil && errorCodeForTest(err) != "invalid_emlx" {
			t.Fatalf("validateXMLPlist() error = %v, want invalid_emlx", err)
		}
	})
}

func TestValidateXMLPlistBoundsNesting(t *testing.T) {
	t.Parallel()
	nested := func(levels int) string {
		return `<?xml version="1.0"?><plist version="1.0"><dict><key>a</key>` +
			strings.Repeat("<array>", levels) + strings.Repeat("</array>", levels) + `</dict></plist>`
	}
	// The root dict is depth 1, so the limit admits one dict plus 15 arrays.
	if err := validateXMLPlist(strings.NewReader(nested(maximumEMLXPlistDepth - 1))); err != nil {
		t.Fatalf("validateXMLPlist() at the depth limit error = %v", err)
	}
	err := validateXMLPlist(strings.NewReader(nested(maximumEMLXPlistDepth)))
	if errorCodeForTest(err) != "invalid_emlx" || !strings.Contains(err.Error(), "nest deeper") {
		t.Fatalf("validateXMLPlist() above the depth limit error = %v, want invalid_emlx naming the nesting", err)
	}
	mailTrailer := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>date-received</key><integer>1700000000</integer>
<key>flags</key><integer>8590195841</integer><key>remote-id</key><string>4711</string>
<key>to</key><array><string>a@example.com</string></array></dict></plist>`
	if err := validateXMLPlist(strings.NewReader(mailTrailer)); err != nil {
		t.Fatalf("validateXMLPlist() on a Mail-shaped trailer error = %v", err)
	}
}

func writeTestEMLX(t *testing.T, source []byte, trailer []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.emlx")
	framed := append([]byte(fmt.Sprintf("%-10d\n", len(source))), source...)
	framed = append(framed, trailer...)
	if err := os.WriteFile(path, framed, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func validPlistTrailer() []byte {
	return []byte(`<?xml version="1.0"?><plist version="1.0"><dict/></plist>`)
}

// A scan that starts after cancellation still closes the source it owns.
func TestSearchScanClosesSourceReceivedAfterCancellation(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "1.emlx")
	if err := os.WriteFile(path, []byte("10\nSubject: x\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &emlxSource{file: file, length: 10, path: path}
	if _, err := scanCandidate(ctx, messageRecord{}, []string{"x"}, nil, source); !errors.Is(err, context.Canceled) {
		t.Fatalf("scan error = %v, want context.Canceled", err)
	}
	if err := file.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("source left open after canceled hand-over: second close = %v", err)
	}
}
