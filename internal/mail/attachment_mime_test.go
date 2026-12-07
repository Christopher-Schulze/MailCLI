package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mailcli/internal/transport"
)

type parsedAttachmentPart struct {
	rawContentType string
	mediaType      string
	charset        string
	hasCharset     bool
	encoding       string
	filename       string
	body           []byte
	sha256         string
}

func parseComposedAttachments(t *testing.T, raw []byte) []parsedAttachmentPart {
	t.Helper()
	msg, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	mediaType, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType(root): %v", err)
	}
	if !strings.HasPrefix(strings.ToLower(mediaType), "multipart/mixed") {
		t.Fatalf("root Content-Type = %q, want multipart/mixed", mediaType)
	}
	reader := multipart.NewReader(msg.Body, params["boundary"])
	var parts []parsedAttachmentPart
	for {
		part, err := reader.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("NextRawPart: %v", err)
		}
		ct := part.Header.Get("Content-Type")
		partType, partParams, err := mime.ParseMediaType(ct)
		if err != nil {
			t.Fatalf("ParseMediaType(part %q): %v", ct, err)
		}
		if strings.HasPrefix(strings.ToLower(partType), "multipart/") {
			_, _ = io.Copy(io.Discard, part)
			continue
		}
		disp, dispParams, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil || !strings.EqualFold(disp, "attachment") {
			t.Fatalf("unexpected non-attachment part: disp=%q err=%v ct=%q", disp, err, ct)
		}
		enc := strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Transfer-Encoding")))
		var decoded []byte
		if enc == "base64" {
			decoded, err = io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
		} else {
			decoded, err = io.ReadAll(part)
		}
		if err != nil {
			t.Fatalf("decode part %q: %v", dispParams["filename"], err)
		}
		sum := sha256.Sum256(decoded)
		charset, hasCharset := partParams["charset"]
		parts = append(parts, parsedAttachmentPart{
			rawContentType: ct,
			mediaType:      strings.ToLower(partType),
			charset:        charset,
			hasCharset:     hasCharset,
			encoding:       enc,
			filename:       dispParams["filename"],
			body:           decoded,
			sha256:         hex.EncodeToString(sum[:]),
		})
	}
	return parts
}

func makeAttachmentFixture(t *testing.T, dir, name string, payload []byte) DraftAttachment {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", name, err)
	}
	sum := sha256.Sum256(payload)
	return DraftAttachment{
		Path:   path,
		Size:   int64(len(payload)),
		SHA256: hex.EncodeToString(sum[:]),
	}
}

