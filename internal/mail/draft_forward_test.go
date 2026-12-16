package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"mailcli/internal/mailref"
	"mailcli/internal/transport"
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

type streamingForwardTestSource struct {
	*stubForwardSource
	visit func(ForwardAttachmentStage) (bool, error)
}

func (s *streamingForwardTestSource) StageMIMEAttachments(_ context.Context, stage ForwardAttachmentStage) (bool, error) {
	return s.visit(stage)
}

type forwardTestGateway struct {
	gatewayStub
	accounts       []Account
	thread         ThreadSource
	source         ForwardSource
	rawSource      []byte
	rawSourceErr   error
	writeRawFn     func(ctx context.Context, ref string, w io.Writer) error
	mu             sync.Mutex // guards the call records below, which concurrent forwards update
	openCalls      int
	threadCalls    int
	rawCalls       int
	lastIncludeOrg bool
	lastIncludeAtt bool
}

// ListAccounts returns a new slice per call, as the real gateways do: the
// service completes the listed accounts in place.
func (g *forwardTestGateway) ListAccounts(context.Context) ([]Account, error) {
	return slices.Clone(g.accounts), nil
}

func (g *forwardTestGateway) MessageThreadSource(context.Context, string) (ThreadSource, error) {
	g.mu.Lock()
	g.threadCalls++
	g.mu.Unlock()
	return g.thread, nil
}

func (g *forwardTestGateway) WriteRawSource(ctx context.Context, ref string, w io.Writer) error {
	g.mu.Lock()
	g.rawCalls++
	g.mu.Unlock()
	if g.writeRawFn != nil {
		return g.writeRawFn(ctx, ref, w)
	}
	if g.rawSourceErr != nil {
		return g.rawSourceErr
	}
	_, err := w.Write(g.rawSource)
	return err
}

