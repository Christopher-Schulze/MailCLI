package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/mailref"
)

type stubForwardSource struct {
	thread              ThreadSource
	message             Message
	bodyComplete        bool
	attachmentsComplete bool
	payloads            map[string][]byte
	saveErr             map[string]error
	onSave              func(ctx context.Context, attachmentID, outputPath string) error
	verifyErr           error
	verifyCalls         int
	closed              bool
}

func (s *stubForwardSource) ThreadSource() ThreadSource { return s.thread }
func (s *stubForwardSource) Message() Message           { return s.message }
func (s *stubForwardSource) BodyComplete() bool         { return s.bodyComplete }
func (s *stubForwardSource) AttachmentsComplete() bool  { return s.attachmentsComplete }
func (s *stubForwardSource) VerifyIdentity(ctx context.Context) error {
	s.verifyCalls++
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.verifyErr
}
func (s *stubForwardSource) Close() error {
	s.closed = true
	return nil
}
func (s *stubForwardSource) SaveAttachmentTo(ctx context.Context, attachmentID string, outputPath string) error {
	if s.onSave != nil {
		if err := s.onSave(ctx, attachmentID, outputPath); err != nil {
			return err
		}
	}
	if err := s.saveErr[attachmentID]; err != nil {
		return err
	}
	data, ok := s.payloads[attachmentID]
	if !ok {
		return &OperationError{Code: "not_found", Message: "missing attachment " + attachmentID}
	}
	return os.WriteFile(outputPath, data, 0o600)
}

type forwardTestGateway struct {
	gatewayStub
	accounts       []Account
	thread         ThreadSource
	source         *stubForwardSource
	openCalls      int
	threadCalls    int
	lastIncludeOrg bool
	lastIncludeAtt bool
}

func (g *forwardTestGateway) ListAccounts(context.Context) ([]Account, error) {
	return g.accounts, nil
}

func (g *forwardTestGateway) MessageThreadSource(context.Context, string) (ThreadSource, error) {
	g.threadCalls++
	return g.thread, nil
}

func (g *forwardTestGateway) OpenForwardSource(_ context.Context, _ string, includeOriginal, includeAttachments bool) (ForwardSource, error) {
	g.openCalls++
	g.lastIncludeOrg = includeOriginal
	g.lastIncludeAtt = includeAttachments
	return g.source, nil
}

func forwardTestSourceRef(t *testing.T) (string, string) {
	t.Helper()
	accountRef, err := mailref.EncodeAccount("acct-fwd")
	if err != nil {
		t.Fatal(err)
	}
	msgRef, err := mailref.EncodeMessage(mailref.Message{
		AccountID:              "acct-fwd",
		MailboxPath:            []string{"INBOX"},
		LibraryID:              "42",
		ExpectedStoreUUID:      "11111111-1111-1111-1111-111111111111",
		ExpectedStoreMailboxID: 1,
		ExpectedStoreMessageID: 42,
		ExpectedStoreGlobalID:  42,
	})
	if err != nil {
		t.Fatal(err)
	}
	return accountRef, msgRef
}

