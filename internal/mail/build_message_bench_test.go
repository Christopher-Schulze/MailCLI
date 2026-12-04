package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// benchmarkAttachmentFile materializes a deterministic attachment on disk so
// the benchmarks exercise the real verified composition pipeline.
func benchmarkAttachmentFile(b *testing.B, size int) (DraftAttachment, func()) {
	b.Helper()
	directory := b.TempDir()
	payload := make([]byte, size)
	if _, err := rand.Read(payload); err != nil {
		b.Fatalf("generate attachment payload: %v", err)
	}
	path := filepath.Join(directory, "benchmark-attachment.bin")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		b.Fatalf("write attachment payload: %v", err)
	}
	sum := sha256.Sum256(payload)
	return DraftAttachment{
		Path:   path,
		Size:   int64(size),
		SHA256: hex.EncodeToString(sum[:]),
	}, func() {}
}

func benchmarkBody(size int) string {
	sentence := []byte("The quick brown fox jumps over the lazy dog while performance auditing runs. ")
	var buffer bytes.Buffer
	for buffer.Len() < size {
		buffer.Write(sentence)
	}
	return buffer.String()[:size]
}

func benchmarkDraft(body string, attachments ...DraftAttachment) Draft {
	return Draft{
		Kind:        DraftKindNew,
		From:        "ch.schulze90@gmail.com",
		To:          []Recipient{{Address: "recipient@example.com"}},
		Subject:     "Performance audit benchmark message",
		Body:        body,
		Attachments: attachments,
	}
}

// BenchmarkBuildMessagePlain4KiB measures pure CPU and allocation cost of RFC
// 5322 composition for a realistic 4 KiB plain-text body without attachments.
func BenchmarkBuildMessagePlain4KiB(b *testing.B) {
	draft := benchmarkDraft(benchmarkBody(4 * 1024))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := BuildMessage(draft, "<benchmark@mailcli>"); err != nil {
			b.Fatalf("build message: %v", err)
		}
	}
}

// BenchmarkBuildMessageAttachment64KiB measures composition including a
// realistic 64 KiB binary attachment (disk read + base64 + MIME framing).
func BenchmarkBuildMessageAttachment64KiB(b *testing.B) {
	attachment, cleanup := benchmarkAttachmentFile(b, 64*1024)
	defer cleanup()
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := BuildMessage(draft, "<benchmark@mailcli>"); err != nil {
			b.Fatalf("build message: %v", err)
		}
	}
}

// BenchmarkBuildMessageAttachment1MiB stresses the base64 body encoding path
// with a larger attachment.
func BenchmarkBuildMessageAttachment1MiB(b *testing.B) {
	attachment, cleanup := benchmarkAttachmentFile(b, 1024*1024)
	defer cleanup()
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := BuildMessage(draft, "<benchmark@mailcli>"); err != nil {
			b.Fatalf("build message: %v", err)
		}
	}
}

// BenchmarkBuildMessageAttachment64MiB measures the compatibility byte API's
// full-message materialization after verified spool composition. Production
// sending uses BenchmarkSendAttachmentStreaming64MiB's bounded path instead.
func BenchmarkBuildMessageAttachment64MiB(b *testing.B) {
	attachment, cleanup := benchmarkAttachmentFile(b, 64*1024*1024)
	defer cleanup()
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := BuildMessage(draft, "<benchmark@mailcli>"); err != nil {
			b.Fatalf("build message: %v", err)
		}
	}
}

// BenchmarkSendAttachmentDoubleRead64MiB models a deliberately redundant
// verification baseline: an explicit fingerprint pass is followed by the
// verified compatibility composition pass.
func BenchmarkSendAttachmentDoubleRead64MiB(b *testing.B) {
	attachment, cleanup := benchmarkAttachmentFile(b, 64*1024*1024)
	defer cleanup()
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := verifyDraftAttachments(draft.Attachments); err != nil {
			b.Fatalf("verify attachments: %v", err)
		}
		if _, err := BuildMessage(draft, "<benchmark@mailcli>"); err != nil {
			b.Fatalf("build message: %v", err)
		}
	}
}

// BenchmarkSendTextAttachment1MiB composes a 1 MiB UTF-8 .txt attachment,
// the classified branch that reads the verified bytes into memory.
func BenchmarkSendTextAttachment1MiB(b *testing.B) {
	payload := bytes.Repeat([]byte("plain text line\n"), 1<<16)
	path := filepath.Join(b.TempDir(), "notes.txt")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		b.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	attachment := DraftAttachment{Path: path, Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	for b.Loop() {
		message, err := composeDraftSpool(context.Background(), draft, "<benchmark@mailcli>", nil)
		if err != nil {
			b.Fatalf("compose draft spool: %v", err)
		}
		if err := message.Remove(); err != nil {
			b.Fatalf("remove message spool: %v", err)
		}
	}
}

// BenchmarkSendAttachmentStreaming64MiB measures the production send
// composition path: metadata preflight, one source read, final hashing, and
// bounded MIME spooling without buffering the attachment in memory.
func BenchmarkSendAttachmentStreaming64MiB(b *testing.B) {
	attachment, cleanup := benchmarkAttachmentFile(b, 64*1024*1024)
	defer cleanup()
	draft := benchmarkDraft(benchmarkBody(4*1024), attachment)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		message, err := composeDraftSpool(context.Background(), draft, "<benchmark@mailcli>", nil)
		if err != nil {
			b.Fatalf("compose draft spool: %v", err)
		}
		if err := message.Remove(); err != nil {
			b.Fatalf("remove message spool: %v", err)
		}
	}
}
