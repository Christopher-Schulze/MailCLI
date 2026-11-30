package mailstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildMultipartForwardFixtureMIME() string {
	pdfA := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 alpha"))
	pdfB := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 beta"))
	logo := base64.StdEncoding.EncodeToString([]byte("PNG-LOGO-BYTES"))
	unnamed := base64.StdEncoding.EncodeToString([]byte("PNG-UNNAMED"))
	return "Message-ID: <101@example.com>\r\n" +
		"From: =?UTF-8?B?TcOkcnogVGVhbQ==?= <orig@example.com>\r\n" +
		"To: Alice <identity@gmail.com>\r\n" +
		"Cc: Carol <carol@example.com>\r\n" +
		"Bcc: Hidden <hidden@example.com>\r\n" +
		"Date: Tue, 29 Sep 2026 10:15:00 +0200\r\n" +
		"Subject: =?UTF-8?B?UXVhcnRlcmx5IFJlcG9ydA==?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\n" +
		"Content-Type: multipart/related; boundary=rel\r\n\r\n" +
		"--rel\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>See logo <img src=\"cid:logo@example.com\" alt=\"DropMe\"> and <img src=\"cid:anon@example.com\" alt=\"DropAnon\"></p>\r\n" +
		"--rel\r\n" +
		"Content-Type: image/png; name=\"logo.png\"\r\n" +
		"Content-Disposition: inline; filename=\"logo.png\"\r\n" +
		"Content-ID: <logo@example.com>\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + logo + "\r\n" +
		"--rel\r\n" +
		"Content-Type: image/png\r\n" +
		"Content-Disposition: inline\r\n" +
		"Content-ID: <anon@example.com>\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + unnamed + "\r\n" +
		"--rel--\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + pdfA + "\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + pdfB + "\r\n" +
		"--outer--\r\n"
}

func TestClientOpenForwardSourceSingleHydrationReusedForQuoteAndAttachments(t *testing.T) {
	raw := buildMultipartForwardFixtureMIME()
	client, ref, operator := hydrationReaderFixture(t, raw)

	source, err := client.OpenForwardSource(context.Background(), ref, true, true)
	if err != nil {
		t.Fatalf("OpenForwardSource: %v", err)
	}
	defer func() {
		if err := source.Close(); err != nil {
			t.Errorf("source.Close: %v", err)
		}
	}()

	if !source.BodyComplete() || !source.AttachmentsComplete() {
		t.Fatalf("completeness body=%t attachments=%t, want both true", source.BodyComplete(), source.AttachmentsComplete())
	}
	if len(operator.files) != 1 {
		t.Fatalf("FetchMessageReader calls = %d after open, want 1", len(operator.files))
	}
	thread := source.ThreadSource()
	if thread.Date != "Tue, 29 Sep 2026 08:15:00 +0000" || thread.FromDisplay != "März Team <orig@example.com>" {
		t.Fatalf("thread headers = %+v", thread)
	}
	msg := source.Message()
	if msg.InlineContentIDs["logo@example.com"] != "logo.png" {
		t.Fatalf("InlineContentIDs = %+v", msg.InlineContentIDs)
	}
	if _, hasAnon := msg.InlineContentIDs["anon@example.com"]; hasAnon {
		t.Fatalf("unnamed inline image should not map to a filename: %+v", msg.InlineContentIDs)
	}
	// Only recognized attachment parts (logo.png + two report.pdf parts), NOT the unnamed inline image!
	if len(msg.Attachments) != 3 {
		t.Fatalf("attachments count = %d (%+v), want 3", len(msg.Attachments), msg.Attachments)
	}

	outDir := t.TempDir()
	for index, att := range msg.Attachments {
		out := filepath.Join(outDir, att.ID+".bin")
		if err := source.SaveAttachmentTo(context.Background(), att.ID, out); err != nil {
			t.Fatalf("SaveAttachmentTo(%d, %s): %v", index, att.ID, err)
		}
	}
	// Still at most ONE hydration across quote + all 3 attachments!
	if len(operator.files) != 1 {
		t.Fatalf("FetchMessageReader calls = %d after extracting all attachments, want 1", len(operator.files))
	}
	if err := source.VerifyIdentity(context.Background()); err != nil {
		t.Fatalf("VerifyIdentity: %v", err)
	}
}