func TestCreateForwardDraftFixedPlainAndHTMLQuoteAndCIDPlaceholders(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	draftRoot := filepath.Join(base, "drafts")
	configDir := filepath.Join(base, "config")
	accountRef, sourceRef := forwardTestSourceRef(t)

	sigStore := NewSignatureStore(configDir)
	if _, err := sigStore.Set(ctx, Signature{
		AccountID: "acct-fwd",
		From:      "sender@example.com",
		Format:    DraftBodyPlain,
		Body:      "Best regards,\nAlice",
	}); err != nil {
		t.Fatal(err)
	}

	rawHTML := `<html><head><style>.x{color:red}</style></head><body>` +
		`<p>Hello <img src="cid:logo%40example.com" alt="Secret Alt Logo"> world!</p>` +
		`<p>Unnamed <img src="cid:unknown@example.com" alt="Hidden Alt"></p>` +
		`<p>Unsafe <img src="cid:unsafe@example.com" alt="Evil Alt"></p>` +
		`<p>Escaped <img src="cid:angle@example.com" alt="Angle Alt"></p>` +
		`<p>Remote <img src="https://tracker.example/pixel.png" alt="Pixel"></p>` +
		`</body></html>`

	thread := ThreadSource{
		Subject:     "Q3 Plan",
		Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
		From:        "März Sender <orig@example.com>",
		FromDisplay: "März Sender <orig@example.com>",
		To:          []Recipient{{Name: "Alice", Address: "sender@example.com"}},
		CC:          []Recipient{{Name: "Carol", Address: "carol@example.com"}},
		MessageID:   "<orig-1@example.com>",
	}
	source := &stubForwardSource{
		thread: thread,
		message: Message{
			Summary: MessageSummary{
				Ref:     sourceRef,
				Subject: "Q3 Plan",
				Sender:  "März Sender <orig@example.com>",
			},
			To:        thread.To,
			CC:        thread.CC,
			BCC:       []Recipient{{Name: "Secret Bcc", Address: "secret-bcc@example.com"}},
			DraftHTML: rawHTML,
			InlineContentIDs: map[string]string{
				"logo@example.com":   "logo.png",
				"unsafe@example.com": "../evil.png",
				"angle@example.com":  "a<b>&c.png",
			},
			ContentComplete: true,
		},
		bodyComplete:        true,
		attachmentsComplete: true,
	}
	gateway := &forwardTestGateway{
		accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
		thread:   thread,
		source:   source,
	}
	service := NewServiceWithTransport(gateway, draftRoot, SendTransport{Signatures: sigStore})

	// 1. Rich (markdown) draft with nonempty preface + quote + signature.
	richDraft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
		SourceRef:       sourceRef,
		IncludeOriginal: true,
		Input: DraftInput{
			To:         []Recipient{{Address: "bob@example.com"}},
			Body:       "Please review **below**.",
			BodyFormat: DraftBodyMarkdown,
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(rich): %v", err)
	}
	if !source.closed || source.verifyCalls != 1 {
		t.Fatalf("source closed=%t verifyCalls=%d", source.closed, source.verifyCalls)
	}
	if richDraft.Subject != "Fwd: Q3 Plan" || richDraft.From != "sender@example.com" {
		t.Fatalf("derived fields: subject=%q from=%q", richDraft.Subject, richDraft.From)
	}
	// Verify fixed plain layout order: preface -> blank line -> quote -> blank line -> signature.
	wantHeader := strings.Join([]string{
		"---------- Forwarded message ----------",
		"From: März Sender <orig@example.com>",
		"Date: Tue, 29 Sep 2026 08:15:00 +0000",
		"Subject: Q3 Plan",
		"To: Alice <sender@example.com>",
		"Cc: Carol <carol@example.com>",
	}, "\n")
	if !strings.HasPrefix(richDraft.Body, "Please review below.\n\n"+wantHeader+"\n\n") {
		t.Fatalf("unexpected plain body prefix:\n%s", richDraft.Body)
	}
	if !strings.HasSuffix(richDraft.Body, "\n\n-- \nBest regards,\nAlice") {
		t.Fatalf("signature did not follow quote in plain body:\n%s", richDraft.Body)
	}
	for _, want := range []string{"[image: logo.png]", "[image]", "[image: a<b>&c.png]"} {
		if !strings.Contains(richDraft.Body, want) {
			t.Errorf("plain body missing %q:\n%s", want, richDraft.Body)
		}
	}
	for _, forbidden := range []string{"Secret Alt Logo", "Hidden Alt", "Evil Alt", "Angle Alt", "secret-bcc@example.com", "Bcc:"} {
		if strings.Contains(richDraft.Body, forbidden) || strings.Contains(richDraft.BodyHTML, forbidden) {
			t.Errorf("draft leaked forbidden string %q:\nplain=%s\nhtml=%s", forbidden, richDraft.Body, richDraft.BodyHTML)
		}
	}
	// Verify HTML layout: header <p> with <br>, one <blockquote>, escaped placeholder, signature after quote, remote img removed.
	wantHTMLHeader := "<p>---------- Forwarded message ----------<br>" +
		"From: März Sender &lt;orig@example.com&gt;<br>" +
		"Date: Tue, 29 Sep 2026 08:15:00 +0000<br>" +
		"Subject: Q3 Plan<br>" +
		"To: Alice &lt;sender@example.com&gt;<br>" +
		"Cc: Carol &lt;carol@example.com&gt;</p><blockquote>"
	if !strings.Contains(richDraft.BodyHTML, wantHTMLHeader) {
		t.Fatalf("HTML missing fixed header+blockquote:\n%s", richDraft.BodyHTML)
	}
	if !strings.Contains(richDraft.BodyHTML, "[image: a&lt;b&gt;&amp;c.png]") {
		t.Fatalf("HTML did not escape special chars in placeholder:\n%s", richDraft.BodyHTML)
	}
	if strings.Contains(richDraft.BodyHTML, "<img") || strings.Contains(richDraft.BodyHTML, "tracker.example") {
		t.Fatalf("HTML retained live or remote img:\n%s", richDraft.BodyHTML)
	}
	quoteIdx := strings.Index(richDraft.BodyHTML, "<blockquote>")
	sigIdx := strings.Index(richDraft.BodyHTML, `<div class="mailcli-signature">`)
	if quoteIdx < 0 || sigIdx < 0 || quoteIdx >= sigIdx {
		t.Fatalf("quote (%d) must precede signature (%d) in HTML:\n%s", quoteIdx, sigIdx, richDraft.BodyHTML)
	}
	// EditableBodySource exposes authored preface only; reload & update keep single quote and single signature.
	if richDraft.EditableBodySource() != "Please review **below**." {
		t.Fatalf("EditableBodySource = %q", richDraft.EditableBodySource())
	}
	reloaded, err := service.GetDraft(richDraft.Ref)
	if err != nil || reloaded.Revision != richDraft.Revision || reloaded.Body != richDraft.Body || reloaded.BodyHTML != richDraft.BodyHTML {
		t.Fatalf("reload mismatch: err=%v rev=%s", err, reloaded.Revision)
	}
	updated, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref:              richDraft.Ref,
		ExpectedRevision: richDraft.Revision,
		Input: DraftInput{
			AccountRef: richDraft.AccountRef,
			From:       richDraft.From,
			To:         richDraft.To,
			Subject:    richDraft.Subject,
			Body:       "Updated preface.",
			BodyFormat: DraftBodyMarkdown,
		},
	})
	if err != nil {
		t.Fatalf("UpdateDraftContext: %v", err)
	}
	if gateway.openCalls != 1 {
		t.Fatalf("update re-fetched original source: openCalls=%d", gateway.openCalls)
	}
	if strings.Count(updated.Body, "---------- Forwarded message ----------") != 1 ||
		strings.Count(updated.Body, "-- \nBest regards,\nAlice") != 1 {
		t.Fatalf("update duplicated quote or signature:\n%s", updated.Body)
	}

	// 2. Plain draft with empty preface and NO Cc omits Cc line and has no leading blank line.
	plainText := "Line one\r\nLine two"
	plainSource := &stubForwardSource{
		thread: ThreadSource{
			Subject:     "Plain Note",
			Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
			FromDisplay: "orig@example.com",
			To:          []Recipient{{Address: "sender@example.com"}},
			MessageID:   "<orig-2@example.com>",
		},
		message: Message{
			Summary:         MessageSummary{Ref: sourceRef, Subject: "Plain Note"},
			DraftPlain:      &plainText,
			Content:         plainText,
			ContentComplete: true,
		},
		bodyComplete:        true,
		attachmentsComplete: true,
	}
	gateway.source = plainSource
	plainDraft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
		SourceRef:       sourceRef,
		IncludeOriginal: true,
		NoSignature:     true,
		Input: DraftInput{
			To:         []Recipient{{Address: "bob@example.com"}},
			Body:       "",
			BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(plain empty preface): %v", err)
	}
	wantPlain := strings.Join([]string{
		"---------- Forwarded message ----------",
		"From: orig@example.com",
		"Date: Tue, 29 Sep 2026 08:15:00 +0000",
		"Subject: Plain Note",
		"To: sender@example.com",
		"",
		"Line one",
		"Line two",
	}, "\n")
	if plainDraft.Body != wantPlain || plainDraft.BodyHTML != "" || plainDraft.EditableBodySource() != "" {
		t.Fatalf("plain empty-preface mismatch:\ngot:\n%q\nwant:\n%q\nhtml=%q source=%q",
			plainDraft.Body, wantPlain, plainDraft.BodyHTML, plainDraft.EditableBodySource())
	}
}