func (g *forwardTestGateway) OpenForwardSource(_ context.Context, _ string, includeOriginal, includeAttachments bool) (ForwardSource, error) {
	g.mu.Lock()
	g.openCalls++
	g.lastIncludeOrg = includeOriginal
	g.lastIncludeAtt = includeAttachments
	g.mu.Unlock()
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
	reloaded, err := service.GetDraft(context.Background(), richDraft.Ref)
	if err != nil || reloaded.Revision != richDraft.Revision || reloaded.Body != richDraft.Body || reloaded.BodyHTML != richDraft.BodyHTML {
		t.Fatalf("reload mismatch: err=%v rev=%s", err, reloaded.Revision)
	}
	updated, err := service.UpdateDraft(ctx, UpdateDraftRequest{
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
		t.Fatalf("UpdateDraft: %v", err)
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
	updated, err := service.UpdateDraft(ctx, UpdateDraftRequest{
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
		t.Fatalf("UpdateDraft: %v", err)
	}
	if updated.Attachments[0].Filename != "" ||
		updated.Attachments[1].Filename != "report.pdf" ||
		updated.Attachments[2].Filename != "report.pdf" ||
		updated.Attachments[3].Filename != "" ||
		updated.Attachments[4].Filename != "readme.md" {
		t.Fatalf("updated attachment filenames = %+v", updated.Attachments)
	}

	// Verify controlled MIME composition + TASK 820 deterministic typing uses EffectiveFilename()!
	composed, err := composeDraftSpool(ctx, updated, "<send-1@example.com>", nil)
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
	if err := service.DiscardDraft(ctx, updated.Ref); err != nil {
		t.Fatalf("DiscardDraft: %v", err)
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
	created, err := service.CreateDraft(context.Background(), CreateDraftRequest{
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
	if _, err := service.GetDraft(context.Background(), created.Ref); err == nil || errorCodeOf(err) != "draft_state_error" {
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

	for _, tc := range []struct {
		name     string
		indexes  []int
		streamed bool
		want     string
	}{
		{"missing", []int{1}, true, "incomplete"}, {"duplicate", []int{0, 0}, true, "duplicate"}, {"negative", []int{-1}, true, "invalid"},
		{"too large", []int{2}, true, "invalid"}, {"partial fallback", []int{1}, false, "incomplete"}, {"reverse order", []int{1, 0}, true, ""}, {"clean fallback", nil, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := canonicalTempDir(t)
			root := filepath.Join(base, "drafts")
			parts := []Attachment{{ID: "1", Name: "first.txt", Size: 1, SizeKnown: true, Downloaded: true}, {ID: "2", Name: "second.txt", Size: 1, SizeKnown: true, Downloaded: true}}
			source := &streamingForwardTestSource{stubForwardSource: &stubForwardSource{thread: thread, message: Message{Summary: MessageSummary{Ref: sourceRef}, Attachments: parts}, bodyComplete: true, attachmentsComplete: true, payloads: map[string][]byte{"1": {'a'}, "2": {'b'}}}}
			source.visit = func(stage ForwardAttachmentStage) (bool, error) {
				for _, index := range tc.indexes {
					// A faulty backend may suppress a callback error.
					if err := stage(index, func(path string, _ int64) error { return source.SaveAttachmentTo(ctx, parts[index].ID, path) }); err != nil {
						break
					}
				}
				return tc.streamed, nil
			}
			svc := NewServiceWithDraftRoot(&forwardTestGateway{accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}}, source: source}, root)
			draft, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{SourceRef: sourceRef, IncludeAttachments: true, NoSignature: true, Input: DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"}})
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
				assertNoDraftOrStaging(t, base, root)
				return
			}
			if err != nil || len(draft.Attachments) != 2 || draft.Attachments[0].EffectiveFilename() != "first.txt" || draft.Attachments[1].EffectiveFilename() != "second.txt" {
				t.Fatalf("staging: %+v %v", draft.Attachments, err)
			}
		})
	}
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

func TestForwardEMLFilenameSanitization(t *testing.T) {
	tests := []struct {
		subject string
		want    string
	}{
		{"Angebot / März", "Angebot - März.eml"},
		{"Angebot / Ma\u0308rz", "Angebot - März.eml"}, // NFD -> NFC
		{"", "forwarded-message.eml"},
		{"   \t\r\n  ", "forwarded-message.eml"},
		{"/ \\ : * ? \" < > |", "forwarded-message.eml"},
		{"...", "forwarded-message.eml"},
		{"...Re: Q3\tReport:  Final...", "Re- Q3 Report- Final.eml"},
	}
	for _, tc := range tests {
		if got := forwardEMLFilename(tc.subject); got != tc.want {
			t.Errorf("forwardEMLFilename(%q) = %q, want %q", tc.subject, got, tc.want)
		}
	}
	// Long multibyte UTF-8 subject truncates cleanly on a UTF-8 boundary.
	longSubject := strings.Repeat("ü", 100) // 200 bytes
	gotLong := forwardEMLFilename(longSubject)
	if !strings.HasSuffix(gotLong, ".eml") || len(gotLong) > maximumForwardEMLStemBytes+4 || !validDraftAttachmentFilename(gotLong) {
		t.Fatalf("long multibyte filename invalid: len=%d val=%q", len(gotLong), gotLong)
	}
}

func buildComplexBitExactOriginalRFC() []byte {
	nested := "From: inner@example.com\r\nSubject: Inner RFC822\r\nMessage-ID: <inner@example.com>\r\n\r\nInner body\r\n"
	binPayload := base64.StdEncoding.EncodeToString([]byte{0x00, 0x01, 0xff, 0xfe, 0x42, 0x0a, 0x0d})
	return []byte(
		"Message-ID: <eml-orig-1@example.com>\r\n" +
			"From: =?UTF-8?B?TcOkcnogVGVhbQ==?= <orig@example.com>\r\n" +
			"To: Alice <sender@example.com>\r\n" +
			"Date: Tue, 29 Sep 2026 10:15:00 +0200\r\n" +
			"Subject: =?UTF-8?B?QW5nZWJvdCAvIE3DpHJ6?=\r\n" +
			"X-Custom-Transport: keep-exact-header\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=outer-eml\r\n\r\n" +
			"--outer-eml\r\n" +
			"Content-Type: multipart/alternative; boundary=alt-eml\r\n\r\n" +
			"--alt-eml\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n" +
			"Content-Transfer-Encoding: quoted-printable\r\n\r\n" +
			"Gr=C3=BC=C3=9Fe mit CRLF\r\nund bare LF\nZeile 3\r\n" +
			"--alt-eml\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n" +
			"<p>HTML <b>original</b></p>\r\n" +
			"--alt-eml--\r\n" +
			"--outer-eml\r\n" +
			"Content-Type: application/octet-stream; name=\"=?UTF-8?B?w5xiZXJzaWNodC5iaW4=?=\"\r\n" +
			"Content-Disposition: attachment; filename*=utf-8''%C3%9Cbersicht.bin\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\n" + binPayload + "\r\n" +
			"--outer-eml\r\n" +
			"Content-Type: message/rfc822\r\n" +
			"Content-Disposition: attachment; filename=\"nested.eml\"\r\n\r\n" + nested + "\r\n" +
			"--outer-eml--\r\n",
	)
}

func TestCreateForwardAsAttachmentByteExactRoundTripAndControlledSend(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	draftRoot := filepath.Join(base, "drafts")
	accountRef, sourceRef := forwardTestSourceRef(t)
	originalRaw := buildComplexBitExactOriginalRFC()
	wantSum := sha256.Sum256(originalRaw)
	wantHex := hex.EncodeToString(wantSum[:])

	explicitPath := filepath.Join(base, "extra.txt")
	if err := os.WriteFile(explicitPath, []byte("manual note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	thread := ThreadSource{
		Subject:     "Angebot / März",
		Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
		From:        "Orig <orig@example.com>",
		FromDisplay: "Orig <orig@example.com>",
		To:          []Recipient{{Address: "sender@gmail.com"}},
		MessageID:   "<eml-orig-1@example.com>",
	}
	gateway := &forwardTestGateway{
		accounts:  []Account{{Ref: accountRef, EmailAddresses: []string{"sender@gmail.com"}}},
		thread:    thread,
		rawSource: originalRaw,
	}
	var observedPendingClaim *SendAttempt
	var draftRefForHook string
	submitter := &stubSubmitter{
		evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"},
		submitHook: func(context.Context) {
			claim, err := readSendAttempt(context.Background(), draftRoot, draftRefForHook)
			if err == nil && claim != nil {
				observedPendingClaim = claim
			}
		},
	}
	mirror := &stubMirror{
		evidence: transport.AppendEvidence{Mailbox: "Sent", UIDValidity: 7, UID: 101, Appended: true},
	}
	service := NewServiceWithTransport(gateway, draftRoot, SendTransport{
		Submitter:   submitter,
		Mirror:      mirror,
		Credentials: &stubCredentials{password: "app-pass"},
		AccountBindings: &memoryAccountBindingStore{document: AccountBindingFile{
			Version: AccountBindingVersion,
			Bindings: []AccountBinding{{
				AccountID:         "acct-fwd",
				SenderAliases:     []string{"sender@gmail.com"},
				CredentialAccount: "sender@gmail.com",
			}},
		}},
	})

	draft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
		SourceRef:    sourceRef,
		AsAttachment: true,
		NoSignature:  true,
		Input: DraftInput{
			To:          []Recipient{{Name: "Bob", Address: "bob@example.com"}},
			BCC:         []Recipient{{Address: "blind@example.com"}},
			Body:        "Attached is the exact original message.",
			BodyFormat:  DraftBodyPlain,
			Attachments: []string{explicitPath},
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(AsAttachment): %v", err)
	}
	if gateway.rawCalls != 1 || len(draft.Attachments) != 2 {
		t.Fatalf("rawCalls=%d attachments=%+v", gateway.rawCalls, draft.Attachments)
	}
	emlAtt := draft.Attachments[1]
	if emlAtt.Filename != "Angebot - März.eml" || emlAtt.Size != int64(len(originalRaw)) || emlAtt.SHA256 != wantHex {
		t.Fatalf("eml attachment = %+v, want filename=%q size=%d sha=%s", emlAtt, "Angebot - März.eml", len(originalRaw), wantHex)
	}
	ownedDir := filepath.Join(draftRoot, draft.Ref+".attachments")
	if filepath.Dir(emlAtt.Path) != ownedDir || !strings.HasPrefix(filepath.Base(emlAtt.Path), "1-") {
		t.Fatalf("eml path = %q, want flat indexed path in %q", emlAtt.Path, ownedDir)
	}
	storedBytes, err := os.ReadFile(emlAtt.Path)
	if err != nil || !bytes.Equal(storedBytes, originalRaw) {
		t.Fatalf("stored EML bytes differ from original RFC source: err=%v len=%d/%d", err, len(storedBytes), len(originalRaw))
	}

	// Update preserves the exact visible filename on the unchanged verified draft-owned file.
	updated, err := service.UpdateDraft(ctx, UpdateDraftRequest{
		Ref:              draft.Ref,
		ExpectedRevision: draft.Revision,
		Input: DraftInput{
			AccountRef:  draft.AccountRef,
			From:        draft.From,
			To:          draft.To,
			BCC:         draft.BCC,
			Subject:     draft.Subject,
			Body:        "Updated preface for exact original.",
			BodyFormat:  DraftBodyPlain,
			Attachments: []string{explicitPath, emlAtt.Path},
		},
	})
	if err != nil {
		t.Fatalf("UpdateDraft: %v", err)
	}
	if updated.Attachments[1].Filename != "Angebot - März.eml" {
		t.Fatalf("update lost EML visible filename: %+v", updated.Attachments[1])
	}

	// Controlled send: verify pending mime-v2 evidence + byte-for-byte decoded EML attachment!
	draftRefForHook = updated.Ref
	sendResult, err := service.SendDraft(ctx, SendDraftRequest{
		Ref:              updated.Ref,
		ExpectedRevision: updated.Revision,
	})
	if err != nil || !sendResult.SubmissionAccepted || !sendResult.SentCopyObserved {
		t.Fatalf("SendDraftContext: result=%+v err=%v", sendResult, err)
	}
	if observedPendingClaim == nil || observedPendingClaim.mimePolicy != semanticMIMEFingerprintVersionV2 ||
		len(observedPendingClaim.mimeAttachments) != 2 ||
		observedPendingClaim.mimeAttachments[1].Filename != "Angebot - März.eml" ||
		observedPendingClaim.mimeAttachments[1].MediaType != "application/octet-stream" ||
		observedPendingClaim.mimeAttachments[1].Charset != "" ||
		observedPendingClaim.mimeAttachments[1].SHA256 != wantHex {
		t.Fatalf("pending send claim mime-v2 evidence = %+v", observedPendingClaim)
	}
	if submitter.calls != 1 || len(submitter.lastMessage) == 0 {
		t.Fatalf("submitter calls=%d rawLen=%d", submitter.calls, len(submitter.lastMessage))
	}

	// Parse submitted RFC 5322 message, verify outer headers, decode EML Base64 part, compare byte-for-byte & SHA-256!
	parsedMsg, err := stdmail.ReadMessage(bytes.NewReader(submitter.lastMessage))
	if err != nil {
		t.Fatalf("ReadMessage(submitted): %v", err)
	}
	if parsedMsg.Header.Get("Bcc") != "" || !strings.Contains(parsedMsg.Header.Get("In-Reply-To"), "<eml-orig-1@example.com>") {
		t.Fatalf("outer headers unexpected: Bcc=%q In-Reply-To=%q", parsedMsg.Header.Get("Bcc"), parsedMsg.Header.Get("In-Reply-To"))
	}
	_, params, err := mime.ParseMediaType(parsedMsg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(parsedMsg.Body, params["boundary"])
	foundEML := false
	for {
		part, nextErr := mr.NextRawPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		_, dispParams, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if dispParams["filename"] != "Angebot - März.eml" {
			continue
		}
		foundEML = true
		mediaType, _, parseErr := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if parseErr != nil || mediaType != "application/octet-stream" {
			t.Fatalf("EML part Content-Type = %q (%v), want application/octet-stream", part.Header.Get("Content-Type"), parseErr)
		}
		if !strings.EqualFold(strings.TrimSpace(part.Header.Get("Content-Transfer-Encoding")), "base64") {
			t.Fatalf("EML part CTE = %q, want base64", part.Header.Get("Content-Transfer-Encoding"))
		}
		decoded, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
		if err != nil {
			t.Fatalf("decode Base64 EML part: %v", err)
		}
		gotSum := sha256.Sum256(decoded)
		if !bytes.Equal(decoded, originalRaw) || hex.EncodeToString(gotSum[:]) != wantHex {
			t.Fatalf("decoded sent EML differs from original: gotLen=%d wantLen=%d gotSHA=%x wantSHA=%s",
				len(decoded), len(originalRaw), gotSum, wantHex)
		}
	}
	if !foundEML {
		t.Fatal("submitted message did not contain EML attachment with filename \"Angebot - März.eml\"")
	}
}

func TestCreateForwardAsAttachmentConflictsFailuresLimitsAndConcurrency(t *testing.T) {
	ctx := context.Background()
	accountRef, sourceRef := forwardTestSourceRef(t)
	thread := ThreadSource{
		Subject:   "Subject",
		From:      "orig@example.com",
		To:        []Recipient{{Address: "sender@example.com"}},
		MessageID: "<orig-fail@example.com>",
	}

	t.Run("conflicts with include_original and include_attachments before fetching", func(t *testing.T) {
		base := canonicalTempDir(t)
		gw := &forwardTestGateway{
			accounts:  []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			thread:    thread,
			rawSource: []byte("Message-ID: <orig-fail@example.com>\r\n\r\nhi"),
		}
		svc := NewServiceWithDraftRoot(gw, filepath.Join(base, "drafts"))
		for _, req := range []CreateForwardDraftRequest{
			{SourceRef: sourceRef, AsAttachment: true, IncludeOriginal: true, Input: DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "x"}},
			{SourceRef: sourceRef, AsAttachment: true, IncludeAttachments: true, Input: DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "x"}},
		} {
			if _, err := svc.CreateForwardDraft(ctx, req); err == nil {
				t.Fatalf("expected conflict error for %+v", req)
			}
		}
		if gw.threadCalls != 0 || gw.openCalls != 0 || gw.rawCalls != 0 {
			t.Fatalf("conflict fetched source: thread=%d open=%d raw=%d", gw.threadCalls, gw.openCalls, gw.rawCalls)
		}
	})

	t.Run("empty, oversized, mismatched Message-ID, and invalid raw stream clean staging", func(t *testing.T) {
		cases := []struct {
			name     string
			writeFn  func(context.Context, string, io.Writer) error
			wantCode string
		}{
			{
				name:     "empty raw source",
				writeFn:  func(context.Context, string, io.Writer) error { return nil },
				wantCode: "forward_source_incomplete",
			},
			{
				name: "exceeds 64 MiB raw ceiling",
				writeFn: func(_ context.Context, _ string, w io.Writer) error {
					chunk := bytes.Repeat([]byte("A"), 1024*1024)
					for range 65 {
						if _, err := w.Write(chunk); err != nil {
							return err
						}
					}
					return nil
				},
				wantCode: "raw_source_too_large",
			},
			{
				name: "missing Message-ID",
				writeFn: func(_ context.Context, _ string, w io.Writer) error {
					_, err := w.Write([]byte("From: a@example.com\r\nSubject: No ID\r\n\r\nhi"))
					return err
				},
				wantCode: "invalid_message_source",
			},
			{
				name: "stale reference from raw reader",
				writeFn: func(_ context.Context, _ string, _ io.Writer) error {
					return &OperationError{Code: "stale_reference", Message: "source moved"}
				},
				wantCode: "stale_reference",
			},
			{
				name: "unreadable truncated raw stream",
				writeFn: func(_ context.Context, _ string, w io.Writer) error {
					_, err := w.Write([]byte("not-a-valid-rfc-message-without-headers"))
					return err
				},
				wantCode: "invalid_message_source",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base := canonicalTempDir(t)
				draftRoot := filepath.Join(base, "drafts")
				gw := &forwardTestGateway{
					accounts:   []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
					thread:     thread,
					writeRawFn: tc.writeFn,
				}
				svc := NewServiceWithDraftRoot(gw, draftRoot)
				_, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
					SourceRef:    sourceRef,
					AsAttachment: true,
					NoSignature:  true,
					Input:        DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "hi"},
				})
				if err == nil || errorCodeOf(err) != tc.wantCode {
					t.Fatalf("err = %v, want code %s", err, tc.wantCode)
				}
				if entries, readErr := os.ReadDir(base); readErr == nil {
					for _, e := range entries {
						if strings.HasPrefix(e.Name(), ".mailcli-adopt-") {
							t.Fatalf("staging dir left behind: %s", e.Name())
						}
					}
				}
				if entries, readErr := os.ReadDir(draftRoot); readErr == nil {
					for _, e := range entries {
						if strings.HasPrefix(e.Name(), "draft_") {
							t.Fatalf("unexpected draft published: %s", e.Name())
						}
					}
				}
			})
		}
	})

	t.Run("concurrent staging creates distinct valid drafts", func(t *testing.T) {
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		raw := bytes.ReplaceAll(buildComplexBitExactOriginalRFC(), []byte("Subject: =?UTF-8?B?QW5nZWJvdCAvIE3DpHJ6?="), []byte("Subject:   "))
		wantSum := sha256.Sum256(raw)
		wantHex := hex.EncodeToString(wantSum[:])
		gw := &forwardTestGateway{
			accounts:  []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			thread:    ThreadSource{Subject: "   ", From: "orig@example.com", To: []Recipient{{Address: "sender@example.com"}}, MessageID: "<eml-orig-1@example.com>"},
			rawSource: raw,
		}
		svc := NewServiceWithDraftRoot(gw, draftRoot)
		const workers = 4
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		refs := make(chan string, workers)
		for range workers {
			wg.Go(func() {
				draft, err := svc.CreateForwardDraft(ctx, CreateForwardDraftRequest{
					SourceRef:    sourceRef,
					AsAttachment: true,
					NoSignature:  true,
					Input:        DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: ""},
				})
				if err != nil {
					errs <- err
					return
				}
				if len(draft.Attachments) != 1 || draft.Attachments[0].Filename != "forwarded-message.eml" ||
					draft.Attachments[0].SHA256 != wantHex {
					errs <- fmt.Errorf("unexpected concurrent draft attachment: %+v", draft.Attachments)
					return
				}
				refs <- draft.Ref
			})
		}
		wg.Wait()
		close(errs)
		close(refs)
		for err := range errs {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for ref := range refs {
			if seen[ref] {
				t.Fatalf("duplicate draft ref %s", ref)
			}
			seen[ref] = true
		}
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".mailcli-adopt-") {
				t.Fatalf("staging dir left behind after concurrent forwards: %s", e.Name())
			}
		}
	})
}