func TestOutboundAttachmentMIMETypesAndRoundTrip(t *testing.T) {
	dir := t.TempDir()

	embeddedEML := []byte("From: Alice <alice@example.com>\r\n" +
		"To: Bob <bob@example.com>\r\n" +
		"Subject: Original with attachment\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"inner\"\r\n\r\n" +
		"--inner\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello inner body\r\n" +
		"--inner\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=\"nested.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--inner--\r\n")

	utf8AtLimit := bytes.Repeat([]byte("a"), int(maximumTextAttachmentUTF8Bytes))
	utf8OverLimit := bytes.Repeat([]byte("b"), int(maximumTextAttachmentUTF8Bytes)+1)
	mdOverLimit := append([]byte("# Heading\n"), bytes.Repeat([]byte("x"), int(maximumTextAttachmentUTF8Bytes))...)

	cases := []struct {
		name           string
		payload        []byte
		wantMediaType  string
		wantCharset    string
		wantHasCharset bool
	}{
		{name: "exact-limit.txt", payload: utf8AtLimit, wantMediaType: "text/plain", wantCharset: "utf-8", wantHasCharset: true},
		{name: "over-limit.txt", payload: utf8OverLimit, wantMediaType: "application/octet-stream"},
		{name: "empty.txt", payload: []byte{}, wantMediaType: "text/plain", wantCharset: "utf-8", wantHasCharset: true},
		{name: "notes.md", payload: []byte("# Title\n\nGr\u00fc\u00dfe\n"), wantMediaType: "text/markdown", wantCharset: "utf-8", wantHasCharset: true},
		{name: "UPPER.MARKDOWN", payload: []byte("plain markdown\n"), wantMediaType: "text/markdown", wantCharset: "utf-8", wantHasCharset: true},
		{name: "broken.md", payload: []byte("# bad \xff\xfe bytes\n"), wantMediaType: "application/octet-stream"},
		{name: "huge.md", payload: mdOverLimit, wantMediaType: "application/octet-stream"},
		{name: "latin1.csv", payload: []byte("name,amount\ncaf\xe9,42\n"), wantMediaType: "application/octet-stream"},
		{name: "utf8.CSV", payload: []byte("name,amount\ncaf\xc3\xa9,42\n"), wantMediaType: "text/csv", wantCharset: "utf-8", wantHasCharset: true},
		{name: "invite.ics", payload: []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"), wantMediaType: "text/calendar", wantCharset: "utf-8", wantHasCharset: true},
		{name: "bad.ics", payload: []byte("BEGIN:\x80\r\n"), wantMediaType: "application/octet-stream"},
		{name: "report.PDF", payload: []byte("%PDF-1.7\n"), wantMediaType: "application/pdf"},
		{name: "photo.JpEg", payload: []byte{0xff, 0xd8, 0xff, 0xe0}, wantMediaType: "image/jpeg"},
		{name: "pixel.png", payload: []byte{0x89, 'P', 'N', 'G'}, wantMediaType: "image/png"},
		{name: "anim.gif", payload: []byte("GIF89a"), wantMediaType: "image/gif"},
		{name: "bundle.zip", payload: []byte{'P', 'K', 0x03, 0x04}, wantMediaType: "application/zip"},
		{name: "spec.docx", payload: []byte("docx-bytes"), wantMediaType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{name: "sheet.xlsx", payload: []byte("xlsx-bytes"), wantMediaType: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{name: "deck.pptx", payload: []byte("pptx-bytes"), wantMediaType: "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{name: "data.json", payload: []byte(`{"ok":true}`), wantMediaType: "application/json"},
		{name: "README", payload: []byte("no extension"), wantMediaType: "application/octet-stream"},
		{name: "blob.unknownext", payload: []byte("unknown"), wantMediaType: "application/octet-stream"},
		{name: "r\u00e9sum\u00e9-2026.pdf", payload: []byte("%PDF-1.4 non-ascii"), wantMediaType: "application/pdf"},
		{name: "\u00dcbersicht.txt", payload: []byte("UTF-8 \u00dcbersicht"), wantMediaType: "text/plain", wantCharset: "utf-8", wantHasCharset: true},
		{name: "forwarded.eml", payload: embeddedEML, wantMediaType: "application/octet-stream"},
		{name: "FORWARDED.EML", payload: embeddedEML, wantMediaType: "application/octet-stream"},
	}

	attachments := make([]DraftAttachment, 0, len(cases))
	for _, tc := range cases {
		attachments = append(attachments, makeAttachmentFixture(t, dir, tc.name, tc.payload))
	}

	draft := Draft{
		From:        "sender@example.com",
		To:          []Recipient{{Address: "recipient@example.com"}},
		Subject:     "Deterministic MIME test",
		Body:        "Body text",
		Attachments: attachments,
	}

	spool, err := ComposeMessageSpoolContext(context.Background(), draft, "<mime-roundtrip@example.com>")
	if err != nil {
		t.Fatalf("ComposeMessageSpoolContext: %v", err)
	}
	defer func() { _ = spool.Remove() }()

	if len(spool.attachmentMIME) != len(cases) {
		t.Fatalf("attachmentMIME count = %d, want %d", len(spool.attachmentMIME), len(cases))
	}
	raw, err := readComposedMessage(spool)
	if err != nil {
		t.Fatalf("readComposedMessage: %v", err)
	}

	parts := parseComposedAttachments(t, raw)
	if len(parts) != len(cases) {
		t.Fatalf("parsed parts = %d, want %d", len(parts), len(cases))
	}
	for i, tc := range cases {
		got := parts[i]
		dec := spool.attachmentMIME[i]
		if got.mediaType != tc.wantMediaType {
			t.Errorf("%s: mediaType = %q, want %q (raw=%q)", tc.name, got.mediaType, tc.wantMediaType, got.rawContentType)
		}
		if got.hasCharset != tc.wantHasCharset || got.charset != tc.wantCharset {
			t.Errorf("%s: charset = (%v, %q), want (%v, %q)", tc.name, got.hasCharset, got.charset, tc.wantHasCharset, tc.wantCharset)
		}
		if got.encoding != "base64" {
			t.Errorf("%s: Content-Transfer-Encoding = %q, want base64", tc.name, got.encoding)
		}
		if got.filename != tc.name {
			t.Errorf("%s: filename = %q, want %q", tc.name, got.filename, tc.name)
		}
		if strings.HasPrefix(got.mediaType, "message/") || strings.HasPrefix(got.mediaType, "multipart/") {
			t.Errorf("%s: emitted forbidden composite media type %q", tc.name, got.mediaType)
		}
		if !bytes.Equal(got.body, tc.payload) {
			t.Errorf("%s: decoded payload differs (got %d bytes, want %d bytes)", tc.name, len(got.body), len(tc.payload))
		}
		if dec.Index != i || dec.Filename != tc.name || dec.MediaType != tc.wantMediaType || dec.Charset != tc.wantCharset || dec.SHA256 != attachments[i].SHA256 || dec.Size != attachments[i].Size {
			t.Errorf("%s: decision = %+v does not match emitted part", tc.name, dec)
		}
	}

	// Verify v2 fingerprint matches the composed message directly.
	fp, err := draftMIMEFingerprintForDecisions(draft, spool.attachmentMIME)
	if err != nil {
		t.Fatalf("draftMIMEFingerprintForDecisions: %v", err)
	}
	attempt := SendAttempt{
		MessageID:       "<mime-roundtrip@example.com>",
		MIMEFingerprint: fp,
		mimePolicy:      semanticMIMEFingerprintVersionV2,
		mimeAttachments: spool.attachmentMIME,
	}
	if err := verifySentMessageIdentityForAttempt(bytes.NewReader(raw), draft, attempt); err != nil {
		t.Fatalf("verifySentMessageIdentityForAttempt: %v", err)
	}
}

func TestAttachmentMIMEPinnedBytesTOCTOURejectedBeforeHeaders(t *testing.T) {
	for _, test := range []struct {
		name     string
		replaced string
	}{
		{name: "same size", replaced: "mutated  utf-8"},
		{name: "grown", replaced: "original utf-8 and more"},
		{name: "shrunk", replaced: "original"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			att := makeAttachmentFixture(t, dir, "note.txt", []byte("original utf-8"))
			if err := os.WriteFile(att.Path, []byte(test.replaced), 0o600); err != nil {
				t.Fatal(err)
			}
			draft := Draft{
				From:        "sender@example.com",
				To:          []Recipient{{Address: "recipient@example.com"}},
				Subject:     "TOCTOU",
				Body:        "Body",
				Attachments: []DraftAttachment{att},
			}
			_, err := ComposeMessageSpoolContext(context.Background(), draft, "<toctou@example.com>")
			if errorCode(err) != "invalid_argument" || !strings.Contains(err.Error(), "changed after review") {
				t.Fatalf("ComposeMessageSpoolContext(%s text) error = %v, want changed after review", test.name, err)
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		att := makeAttachmentFixture(t, t.TempDir(), "note.txt", []byte("original utf-8"))
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := readVerifiedAttachmentBytesContext(ctx, att, "note.txt", func(path string) (io.ReadCloser, error) {
			return os.Open(path)
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("readVerifiedAttachmentBytesContext(cancelled) error = %v, want context.Canceled", err)
		}
	})
}

func TestMIMEV2ClaimReconciliationAfterAttachmentRemovalAndMutationRejection(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attDir := t.TempDir()
	mdPath := filepath.Join(attDir, "notes.md")
	csvPath := filepath.Join(attDir, "latin1.csv")
	emlPath := filepath.Join(attDir, "orig.eml")
	pdfPath := filepath.Join(attDir, "doc.pdf")
	if err := os.WriteFile(mdPath, []byte("# Hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(csvPath, []byte("a,b\ncaf\xe9,1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emlPath, []byte("From: a@example.com\r\nSubject: Inner\r\n\r\nBody\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	submitter := &stubSubmitter{
		err: &transport.SubmissionError{Stage: "data_response", Err: errors.New("connection reset after DATA")},
	}
	mirror := &stubMirror{}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Input: DraftInput{
			From:        "sender@icloud.com",
			To:          []Recipient{{Address: "recipient@example.com"}},
			Subject:     "V2 reconciliation",
			Body:        "Body",
			Attachments: []string{mdPath, csvPath, emlPath, pdfPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	_, err = service.SendDraft(context.Background(), SendDraftRequest{
		Ref:              draft.Ref,
		ExpectedRevision: draft.Revision,
	})
	if err == nil {
		t.Fatal("SendDraft() error = nil, want ambiguous submission error")
	}
	capturedRaw := append([]byte(nil), submitter.lastMessage...)
	if len(capturedRaw) == 0 {
		t.Fatal("expected captured raw MIME submission")
	}

	claim, err := readSendAttempt(context.Background(), root, draft.Ref)
	if err != nil || claim == nil {
		t.Fatalf("readSendAttempt: claim=%+v err=%v", claim, err)
	}
	if claim.mimePolicy != semanticMIMEFingerprintVersionV2 || len(claim.mimeAttachments) != 4 {
		t.Fatalf("claim policy=%q attachments=%+v", claim.mimePolicy, claim.mimeAttachments)
	}
	if claim.mimeAttachments[0].MediaType != "text/markdown" || claim.mimeAttachments[0].Charset != "utf-8" ||
		claim.mimeAttachments[1].MediaType != "application/octet-stream" || claim.mimeAttachments[1].Charset != "" ||
		claim.mimeAttachments[2].MediaType != "application/octet-stream" || claim.mimeAttachments[2].Charset != "" ||
		claim.mimeAttachments[3].MediaType != "application/pdf" || claim.mimeAttachments[3].Charset != "" {
		t.Fatalf("unexpected persisted v2 attachment decisions: %+v", claim.mimeAttachments)
	}

	// Remove all original attachment files before verification & reconciliation.
	for _, path := range []string{mdPath, csvPath, emlPath, pdfPath} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("Remove(%s): %v", path, err)
		}
	}

	storedDraft, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatalf("GetDraft: %v", err)
	}

	// Canonicalized uppercase quoted charset in Sent candidate still matches.
	canonicalizedRaw := strings.Replace(string(capturedRaw), "Content-Type: text/markdown; charset=utf-8", `Content-Type: TEXT/MARKDOWN; charset="UTF-8"`, 1)
	if err := verifySentMessageIdentityForAttempt(strings.NewReader(canonicalizedRaw), storedDraft, *claim); err != nil {
		t.Fatalf("verifySentMessageIdentityForAttempt(canonicalized charset): %v", err)
	}

	// Negative mutations must all fail with send_identity_mismatch.
	mutations := []struct {
		name string
		raw  string
	}{
		{
			name: "substituted base type",
			raw:  strings.Replace(string(capturedRaw), "Content-Type: text/markdown; charset=utf-8", "Content-Type: text/plain; charset=utf-8", 1),
		},
		{
			name: "removed charset",
			raw:  strings.Replace(string(capturedRaw), "Content-Type: text/markdown; charset=utf-8", "Content-Type: text/markdown", 1),
		},
		{
			name: "changed charset",
			raw:  strings.Replace(string(capturedRaw), "Content-Type: text/markdown; charset=utf-8", "Content-Type: text/markdown; charset=iso-8859-1", 1),
		},
		{
			name: "unexpected charset added",
			raw:  strings.Replace(string(capturedRaw), "Content-Type: application/pdf", "Content-Type: application/pdf; charset=utf-8", 1),
		},
		{
			name: "changed payload bytes",
			raw:  strings.Replace(string(capturedRaw), base64.StdEncoding.EncodeToString([]byte("# Hello\n")), base64.StdEncoding.EncodeToString([]byte("# World\n")), 1),
		},
	}
	for _, tc := range mutations {
		if err := verifySentMessageIdentityForAttempt(strings.NewReader(tc.raw), storedDraft, *claim); errorCode(err) != "send_identity_mismatch" {
			t.Errorf("%s: error = %v, want send_identity_mismatch", tc.name, err)
		}
	}

	// Swapped attachment order must also fail.
	swappedDraft := storedDraft
	swappedDraft.Attachments = []DraftAttachment{storedDraft.Attachments[1], storedDraft.Attachments[0], storedDraft.Attachments[2], storedDraft.Attachments[3]}
	if err := verifySentMessageIdentityForAttempt(bytes.NewReader(capturedRaw), swappedDraft, *claim); errorCode(err) != "send_fingerprint_mismatch" {
		t.Errorf("swapped draft order: error = %v, want send_fingerprint_mismatch", err)
	}
	// Swapped order in Sent candidate fails with send_identity_mismatch.
	swappedRaw := swapFirstTwoAttachmentParts(t, capturedRaw)
	if err := verifySentMessageIdentityForAttempt(bytes.NewReader(swappedRaw), storedDraft, *claim); errorCode(err) != "send_identity_mismatch" {
		t.Errorf("swapped Sent candidate order: error = %v, want send_identity_mismatch", err)
	}

	// Reconcile against matching Sent copy succeeds without original files or SMTP retry.
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:       77,
		fetchRaw:  capturedRaw,
	}
	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || !result.Reconciled || result.DraftRetained {
		t.Fatalf("ReconcileDraft() = %+v, err=%v", result, err)
	}
	if submitter.calls != 1 {
		t.Fatalf("submitter calls = %d, want 1 (no resubmission)", submitter.calls)
	}
}

func swapFirstTwoAttachmentParts(t *testing.T, raw []byte) []byte {
	t.Helper()
	msg, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	boundary := "--" + params["boundary"]
	segments := strings.Split(string(raw), boundary)
	// segments[0]=headers, [1]=multipart/alternative, [2]=att0, [3]=att1, ...
	if len(segments) < 5 {
		t.Fatalf("expected at least 5 boundary segments, got %d", len(segments))
	}
	segments[2], segments[3] = segments[3], segments[2]
	return []byte(strings.Join(segments, boundary))
}

func TestMIMEV2SentMirrorSpoolRetryWithoutSMTPSubmission(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attDir := t.TempDir()
	emlPath := filepath.Join(attDir, "nested.eml")
	if err := os.WriteFile(emlPath, []byte("From: a@example.com\r\nSubject: Inner\r\n\r\nExact\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	submitter := &stubSubmitter{
		evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"},
	}
	mirror := &stubMirror{
		err: errors.New("temporary IMAP mirror refusal"),
	}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Input: DraftInput{
			From:        "sender@icloud.com",
			To:          []Recipient{{Address: "recipient@example.com"}},
			Subject:     "Spool retry",
			Body:        "Body",
			Attachments: []string{emlPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{
		Ref:              draft.Ref,
		ExpectedRevision: draft.Revision,
	}); err == nil {
		t.Fatal("SendDraft() error = nil, want mirror pending error")
	}
	if submitter.calls != 1 {
		t.Fatalf("submitter calls = %d, want 1", submitter.calls)
	}
	submittedBytes := append([]byte(nil), submitter.lastMessage...)

	// Remove original attachment file; Sent-mirror retry must stream from the retained recovery spool.
	if err := os.Remove(emlPath); err != nil {
		t.Fatal(err)
	}
	mirror.err = nil
	mirror.evidence = transport.AppendEvidence{Mailbox: "Sent Messages", UIDValidity: 77, UID: 9, Appended: true}
	service.send.Imap = &reconcileImapStub{
		mailboxes:     []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:           9,
		searchResults: []int{0, 1},
		fetchRaw:      submittedBytes,
	}

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || !result.Reconciled || result.DraftRetained {
		t.Fatalf("ReconcileDraft(spool retry) = %+v, err=%v", result, err)
	}
	if submitter.calls != 1 {
		t.Fatalf("submitter calls after spool retry = %d, want 1", submitter.calls)
	}
	if !bytes.Equal(mirror.lastMessage, submittedBytes) {
		t.Fatal("mirrored spool bytes differed from original submitted message")
	}
}

func TestMIMEV1LegacyClaimReconciliationAndIsolation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attDir := t.TempDir()
	txtPath := filepath.Join(attDir, "legacy.txt")
	pdfPath := filepath.Join(attDir, "legacy.pdf")
	if err := os.WriteFile(txtPath, []byte("legacy text"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	submitter := &stubSubmitter{}
	service := newTransportService(root, submitter, nil, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Input: DraftInput{
			From:        "sender@icloud.com",
			To:          []Recipient{{Address: "recipient@example.com"}},
			Subject:     "Legacy v1 claim",
			Body:        "Body",
			Attachments: []string{txtPath, pdfPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	messageID := "<legacy-v1@icloud.com>"
	legacyFingerprint, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint: %v", err)
	}
	// Write a genuine pre-change mime-v1 claim (no mime_policy or mime_attachments fields).
	if _, err := beginSendAttempt(sendAttemptOptions{
		Root:                root,
		Ref:                 draft.Ref,
		DraftRevision:       draft.Revision,
		MessageID:           messageID,
		EnvelopeFingerprint: envelopeFingerprint(draft, messageID),
		MIMEFingerprint:     legacyFingerprint,
		RecoveryIdentity:    &SendRecoveryIdentity{Host: "imap.mail.me.com", Port: 993, Username: "sender@icloud.com"},
	}); err != nil {
		t.Fatalf("beginSendAttempt(legacy): %v", err)
	}
	claimPath := filepath.Join(root, draft.Ref+".send-claim")
	claimBefore, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(claimBefore), "mime_policy") || strings.Contains(string(claimBefore), "mime_attachments") {
		t.Fatalf("legacy claim unexpectedly contains v2 fields: %s", claimBefore)
	}

	// Historical message with charset on text/plain attachment (and non-UTF-8 charset) still reconciles in mime-v1.
	historicalRaw := []byte("From: sender@icloud.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: Legacy v1 claim\r\n" +
		"Message-ID: " + messageID + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n" +
		"--mix\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n" +
		"--mix\r\nContent-Type: text/plain; charset=iso-8859-1\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"legacy.txt\"\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte("legacy text")) + "\r\n" +
		"--mix\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"legacy.pdf\"\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte("%PDF-1.4")) + "\r\n" +
		"--mix--\r\n")

	// First verify a wrong candidate fails without rewriting claim or calling SMTP.
	wrongCandidate := strings.Replace(string(historicalRaw), "Content-Type: application/pdf", "Content-Type: application/octet-stream", 1)
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:       88,
		fetchRaw:  []byte(wrongCandidate),
	}
	if _, err := service.ReconcileDraft(context.Background(), draft.Ref); errorCode(err) != "send_identity_mismatch" {
		t.Fatalf("ReconcileDraft(wrong legacy candidate) error = %v, want send_identity_mismatch", err)
	}
	claimAfterFail, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(claimBefore, claimAfterFail) {
		t.Fatalf("failed legacy reconcile rewrote claim:\nbefore=%s\nafter=%s", claimBefore, claimAfterFail)
	}
	if submitter.calls != 0 {
		t.Fatalf("submitter calls = %d, want 0", submitter.calls)
	}

	// Now verify the matching historical message reconciles cleanly without SMTP submission.
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:       88,
		fetchRaw:  historicalRaw,
	}
	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || !result.Reconciled || result.DraftRetained {
		t.Fatalf("ReconcileDraft(matching legacy candidate) = %+v, err=%v", result, err)
	}
	if submitter.calls != 0 {
		t.Fatalf("submitter calls = %d, want 0", submitter.calls)
	}
}

func TestReadSendAttemptStrictMIMEPolicyValidationAndPublicJSON(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	attDir := t.TempDir()
	txtPath := filepath.Join(attDir, "a.txt")
	if err := os.WriteFile(txtPath, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Input: DraftInput{
			From:        "sender@icloud.com",
			To:          []Recipient{{Address: "recipient@example.com"}},
			Subject:     "Strict claim decoding",
			Body:        "Body",
			Attachments: []string{txtPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	now := time.Now().UTC()
	validDigest := draft.Attachments[0].SHA256
	claimPath := filepath.Join(root, draft.Ref+".send-claim")

	invalidClaims := []struct {
		name  string
		claim storedSendAttempt
	}{
		{
			name: "unknown policy",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: "mime-v3",
				Attempt: SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "explicit mime-v1 rejected",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: "mime-v1",
				Attempt: SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "v2 missing fingerprint",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2,
				Attempt: SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown},
			},
		},
		{
			name: "legacy with mime_attachments",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref,
				MIMEAttachments: []sendAttachmentMIME{{Index: 0, Filename: "a.txt", Size: 5, SHA256: validDigest, MediaType: "text/plain", Charset: "utf-8"}},
				Attempt:         SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "v2 non-sequential index",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2,
				MIMEAttachments: []sendAttachmentMIME{{Index: 1, Filename: "a.txt", Size: 5, SHA256: validDigest, MediaType: "text/plain", Charset: "utf-8"}},
				Attempt:         SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "v2 composite media type",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2,
				MIMEAttachments: []sendAttachmentMIME{{Index: 0, Filename: "a.eml", Size: 5, SHA256: validDigest, MediaType: "message/rfc822"}},
				Attempt:         SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "v2 non-canonical media type",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2,
				MIMEAttachments: []sendAttachmentMIME{{Index: 0, Filename: "a.txt", Size: 5, SHA256: validDigest, MediaType: "TEXT/PLAIN"}},
				Attempt:         SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
		{
			name: "v2 non-canonical charset",
			claim: storedSendAttempt{
				Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2,
				MIMEAttachments: []sendAttachmentMIME{{Index: 0, Filename: "a.txt", Size: 5, SHA256: validDigest, MediaType: "text/plain", Charset: "UTF-8"}},
				Attempt:         SendAttempt{ID: "send_1", StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MIMEFingerprint: "abc"},
			},
		},
	}

	for _, tc := range invalidClaims {
		payload, err := json.Marshal(tc.claim)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(claimPath, append(payload, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSendAttempt(context.Background(), root, draft.Ref); err == nil {
			t.Errorf("%s: readSendAttempt() succeeded, want rejection", tc.name)
		}
		if _, err := readDraftSummary(context.Background(), draft.Ref, draftStorageFor(root)); err == nil {
			t.Errorf("%s: readDraftSummary() succeeded, want rejection", tc.name)
		}
	}

	// Write a valid v2 claim and confirm public Draft / DraftSummary JSON omit internal claim fields.
	decisions := []sendAttachmentMIME{{Index: 0, Filename: "a.txt", Size: 5, SHA256: validDigest, MediaType: "text/plain", Charset: "utf-8"}}
	fp, err := draftMIMEFingerprintForDecisions(draft, decisions)
	if err != nil {
		t.Fatal(err)
	}
	validClaim := storedSendAttempt{
		Version: 1, DraftRef: draft.Ref, MIMEPolicy: semanticMIMEFingerprintVersionV2, MIMEAttachments: decisions,
		Attempt: SendAttempt{ID: "send_valid", DraftRevision: draft.Revision, StartedAt: now, UpdatedAt: now, Outcome: SendOutcomeUnknown, MessageID: "<valid@example.com>", MIMEFingerprint: fp},
	}
	payload, err := json.Marshal(validClaim)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claimPath, append(payload, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	inspected, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil || inspected.SendAttempt == nil {
		t.Fatalf("GetDraft(valid v2): draft=%+v err=%v", inspected, err)
	}
	if inspected.SendAttempt.mimePolicy != semanticMIMEFingerprintVersionV2 || len(inspected.SendAttempt.mimeAttachments) != 1 {
		t.Fatalf("in-memory v2 claim metadata lost: %+v", inspected.SendAttempt)
	}
	publicDraftJSON, err := json.Marshal(inspected)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(publicDraftJSON), "mime_policy") || strings.Contains(string(publicDraftJSON), "mime_attachments") {
		t.Fatalf("public Draft JSON leaked internal MIME policy fields: %s", publicDraftJSON)
	}
	summary, err := readDraftSummary(context.Background(), draft.Ref, draftStorageFor(root))
	if err != nil || summary.SendAttempt == nil {
		t.Fatalf("readDraftSummary(valid v2): summary=%+v err=%v", summary, err)
	}
	publicSummaryJSON, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(publicSummaryJSON), "mime_policy") || strings.Contains(string(publicSummaryJSON), "mime_attachments") {
		t.Fatalf("public DraftSummary JSON leaked internal MIME policy fields: %s", publicSummaryJSON)
	}
}