func TestCreateForwardDraftAttachmentsOwnershipDuplicatesUnsafeNamesUpdateAndSendMIME(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	draftRoot := filepath.Join(base, "drafts")
	accountRef, sourceRef := forwardTestSourceRef(t)

	explicitPath := filepath.Join(base, "notes.txt")
	if err := os.WriteFile(explicitPath, []byte("caller-owned notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	pdfA := []byte("%PDF-1.4\nfirst-report\n")
	pdfB := []byte("%PDF-1.4\nsecond-report-same-name\n")
	pdfCase := []byte("%PDF-1.4\ncase-variant-report\n")
	mdBytes := []byte("# Heading\nValid UTF-8 markdown\n")
	unsafeBytes := []byte("unsafe-name-payload")

	thread := ThreadSource{
		Subject:     "Attachments",
		Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
		FromDisplay: "orig@example.com",
		To:          []Recipient{{Address: "sender@example.com"}},
		MessageID:   "<att-1@example.com>",
	}
	source := &stubForwardSource{
		thread: thread,
		message: Message{
			Summary:         MessageSummary{Ref: sourceRef, Subject: "Attachments"},
			Content:         "See files.",
			ContentComplete: true,
			Attachments: []Attachment{
				{ID: "2", Name: "report.pdf", Size: int64(len(pdfA)), SizeKnown: true, Downloaded: true},
				{ID: "3", Name: "report.pdf", Size: int64(len(pdfB)), SizeKnown: true, Downloaded: true},
				{ID: "4", Name: "Report.pdf", Size: int64(len(pdfCase)), SizeKnown: true, Downloaded: true},
				{ID: "5", Name: "readme.md", Size: int64(len(mdBytes)), SizeKnown: true, Downloaded: true},
				{ID: "6", Name: "../../../etc/evil\r\nname.bin", Size: int64(len(unsafeBytes)), SizeKnown: true, Downloaded: true},
			},
		},
		payloads: map[string][]byte{
			"2": pdfA,
			"3": pdfB,
			"4": pdfCase,
			"5": mdBytes,
			"6": unsafeBytes,
		},
		bodyComplete:        true,
		attachmentsComplete: true,
	}
	gateway := &forwardTestGateway{
		accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
		thread:   thread,
		source:   source,
	}
	service := NewServiceWithDraftRoot(gateway, draftRoot)

	draft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
		SourceRef:          sourceRef,
		IncludeOriginal:    true,
		IncludeAttachments: true,
		NoSignature:        true,
		Input: DraftInput{
			To:          []Recipient{{Address: "bob@example.com"}},
			Body:        "Forwarding files.",
			BodyFormat:  DraftBodyPlain,
			Attachments: []string{explicitPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft: %v", err)
	}
	if len(draft.Attachments) != 6 {
		t.Fatalf("attachments count = %d, want 6", len(draft.Attachments))
	}
	// Index 0 is caller-owned explicit attachment (no explicit Filename field).
	if draft.Attachments[0].Path != explicitPath || draft.Attachments[0].Filename != "" ||
		draft.Attachments[0].EffectiveFilename() != "notes.txt" {
		t.Fatalf("explicit attachment = %+v", draft.Attachments[0])
	}
	ownedDir := filepath.Join(draftRoot, draft.Ref+".attachments")
	seenPaths := map[string]bool{}
	wantNames := []string{"report.pdf", "report.pdf", "Report.pdf", "readme.md"}
	wantPayloads := [][]byte{pdfA, pdfB, pdfCase, mdBytes, unsafeBytes}
	for i := 1; i < len(draft.Attachments); i++ {
		att := draft.Attachments[i]
		if filepath.Dir(att.Path) != ownedDir {
			t.Fatalf("attachment %d not in owned dir: %q", i, att.Path)
		}
		lowerPath := strings.ToLower(att.Path)
		if seenPaths[lowerPath] {
			t.Fatalf("case-folded duplicate managed path %q", att.Path)
		}
		seenPaths[lowerPath] = true
		if i-1 < len(wantNames) && att.Filename != wantNames[i-1] {
			t.Fatalf("attachment %d Filename = %q, want %q", i, att.Filename, wantNames[i-1])
		}
		if !validDraftAttachmentFilename(att.Filename) {
			t.Fatalf("attachment %d unsafe Filename = %q", i, att.Filename)
		}
		diskBytes, err := os.ReadFile(att.Path)
		if err != nil || !bytes.Equal(diskBytes, wantPayloads[i-1]) {
			t.Fatalf("attachment %d disk bytes mismatch: err=%v got=%q", i, err, diskBytes)
		}
	}
	// Verify staging directory was cleaned up.
	entries, err := os.ReadDir(filepath.Dir(draftRoot))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".mailcli-adopt-") {
			t.Fatalf("staging dir left behind: %s", entry.Name())
		}
	}

	// Verify revision changes when Filename changes, and legacy drafts without Filename keep exact preimage.
	mutated := draft
	mutated.Attachments = append([]DraftAttachment(nil), draft.Attachments...)
	mutated.Attachments[1].Filename = "renamed-report.pdf"
	if err := refreshDraftRevision(&mutated); err != nil {
		t.Fatal(err)
	}
	if mutated.Revision == draft.Revision {
		t.Fatal("changing attachment Filename did not change draft revision")
	}

	// Verify UpdateDraft preserves Filename for unchanged owned attachments, and NEVER inherits for a replaced file!
	otherPath := filepath.Join(base, "replacement.bin")
	if err := os.WriteFile(otherPath, []byte("brand new file"), 0o600); err != nil {
		t.Fatal(err)
	}
	updated, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref:              draft.Ref,
		ExpectedRevision: draft.Revision,
		Input: DraftInput{
			AccountRef: draft.AccountRef,
			From:       draft.From,
			To:         draft.To,
			Subject:    draft.Subject,
			Body:       "Edited preface.",
			BodyFormat: DraftBodyPlain,
			// Swap positions of owned attachments 2 & 1, replace slot 3 with a brand new external file.
			Attachments: []string{explicitPath, draft.Attachments[2].Path, draft.Attachments[1].Path, otherPath, draft.Attachments[4].Path},
		},
	})
	if err != nil {
		t.Fatalf("UpdateDraftContext: %v", err)
	}
	if updated.Attachments[0].Filename != "" ||
		updated.Attachments[1].Filename != "report.pdf" ||
		updated.Attachments[2].Filename != "report.pdf" ||
		updated.Attachments[3].Filename != "" ||
		updated.Attachments[4].Filename != "readme.md" {
		t.Fatalf("updated attachment filenames = %+v", updated.Attachments)
	}

	// Verify controlled MIME composition + TASK 820 deterministic typing uses EffectiveFilename()!
	composed, err := composeDraftSpool(ctx, updated, "<send-1@example.com>")
	if err != nil {
		t.Fatalf("composeDraftSpool: %v", err)
	}
	defer func() { _ = composed.Remove() }()
	if len(composed.attachmentMIME) != 5 {
		t.Fatalf("attachmentMIME = %+v", composed.attachmentMIME)
	}
	if composed.attachmentMIME[1].Filename != "report.pdf" || composed.attachmentMIME[1].MediaType != "application/pdf" ||
		composed.attachmentMIME[4].Filename != "readme.md" || composed.attachmentMIME[4].MediaType != "text/markdown" || composed.attachmentMIME[4].Charset != "utf-8" {
		t.Fatalf("MIME decisions did not use EffectiveFilename: %+v", composed.attachmentMIME)
	}
	reader, err := composed.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	parsedMsg, err := stdmail.ReadMessage(reader)
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(parsedMsg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(parsedMsg.Body, params["boundary"])
	var emittedNames []string
	for {
		part, nextErr := mr.NextPart()
		if nextErr != nil {
			break
		}
		_, dispParams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if fn := dispParams["filename"]; fn != "" {
			emittedNames = append(emittedNames, fn)
		}
	}
	wantEmitted := []string{"notes.txt", "report.pdf", "report.pdf", "replacement.bin", "readme.md"}
	if strings.Join(emittedNames, ",") != strings.Join(wantEmitted, ",") {
		t.Fatalf("emitted MIME attachment filenames = %q, want %q", emittedNames, wantEmitted)
	}

	// Discard removes draft JSON and managed .attachments dir, keeping caller-owned explicitPath intact!
	if err := service.DiscardDraftContext(ctx, updated.Ref); err != nil {
		t.Fatalf("DiscardDraftContext: %v", err)
	}
	if _, err := os.Stat(ownedDir); !os.IsNotExist(err) {
		t.Fatalf("owned attachments dir still exists after discard: %v", err)
	}
	if _, err := os.Stat(explicitPath); err != nil {
		t.Fatalf("caller-owned attachment was touched by discard: %v", err)
	}
}