func TestCreateForwardDraftAmbiguousSenderBindingAndExplicitEmptyFrom(t *testing.T) {
	ctx := context.Background()
	minimalRaw := []byte("From: Orig <orig@example.com>\r\nTo: me@example.com\r\nCc: alias@example.com, external@example.com\r\nSubject: Raw Source\r\nMessage-ID: <raw-1@example.com>\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nraw body\r\n")

	type mode struct {
		name    string
		request func(request *CreateForwardDraftRequest)
	}
	modes := []mode{
		{"simple", func(request *CreateForwardDraftRequest) {}},
		{"include-original-attachments", func(request *CreateForwardDraftRequest) {
			request.IncludeOriginal = true
			request.IncludeAttachments = true
		}},
		{"as-attachment", func(request *CreateForwardDraftRequest) {
			request.AsAttachment = true
		}},
	}

	newFixture := func(t *testing.T, state string, aliases bool) (*Service, string, string) {
		t.Helper()
		base := canonicalTempDir(t)
		draftRoot := filepath.Join(base, "drafts")
		configDir := filepath.Join(base, "config")
		accountRef, sourceRef := forwardTestSourceRef(t)
		sigStore := NewSignatureStore(configDir)
		if _, err := sigStore.Set(ctx, Signature{
			AccountID: "acct-fwd",
			From:      "me@example.com",
			Format:    DraftBodyPlain,
			Body:      "Best regards,\nAlice",
		}); err != nil {
			t.Fatal(err)
		}
		account := Account{Ref: accountRef, State: state, EmailAddresses: []string{"me@example.com"}}
		if aliases {
			account.ConfiguredSenderAliases = []string{"alias@example.com"}
		}
		thread := ThreadSource{
			Subject:   "Q3 Plan",
			Date:      "Tue, 29 Sep 2026 08:15:00 +0000",
			From:      "Orig <orig@example.com>",
			To:        []Recipient{{Address: "me@example.com"}},
			CC:        []Recipient{{Address: "external@example.com"}},
			MessageID: "<orig-1@example.com>",
		}
		if aliases {
			thread.CC = []Recipient{{Address: "alias@example.com"}, {Address: "external@example.com"}}
		}
		source := &stubForwardSource{
			thread: thread,
			message: Message{
				Summary:         MessageSummary{Ref: sourceRef, Subject: "Q3 Plan", Sender: "Orig <orig@example.com>"},
				To:              thread.To,
				CC:              thread.CC,
				DraftHTML:       "<p>Hello</p>",
				ContentComplete: true,
			},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		gateway := &forwardTestGateway{
			accounts:  []Account{account},
			thread:    thread,
			source:    source,
			rawSource: minimalRaw,
		}
		return NewServiceWithTransport(gateway, draftRoot, SendTransport{Signatures: sigStore}), accountRef, sourceRef
	}

	// With two matching own identities the sender stays open, yet the verified
	// source account binds, in every forward mode, for omitted and for
	// explicitly empty senders alike; no signature is attached while the sender
	// is empty, even with a configured signature for the account.
	for _, forwardMode := range modes {
		for _, variant := range []struct {
			name  string
			input DraftInput
		}{
			{"omitted from", DraftInput{}},
			{"explicit empty from", DraftInput{From: "", FromSet: true}},
		} {
			t.Run(forwardMode.name+"/"+variant.name, func(t *testing.T) {
				service, accountRef, sourceRef := newFixture(t, "ok", true)
				input := variant.input
				input.To = []Recipient{{Address: "dest@example.com"}}
				input.ToSet = true
				input.Body = "note"
				input.BodySet = true
				request := CreateForwardDraftRequest{SourceRef: sourceRef, Input: input}
				forwardMode.request(&request)
				draft, err := service.CreateForwardDraft(ctx, request)
				if err != nil {
					t.Fatalf("forward failed: %v", err)
				}
				if draft.From != "" {
					t.Fatalf("from = %q, want empty", draft.From)
				}
				if draft.AccountRef != accountRef {
					t.Fatalf("account_ref = %q, want %q", draft.AccountRef, accountRef)
				}
				blockers := SendBlockers(draft)
				if len(blockers) != 1 || blockers[0] != SendBlockerFromMissing {
					t.Fatalf("send blockers = %v, want exactly [%s]", blockers, SendBlockerFromMissing)
				}
				if draft.signature != nil {
					t.Fatalf("signature attached despite empty sender: %+v", draft.signature)
				}
			})
		}
	}

	// An explicit nonempty sender binds nothing and needs no inference.
	t.Run("explicit nonempty from binds nothing", func(t *testing.T) {
		service, accountRef, sourceRef := newFixture(t, "ok", true)
		draft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
			SourceRef: sourceRef,
			Input: DraftInput{
				From: "named@example.com", FromSet: true,
				To: []Recipient{{Address: "dest@example.com"}}, ToSet: true,
			},
		})
		if err != nil {
			t.Fatalf("forward failed: %v", err)
		}
		if draft.From != "named@example.com" || draft.AccountRef != "" {
			t.Fatalf("from = %q account_ref = %q, want named sender without binding (source account %s)", draft.From, draft.AccountRef, accountRef)
		}
	})

	// With one unambiguous own identity, every forward mode infers the sender
	// and attaches the configured signature when From is omitted, while an
	// explicitly empty sender stays empty, still binds the verified account,
	// reports from_missing, and attaches no signature.
	for _, forwardMode := range modes {
		t.Run("unique match/"+forwardMode.name+"/omitted from", func(t *testing.T) {
			service, accountRef, sourceRef := newFixture(t, "ok", false)
			request := CreateForwardDraftRequest{
				SourceRef: sourceRef,
				Input: DraftInput{
					To: []Recipient{{Address: "dest@example.com"}}, ToSet: true,
					Body: "note", BodySet: true,
				},
			}
			forwardMode.request(&request)
			draft, err := service.CreateForwardDraft(ctx, request)
			if err != nil {
				t.Fatalf("forward failed: %v", err)
			}
			if draft.From != "me@example.com" || draft.AccountRef != accountRef {
				t.Fatalf("from = %q account_ref = %q, want inferred me@example.com with binding %q", draft.From, draft.AccountRef, accountRef)
			}
			if blockers := SendBlockers(draft); len(blockers) != 0 {
				t.Fatalf("send blockers = %v, want none", blockers)
			}
			if draft.signature == nil || draft.signature.Body != "Best regards,\nAlice" {
				t.Fatalf("configured signature not attached on inferred sender: %+v", draft.signature)
			}
		})

		t.Run("unique match/"+forwardMode.name+"/explicit empty from", func(t *testing.T) {
			service, accountRef, sourceRef := newFixture(t, "ok", false)
			request := CreateForwardDraftRequest{
				SourceRef: sourceRef,
				Input: DraftInput{
					From: "", FromSet: true,
					To: []Recipient{{Address: "dest@example.com"}}, ToSet: true,
					Body: "note", BodySet: true,
				},
			}
			forwardMode.request(&request)
			draft, err := service.CreateForwardDraft(ctx, request)
			if err != nil {
				t.Fatalf("forward failed: %v", err)
			}
			if draft.From != "" {
				t.Fatalf("explicit empty from overwritten: %q", draft.From)
			}
			if draft.AccountRef != accountRef {
				t.Fatalf("account_ref = %q, want %q", draft.AccountRef, accountRef)
			}
			blockers := SendBlockers(draft)
			if len(blockers) != 1 || blockers[0] != SendBlockerFromMissing {
				t.Fatalf("send blockers = %v, want exactly [%s]", blockers, SendBlockerFromMissing)
			}
			if draft.signature != nil {
				t.Fatalf("signature attached despite empty sender: %+v", draft.signature)
			}
		})
	}

	// Unusable source accounts bind nothing and leave the sender empty for
	// both omitted and explicitly empty senders.
	for _, state := range []string{"disabled", "degraded"} {
		for _, variant := range []struct {
			name  string
			input DraftInput
		}{
			{"omitted from", DraftInput{}},
			{"explicit empty from", DraftInput{From: "", FromSet: true}},
		} {
			t.Run("unusable/"+state+"/"+variant.name, func(t *testing.T) {
				service, _, sourceRef := newFixture(t, state, false)
				input := variant.input
				input.To = []Recipient{{Address: "dest@example.com"}}
				input.ToSet = true
				draft, err := service.CreateForwardDraft(ctx, CreateForwardDraftRequest{
					SourceRef: sourceRef,
					Input:     input,
				})
				if err != nil {
					t.Fatalf("forward failed: %v", err)
				}
				if draft.From != "" || draft.AccountRef != "" {
					t.Fatalf("unusable %s account bound state: from=%q account_ref=%q", state, draft.From, draft.AccountRef)
				}
				blockers := SendBlockers(draft)
				if len(blockers) != 1 || blockers[0] != SendBlockerFromMissing {
					t.Fatalf("send blockers = %v, want exactly [%s]", blockers, SendBlockerFromMissing)
				}
				if draft.signature != nil {
					t.Fatalf("signature attached on unusable account: %+v", draft.signature)
				}
			})
		}
	}
}