func TestClientOpenForwardSourceLocalPartialUnrequestedAndMaterializedExternal(t *testing.T) {
	store, ref, resolved, extDir := newExternalAttachmentFixture(t)
	partialMIME := []byte(
		"Message-ID: <101@example.com>\r\n" +
			"From: Alice <alice@example.com>\r\n" +
			"To: Bob <bob@example.com>\r\n" +
			"Date: Tue, 29 Sep 2026 08:15:00 +0000\r\n" +
			"Subject: Quarterly Report\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=mix\r\n\r\n" +
			"--mix\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
			"Complete local body text.\r\n" +
			"--mix\r\n" +
			"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
			"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
			"X-Apple-Content-Length: 1024\r\n\r\n" +
			"--mix--\r\n",
	)
	base, err := store.messageBasePath(resolved.PhysicalLocation, resolved.Record.RowID)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(base + ".emlx")
	framed := append([]byte(fmt.Sprintf("%-10d\n", len(partialMIME))), partialMIME...)
	framed = append(framed, validPlistTrailer()...)
	if err := os.WriteFile(base+".partial.emlx", framed, 0o600); err != nil {
		t.Fatal(err)
	}

	client := &Client{store: store} // No IMAP client configured!

	// 1. Quote-only (--include-original) succeeds locally even though the unrequested attachment is missing!
	bodySource, err := client.OpenForwardSource(context.Background(), ref, true, false)
	if err != nil {
		t.Fatalf("OpenForwardSource(body only): %v", err)
	}
	if !bodySource.BodyComplete() {
		t.Fatalf("bodySource.BodyComplete() = false, want true; missing=%v", bodySource.Message().MissingParts)
	}
	if !strings.Contains(bodySource.Message().Content, "Complete local body text.") {
		t.Fatalf("bodySource content = %q", bodySource.Message().Content)
	}
	_ = bodySource.Close()

	// 2. Attachments-only without materialized file reports AttachmentsComplete() == false.
	missingAttSource, err := client.OpenForwardSource(context.Background(), ref, false, true)
	if err != nil {
		t.Fatalf("OpenForwardSource(missing attachment): %v", err)
	}
	if missingAttSource.AttachmentsComplete() {
		t.Fatal("missingAttSource.AttachmentsComplete() = true, want false")
	}
	_ = missingAttSource.Close()

	// 3. Materialize the external macOS attachment file: attachments-only now succeeds locally with 0 IMAP!
	extPayload := []byte("%PDF-1.4 externally materialized bytes")
	if err := os.WriteFile(filepath.Join(extDir, "report.pdf"), extPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	extSource, err := client.OpenForwardSource(context.Background(), ref, false, true)
	if err != nil {
		t.Fatalf("OpenForwardSource(materialized external): %v", err)
	}
	defer func() { _ = extSource.Close() }()
	if !extSource.AttachmentsComplete() || len(extSource.Message().Attachments) != 1 {
		t.Fatalf("materialized attachments incomplete: complete=%t count=%d", extSource.AttachmentsComplete(), len(extSource.Message().Attachments))
	}
	outPath := filepath.Join(t.TempDir(), "copied.pdf")
	if err := extSource.SaveAttachmentTo(context.Background(), extSource.Message().Attachments[0].ID, outPath); err != nil {
		t.Fatalf("SaveAttachmentTo(materialized): %v", err)
	}
	copied, err := os.ReadFile(outPath)
	if err != nil || !bytes.Equal(copied, extPayload) {
		t.Fatalf("materialized copy mismatch: err=%v got=%q", err, copied)
	}
}

func TestClientOpenForwardSourceDetectsStaleIdentity(t *testing.T) {
	raw := buildMultipartForwardFixtureMIME()
	client, ref, _ := hydrationReaderFixture(t, raw)

	source, err := client.OpenForwardSource(context.Background(), ref, true, false)
	if err != nil {
		t.Fatalf("OpenForwardSource: %v", err)
	}
	defer func() { _ = source.Close() }()

	// Mutate Envelope Index row so ref becomes stale before publication.
	updateFixtureMessage(t, client.store, `DELETE FROM messages WHERE ROWID = 101`)
	err = source.VerifyIdentity(context.Background())
	if err == nil {
		t.Fatal("VerifyIdentity succeeded after source row was deleted")
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || (coded.ErrorCode() != "stale_reference" && coded.ErrorCode() != "not_found") {
		t.Fatalf("VerifyIdentity err = %v", err)
	}
}