func TestLegacyDraftRevisionPreimageUnchangedAndTamperedFilenameRejected(t *testing.T) {
	base := canonicalTempDir(t)
	draftRoot := filepath.Join(base, "drafts")
	filePath := filepath.Join(base, "doc.pdf")
	data := []byte("pdf-bytes")
	if err := os.WriteFile(filePath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	legacy := Draft{
		Ref:        "draft_legacy01",
		Kind:       DraftKindNew,
		To:         []Recipient{{Address: "bob@example.com"}},
		CC:         []Recipient{},
		BCC:        []Recipient{},
		Subject:    "Legacy",
		Body:       "Hello",
		BodyFormat: DraftBodyPlain,
		Attachments: []DraftAttachment{{
			Path:   filePath,
			Size:   int64(len(data)),
			SHA256: hex.EncodeToString(sum[:]),
		}},
	}
	if err := refreshDraftRevision(&legacy); err != nil {
		t.Fatal(err)
	}
	// Manually compute the exact pre-TASK-823 preimage and verify byte-for-byte equality.
	parts := []string{
		"draft-review-v1", legacy.Ref, string(legacy.Kind), "", "", "", "false", "", "",
		legacy.Subject, string(legacy.BodyFormat), "", legacy.Body, "",
		"1", "", "bob@example.com", "0", "0",
		"1", filePath, fmt.Sprintf("%d", len(data)), hex.EncodeToString(sum[:]),
	}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(parts); err != nil {
		t.Fatal(err)
	}
	wantRev := "draft-review-v1:" + hex.EncodeToString(h.Sum(nil))
	if legacy.Revision != wantRev {
		t.Fatalf("legacy revision changed: got %s, want %s", legacy.Revision, wantRev)
	}

	// Tampered invalid Filename on disk must fail reload with draft_state_error.
	service := NewServiceWithDraftRoot(&forwardTestGateway{}, draftRoot)
	created, err := service.CreateDraft(CreateDraftRequest{
		NoSignature: true,
		Input: DraftInput{
			To:          []Recipient{{Address: "bob@example.com"}},
			Subject:     "Tamper",
			Body:        "Body",
			Attachments: []string{filePath},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(draftRoot, created.Ref+".json")
	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(rawJSON), `"size":`, `"filename":"../escape.pdf","size":`, 1)
	if err := os.WriteFile(jsonPath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetDraft(created.Ref); err == nil || errorCodeOf(err) != "draft_state_error" {
		t.Fatalf("tampered filename err = %v, want draft_state_error", err)
	}
}

func TestCreateForwardDraftFailureCasesCleanUpAndNeverPublish(t *testing.T) {
	ctx := context.Background()
	accountRef, sourceRef := forwardTestSourceRef(t)
	thread := ThreadSource{
		Subject:     "FailCases",
		Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
		FromDisplay: "orig@example.com",
		To:          []Recipient{{Address: "sender@example.com"}},
		MessageID:   "<fail-1@example.com>",
	}

	assertNoDraftOrStaging := func(t *testing.T, base, draftRoot string) {
		t.Helper()
		if entries, err := os.ReadDir(draftRoot); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "draft_") {
					t.Fatalf("unexpected draft artifact published: %s", e.Name())
				}
			}
		}
		if entries, err := os.ReadDir(base); err == nil {
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".mailcli-adopt-") {
					t.Fatalf("unexpected staging dir retained: %s", e.Name())
				}
			}
		}
	}

	t.Run("incomplete body fails with forward_source_incomplete", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary:      MessageSummary{Ref: sourceRef},
				MissingParts: []string{"1"},
			},
			bodyComplete:        false,
			attachmentsComplete: true,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		_, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:       sourceRef,
			IncludeOriginal: true,
			NoSignature:     true,
			Input:           DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
		})
		if err == nil || errorCodeOf(err) != "forward_source_incomplete" {
			t.Fatalf("err = %v, want forward_source_incomplete", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)
	})

	t.Run("unrequested missing attachments do not block quote-only forward", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		plain := "Complete body"
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary:      MessageSummary{Ref: sourceRef},
				DraftPlain:   &plain,
				Content:      plain,
				MissingParts: []string{"2"},
			},
			bodyComplete:        true,
			attachmentsComplete: false,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		draft, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:       sourceRef,
			IncludeOriginal: true,
			NoSignature:     true,
			Input:           DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
		})
		if err != nil || !strings.Contains(draft.Body, "Complete body") {
			t.Fatalf("quote-only forward failed: draft=%+v err=%v", draft, err)
		}
	})

	t.Run("per-part failure cleans staging and publishes nothing", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary: MessageSummary{Ref: sourceRef},
				Attachments: []Attachment{
					{ID: "2", Name: "ok.txt", Size: 2, SizeKnown: true, Downloaded: true},
					{ID: "3", Name: "broken.txt", Size: 2, SizeKnown: true, Downloaded: true},
				},
			},
			payloads:            map[string][]byte{"2": []byte("ok")},
			saveErr:             map[string]error{"3": &OperationError{Code: "attachment_not_downloaded", Message: "part 3 failed"}},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		_, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:          sourceRef,
			IncludeAttachments: true,
			NoSignature:        true,
			Input:              DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
		})
		if err == nil || errorCodeOf(err) != "attachment_not_downloaded" {
			t.Fatalf("err = %v, want attachment_not_downloaded", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)
	})

	t.Run("cancellation during staging cleans up", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		cancelCtx, cancel := context.WithCancel(ctx)
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary: MessageSummary{Ref: sourceRef},
				Attachments: []Attachment{
					{ID: "2", Name: "first.txt", Size: 5, SizeKnown: true, Downloaded: true},
					{ID: "3", Name: "second.txt", Size: 5, SizeKnown: true, Downloaded: true},
				},
			},
			payloads: map[string][]byte{"2": []byte("first"), "3": []byte("secon")},
			onSave: func(_ context.Context, id, _ string) error {
				if id == "2" {
					cancel()
				}
				return nil
			},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		_, err := svc.CreateForwardDraft(cancelCtx, CreateForwardDraftRequest{
			SourceRef:          sourceRef,
			IncludeAttachments: true,
			NoSignature:        true,
			Input:              DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
		})
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)
	})

	t.Run("stale identity before publication cleans staging and publishes nothing", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary:     MessageSummary{Ref: sourceRef},
				Attachments: []Attachment{{ID: "2", Name: "a.txt", Size: 1, SizeKnown: true, Downloaded: true}},
			},
			payloads:            map[string][]byte{"2": []byte("a")},
			verifyErr:           &OperationError{Code: "stale_reference", Message: "source moved"},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		_, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:          sourceRef,
			IncludeAttachments: true,
			NoSignature:        true,
			Input:              DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
		})
		if err == nil || errorCodeOf(err) != "stale_reference" {
			t.Fatalf("err = %v, want stale_reference", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)
	})

	t.Run("combined count and size bounds reject before staging", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		explicitPath := filepath.Join(base, "one.txt")
		if err := os.WriteFile(explicitPath, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		many := make([]Attachment, MaximumDraftAttachments)
		for i := range many {
			many[i] = Attachment{ID: fmt.Sprintf("%d", i+1), Name: fmt.Sprintf("f%d.txt", i), Size: 1, SizeKnown: true, Downloaded: true}
		}
		source := &stubForwardSource{
			thread:              thread,
			message:             Message{Summary: MessageSummary{Ref: sourceRef}, Attachments: many},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		svc := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, draftRoot)
		_, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:          sourceRef,
			IncludeAttachments: true,
			NoSignature:        true,
			Input:              DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi", Attachments: []string{explicitPath}},
		})
		if err == nil || !strings.Contains(err.Error(), "100 attachments") {
			t.Fatalf("count limit err = %v, want 100 attachments", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)

		// Combined known bytes > 512 MiB.
		source.message.Attachments = []Attachment{
			{ID: "2", Name: "huge.bin", Size: MaximumDraftAttachmentBytes, SizeKnown: true, Downloaded: true},
		}
		_, err = svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef:          sourceRef,
			IncludeAttachments: true,
			NoSignature:        true,
			Input:              DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi", Attachments: []string{explicitPath}},
		})
		if err == nil || !strings.Contains(err.Error(), "512 MiB") {
			t.Fatalf("size limit err = %v, want 512 MiB", err)
		}
		assertNoDraftOrStaging(t, base, draftRoot)
	})

	t.Run("interrupted publication retains staging and reports conservative evidence", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		if err := os.MkdirAll(draftRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		rootInfo, err := os.Lstat(draftRoot)
		if err != nil {
			t.Fatal(err)
		}
		stage, err := newAdoptionStaging(draftRoot, "draft_interrupt1", rootInfo)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage.path, "0-a.txt"), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := stage.root.Lstat("0-a.txt")
		if err != nil {
			t.Fatal(err)
		}
		stage.files = []adoptionStagedFile{{name: "0-a.txt", identity: info, draftIndex: 0, visibleName: "a.txt"}}
		gotErr := finishDraftForward(stage, "draft_interrupt1", true, errors.New("simulated publish sync failure"))
		var adoptErr *DraftAdoptionError
		if !errors.As(gotErr, &adoptErr) || !adoptErr.PublicationStarted || !adoptErr.StagingRetained {
			t.Fatalf("interrupted publication err = %#v, want DraftAdoptionError(PublicationStarted=true, StagingRetained=true)", gotErr)
		}
		if _, statErr := os.Stat(adoptErr.StagingPath); statErr != nil {
			t.Fatalf("staging path was removed despite interrupted publication: %v", statErr)
		}
	})
}