// The per-attachment forward fallback passes the remaining total budget to
// the source and reports a write over it as the total-size limit.
func TestCreateForwardDraftFallbackEnforcesRemainingBudget(t *testing.T) {
	accountRef, sourceRef := forwardTestSourceRef(t)
	for _, overBudget := range []bool{false, true} {
		base := canonicalTempDir(t)
		explicit := filepath.Join(base, "notes.txt")
		if err := os.WriteFile(explicit, []byte("caller-owned notes"), 0o600); err != nil {
			t.Fatal(err)
		}
		var limits []int64
		source := &stubForwardSource{
			message: Message{
				Summary:     MessageSummary{Ref: sourceRef},
				Attachments: []Attachment{{ID: "2", Name: "report.pdf", Size: 6, SizeKnown: true, Downloaded: true}},
			},
			payloads: map[string][]byte{"2": []byte("report")},
			onSave: func(ctx context.Context, _, _ string) error {
				limit, bounded := AttachmentWriteLimit(ctx)
				if !bounded {
					limit = -1
				}
				limits = append(limits, limit)
				if overBudget {
					return fmt.Errorf("write attachment: %w", ErrAttachmentWriteLimit)
				}
				return nil
			},
			bodyComplete:        true,
			attachmentsComplete: true,
		}
		service := NewServiceWithDraftRoot(&forwardTestGateway{
			accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
			source:   source,
		}, filepath.Join(base, "drafts"))
		_, err := service.CreateForwardDraft(context.Background(), CreateForwardDraftRequest{
			SourceRef: sourceRef, IncludeAttachments: true, NoSignature: true,
			Input: DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi", Attachments: []string{explicit}},
		})
		want := MaximumDraftAttachmentBytes - int64(len("caller-owned notes"))
		if len(limits) != 1 || limits[0] != want {
			t.Fatalf("over budget %t: source write limits = %v, want [%d]", overBudget, limits, want)
		}
		if overBudget != (errorCode(err) == "invalid_argument" && strings.Contains(err.Error(), "512 MiB total")) || !overBudget && err != nil {
			t.Fatalf("over budget %t: forward error = %v", overBudget, err)
		}
	}
}

