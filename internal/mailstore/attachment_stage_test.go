package mailstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

const stagedAttachmentSource = "Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/plain\r\n\r\nBody text\r\n" +
	"--b\r\nContent-Type: application/octet-stream\r\nContent-Transfer-Encoding: base64\r\n" +
	"Content-Disposition: attachment; filename=report.bin\r\n\r\naGVsbG8gYXR0YWNobWVudA==\r\n" +
	"--b\r\nContent-Type: application/octet-stream\r\nX-Apple-Content-Length: 4096\r\n" +
	"Content-Disposition: attachment; filename=missing.bin\r\n\r\nshort\r\n--b--\r\n"

// oneShotReader hides Seek, so a second MIME pass over it would read nothing.
type oneShotReader struct{ reader io.Reader }

func (r *oneShotReader) Read(buffer []byte) (int, error) { return r.reader.Read(buffer) }

func directoryNames(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestSaveMIMEAttachmentReadsTheSourceOnce(t *testing.T) {
	directory := t.TempDir()
	output := filepath.Join(directory, "report.bin")
	evidence, err := saveMIMEAttachmentWithEvidence(
		t.Context(), &oneShotReader{reader: strings.NewReader(stagedAttachmentSource)}, false, true, "2", output,
	)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(output)
	if err != nil || string(payload) != "hello attachment" {
		t.Fatalf("output = %q, %v", payload, err)
	}
	digest := sha256.Sum256(payload)
	if evidence.Path != output || evidence.Size != int64(len(payload)) || evidence.SHA256 != hex.EncodeToString(digest[:]) {
		t.Fatalf("evidence = %+v", evidence)
	}
	info, err := os.Lstat(output)
	if err != nil || evidence.Identity == nil || !os.SameFile(info, evidence.Identity) || info.Mode().Perm() != 0o600 {
		t.Fatalf("published identity = %v, %v", info, err)
	}
	if names := directoryNames(t, directory); !slices.Equal(names, []string{"report.bin"}) {
		t.Fatalf("directory after save = %q", names)
	}
	// The single pass yields the bytes and evidence of the two-pass extraction.
	reference := filepath.Join(t.TempDir(), "reference.bin")
	referenceEvidence, err := extractMIMEAttachmentWithEvidence(context.Background(), strings.NewReader(stagedAttachmentSource), "2", reference)
	if err != nil || referenceEvidence.SHA256 != evidence.SHA256 || referenceEvidence.Size != evidence.Size {
		t.Fatalf("reference = %+v, %v", referenceEvidence, err)
	}
}

func TestSaveMIMEAttachmentFailuresLeaveNoFile(t *testing.T) {
	for _, test := range []struct {
		name         string
		attachmentID string
		foundInStore bool
		limit        int64
		wantCode     string
		wantErr      error
	}{
		{name: "absent everywhere", attachmentID: "9", wantCode: "not_found"},
		{name: "known to the store only", attachmentID: "9", foundInStore: true, wantCode: "attachment_not_downloaded"},
		{name: "incomplete part", attachmentID: "3", foundInStore: true, wantCode: "attachment_not_downloaded"},
		{name: "write limit", attachmentID: "2", foundInStore: true, limit: 4, wantErr: mail.ErrAttachmentWriteLimit},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			ctx := t.Context()
			if test.limit > 0 {
				ctx = mail.WithAttachmentWriteLimit(ctx, test.limit)
			}
			_, err := saveMIMEAttachmentWithEvidence(
				ctx, strings.NewReader(stagedAttachmentSource), false, test.foundInStore, test.attachmentID,
				filepath.Join(directory, "out.bin"),
			)
			if test.wantErr != nil && !errors.Is(err, test.wantErr) || test.wantCode != "" && errorCodeForTest(err) != test.wantCode {
				t.Fatalf("error = %v (code %q)", err, errorCodeForTest(err))
			}
			if names := directoryNames(t, directory); len(names) != 0 {
				t.Fatalf("directory after failed save = %q", names)
			}
		})
	}
}

func TestSaveMIMEAttachmentNeverReplacesAnExistingFile(t *testing.T) {
	directory := t.TempDir()
	output := filepath.Join(directory, "report.bin")
	if err := os.WriteFile(output, []byte("existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := saveMIMEAttachmentWithEvidence(t.Context(), strings.NewReader(stagedAttachmentSource), false, true, "2", output)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("error = %v, want an existing destination", err)
	}
	payload, readErr := os.ReadFile(output)
	if readErr != nil || string(payload) != "existing" {
		t.Fatalf("existing output = %q, %v", payload, readErr)
	}
	if names := directoryNames(t, directory); !slices.Equal(names, []string{"report.bin"}) {
		t.Fatalf("directory after refused save = %q", names)
	}
}

func TestStoreAttachmentSaveReadsItsSourceOnce(t *testing.T) {
	store, messageRef, resolved, _ := newExternalAttachmentFixture(t)
	writeCompleteInlineAttachmentMessage(t, store, resolved)
	raw, err := store.GetRawSource(t.Context(), messageRef)
	if err != nil {
		t.Fatal(err)
	}
	metrics := &readMetrics{}
	store.readMetrics = metrics
	output := filepath.Join(t.TempDir(), "invoice.pdf")
	evidence, err := store.saveAttachmentToWithEvidence(t.Context(), messageRef, "2", output)
	if err != nil {
		t.Fatalf("saveAttachmentToWithEvidence() error = %v", err)
	}
	if payload, err := os.ReadFile(output); err != nil || string(payload) != "inline" || evidence.Size != 6 {
		t.Fatalf("saved %q with evidence %+v, %v", payload, evidence, err)
	}
	if opens, read := metrics.sourceOpens.Load(), metrics.sourceBytes.Load(); opens != 1 || read != int64(len(raw)) {
		t.Fatalf("attachments save opened %d sources and read %d bytes of a %d-byte source, want one pass", opens, read, len(raw))
	}
}
