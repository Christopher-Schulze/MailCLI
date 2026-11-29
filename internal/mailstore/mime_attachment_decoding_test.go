package mailstore

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachmentDiscoveryAndSaveAgreeOnDecoding(t *testing.T) {
	for _, test := range []struct{ name, mediaType, transfer string }{
		{"unknown charset", "text/plain; charset=x-unavailable", "8bit"},
		{"unknown encoding", "application/octet-stream", "x-unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := "Content-Type: " + test.mediaType + "\r\nContent-Transfer-Encoding: " + test.transfer +
				"\r\nContent-Disposition: attachment; filename=unknown.txt\r\n\r\nunknown bytes"
			for _, message := range []struct {
				source    string
				partCount int
			}{
				{first, 1},
				{"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n" + first +
					"\r\n--b\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n" +
					"Content-Disposition: attachment; filename=valid.bin\r\n\r\nAP9H\r\n--b--\r\n", 2},
			} {
				root := t.TempDir()
				document, err := parseMIMEDocument(strings.NewReader(message.source), false, true, false)
				if err != nil {
					t.Fatal(err)
				}
				part, found := document.Parts["1"]
				if len(document.Parts) != message.partCount || !found || part.Complete || part.SHA256 != "" {
					t.Fatalf("unsupported attachment discovery: %+v, %v", part, err)
				}
				unavailable := filepath.Join(root, "unavailable")
				_, err = extractMIMEAttachmentWithEvidence(t.Context(), strings.NewReader(message.source), "1", unavailable)
				var cause interface{ ErrorCode() string }
				if !errors.As(err, &cause) || cause.ErrorCode() != "attachment_not_downloaded" {
					t.Fatalf("unsupported attachment extraction: %v", err)
				}
				if _, err := os.Lstat(unavailable); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unsupported decoding created output")
				}
				if message.partCount != 2 {
					continue
				}
				want := []byte{0x00, 0xff, 'G'}
				known := filepath.Join(root, "known")
				result, err := extractMIMEAttachmentWithEvidence(t.Context(), strings.NewReader(message.source), "2", known)
				data, readErr := os.ReadFile(known)
				if err != nil || readErr != nil || !bytes.Equal(data, want) || result.SHA256 != fmt.Sprintf("%x", sha256.Sum256(want)) ||
					result.SHA256 != document.Parts["2"].SHA256 {
					t.Fatalf("supported sibling changed: evidence=%+v errors=%v/%v", result, err, readErr)
				}
			}
		})
	}
}