// A macOS server ref is read and binds its account like a local ref. Linux
// derives drafts from its mirror, so a server ref bound to a Linux store is
// refused before any source read.
func TestCreateForwardDraftAcceptsOnlyTheMacOSServerRef(t *testing.T) {
	const accountID = "33333333-3333-3333-3333-333333333333"
	accountRef, err := mailref.EncodeAccount(accountID)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		scope    *mailref.ServerScope
		accepted bool
	}{
		{name: "macOS", accepted: true},
		{name: "Linux", scope: &mailref.ServerScope{
			StoreUUID:      "11111111-1111-1111-1111-111111111111",
			ReferenceEpoch: "22222222-2222-2222-2222-222222222222",
			MailboxName:    "INBOX",
			Endpoint:       sha256.Sum256([]byte("imap.example.com")),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverRef, err := mailref.EncodeServer(mailref.Server{
				AccountID: accountID, MailboxPath: []string{"INBOX"}, UIDValidity: 7, UID: 42, Scope: test.scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			gateway := &forwardTestGateway{
				accounts: []Account{{Ref: accountRef, EmailAddresses: []string{"sender@example.com"}}},
				thread: ThreadSource{
					Subject: "Plan", From: "orig@example.com", MessageID: "<orig@example.com>",
					To: []Recipient{{Address: "sender@example.com"}},
				},
			}
			service := NewServiceWithDraftRoot(gateway, filepath.Join(canonicalTempDir(t), "drafts"))
			draft, err := service.CreateForwardDraft(context.Background(), CreateForwardDraftRequest{
				SourceRef: serverRef, NoSignature: true,
				Input: DraftInput{To: []Recipient{{Address: "bob@example.com"}}, Body: "Hi"},
			})
			if !test.accepted {
				if errorCode(err) != "invalid_argument" || gateway.threadCalls+gateway.openCalls != 0 {
					t.Fatalf("forward = %v after %d source reads, want a refusal before any read", err, gateway.threadCalls+gateway.openCalls)
				}
				return
			}
			if err != nil || draft.SourceRef != serverRef || draft.AccountRef != accountRef || draft.From != "sender@example.com" {
				t.Fatalf("forward = %+v, %v; want the server ref as source and its account and sender", draft, err)
			}
		})
	}
}
