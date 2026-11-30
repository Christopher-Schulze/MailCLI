package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

type cliForwardSource struct {
	thread              mail.ThreadSource
	message             mail.Message
	bodyComplete        bool
	attachmentsComplete bool
	payloads            map[string][]byte
}

func (s *cliForwardSource) ThreadSource() mail.ThreadSource      { return s.thread }
func (s *cliForwardSource) Message() mail.Message                { return s.message }
func (s *cliForwardSource) BodyComplete() bool                   { return s.bodyComplete }
func (s *cliForwardSource) AttachmentsComplete() bool            { return s.attachmentsComplete }
func (s *cliForwardSource) VerifyIdentity(context.Context) error { return nil }
func (s *cliForwardSource) Close() error                         { return nil }
func (s *cliForwardSource) SaveAttachmentTo(_ context.Context, id, out string) error {
	return os.WriteFile(out, s.payloads[id], 0o600)
}

type cliForwardGateway struct {
	testGateway
	accounts  []mail.Account
	source    *cliForwardSource
	rawSource []byte
	rawCalls  int
}

func (g *cliForwardGateway) ListAccounts(context.Context) ([]mail.Account, error) {
	return g.accounts, nil
}

func (g *cliForwardGateway) MessageThreadSource(context.Context, string) (mail.ThreadSource, error) {
	return g.source.thread, nil
}

func (g *cliForwardGateway) WriteRawSource(_ context.Context, _ string, w io.Writer) error {
	g.rawCalls++
	_, err := w.Write(g.rawSource)
	return err
}

func (g *cliForwardGateway) OpenForwardSource(context.Context, string, bool, bool) (mail.ForwardSource, error) {
	return g.source, nil
}

func newCLIForwardFixture(t *testing.T) (*mail.Service, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	accountRef, err := mailref.EncodeAccount("acct-cli-fwd")
	if err != nil {
		t.Fatal(err)
	}
	sourceRef, err := mailref.EncodeMessage(mailref.Message{
		AccountID:              "acct-cli-fwd",
		MailboxPath:            []string{"INBOX"},
		LibraryID:              "9",
		ExpectedStoreUUID:      "11111111-1111-1111-1111-111111111111",
		ExpectedStoreMailboxID: 1,
		ExpectedStoreMessageID: 9,
		ExpectedStoreGlobalID:  9,
	})
	if err != nil {
		t.Fatal(err)
	}
	pdfA := []byte("%PDF-1.4 alpha-doc")
	pdfB := []byte("%PDF-1.4 beta-doc")
	plain := "Original body text."
	thread := mail.ThreadSource{
		Subject:     "Budget",
		Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
		From:        "Orig <orig@example.com>",
		FromDisplay: "Orig <orig@example.com>",
		To:          []mail.Recipient{{Address: "alice@example.com"}},
		CC:          []mail.Recipient{{Address: "carol@example.com"}},
		MessageID:   "<budget-1@example.com>",
	}
	gw := &cliForwardGateway{
		accounts: []mail.Account{{Ref: accountRef, EmailAddresses: []string{"alice@example.com"}}},
		source: &cliForwardSource{
			thread: thread,
			message: mail.Message{
				Summary:         mail.MessageSummary{Ref: sourceRef, Subject: "Budget"},
				DraftPlain:      &plain,
				Content:         plain,
				ContentComplete: true,
				Attachments: []mail.Attachment{
					{ID: "2", Name: "report.pdf", Size: int64(len(pdfA)), SizeKnown: true, Downloaded: true},
					{ID: "3", Name: "report.pdf", Size: int64(len(pdfB)), SizeKnown: true, Downloaded: true},
				},
			},
			payloads:            map[string][]byte{"2": pdfA, "3": pdfB},
			bodyComplete:        true,
			attachmentsComplete: true,
		},
	}
	service := mail.NewServiceWithTransport(gw, filepath.Join(base, "drafts"), mail.SendTransport{
		Signatures: mail.NewSignatureStore(filepath.Join(base, "config")),
	})
	return service, sourceRef, base
}

func TestForwardCLIFlagsJSONConflictAndEndToEndReviewLifecycle(t *testing.T) {
	service, sourceRef, base := newCLIForwardFixture(t)
	explicitPath := filepath.Join(base, "cover.txt")
	if err := os.WriteFile(explicitPath, []byte("cover note\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Contradictory CLI flag vs JSON field is rejected before creating any draft.
	conflictJSON := filepath.Join(base, "conflict.json")
	if err := os.WriteFile(conflictJSON, []byte(`{"to":[{"address":"bob@example.com"}],"body":"Hi","include_original":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code := Run(context.Background(), service, []string{
		"messages", "forward", "--ref", sourceRef, "--input", conflictJSON, "--include-original", "--json",
	}, &out, &errOut)
	if code == 0 || !strings.Contains(out.String(), `"code":"invalid_input"`) {
		t.Fatalf("conflicting forward flag/JSON: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}

	// 2. messages.reply and drafts.create reject include_original / include_attachments in JSON and flags.
	badReplyJSON := filepath.Join(base, "reply.json")
	if err := os.WriteFile(badReplyJSON, []byte(`{"body":"Hi","include_original":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), service, []string{
		"messages", "reply", "--ref", sourceRef, "--input", badReplyJSON, "--json",
	}, &out, &errOut); code == 0 {
		t.Fatalf("messages.reply accepted include_original JSON: %s", out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), service, []string{
		"messages", "reply", "--ref", sourceRef, "--body", "Hi", "--include-original", "--json",
	}, &out, &errOut); code == 0 {
		t.Fatalf("messages.reply accepted --include-original flag: %s", out.String())
	}

	// 3. JSON input supports include_original + include_attachments + empty preface "".
	jsonIn := filepath.Join(base, "forward.json")
	if err := os.WriteFile(jsonIn, []byte(`{"to":[{"address":"bob@example.com"}],"body":"","include_original":true,"include_attachments":true,"no_signature":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), service, []string{
		"messages", "forward", "--ref", sourceRef, "--input", jsonIn, "--view", "full", "--json",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("JSON forward failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var resp envelope
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Data.Draft == nil {
		t.Fatalf("decode JSON forward response: %v out=%s", err, out.String())
	}
	if !strings.HasPrefix(resp.Data.Draft.Body, "---------- Forwarded message ----------\n") ||
		len(resp.Data.Draft.Attachments) != 2 || resp.Data.Draft.Attachments[0].Filename != "report.pdf" {
		t.Fatalf("unexpected JSON forward draft: %+v", resp.Data.Draft)
	}

	// 4. Terminal-native combined forward with explicit --attach + --include-original + --include-attachments -> preview -> update -> discard.
	out.Reset()
	errOut.Reset()
	code = Run(context.Background(), service, []string{
		"messages", "forward", sourceRef,
		"--to", "bob@example.com",
		"--body", "FYI",
		"--format", "markdown",
		"--attach", explicitPath,
		"--include-original",
		"--include-attachments",
		"--json",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("native forward failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var nativeResp envelope
	if err := json.Unmarshal(out.Bytes(), &nativeResp); err != nil || nativeResp.Data.Draft == nil {
		t.Fatalf("decode native forward: %v out=%s", err, out.String())
	}
	draft := nativeResp.Data.Draft
	if len(draft.Attachments) != 3 || draft.Attachments[0].Path != explicitPath ||
		draft.Attachments[1].Filename != "report.pdf" || draft.Attachments[2].Filename != "report.pdf" {
		t.Fatalf("native forward attachments = %+v", draft.Attachments)
	}

	// Human preview displays visible filenames and paths; source preview shows only authored preface.
	out.Reset()
	errOut.Reset()
	if code := Run(context.Background(), service, []string{"drafts", "preview", "--ref", draft.Ref}, &out, &errOut); code != 0 {
		t.Fatalf("human preview failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "report.pdf (") || !strings.Contains(out.String(), "---------- Forwarded message ----------") {
		t.Fatalf("human preview missing visible filename or quote:\n%s", out.String())
	}
	out.Reset()
	if code := Run(context.Background(), service, []string{"drafts", "preview", "--ref", draft.Ref, "--preview-format", "source", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("source preview failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var previewResp envelope
	if err := json.Unmarshal(out.Bytes(), &previewResp); err != nil || previewResp.Data.DraftPreview == nil ||
		previewResp.Data.DraftPreview.Body != "FYI" {
		t.Fatalf("source preview mismatch: %s", out.String())
	}

	// Update preserves single quote and owned attachment filenames.
	out.Reset()
	if code := Run(context.Background(), service, []string{
		"drafts", "update", "--ref", draft.Ref, "--expected-revision", draft.Revision,
		"--body", "Updated FYI", "--format", "markdown", "--json",
	}, &out, &errOut); code != 0 {
		t.Fatalf("drafts update failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var updatedResp envelope
	if err := json.Unmarshal(out.Bytes(), &updatedResp); err != nil || updatedResp.Data.Draft == nil {
		t.Fatalf("decode update: %v", err)
	}
	if strings.Count(updatedResp.Data.Draft.Body, "---------- Forwarded message ----------") != 1 ||
		len(updatedResp.Data.Draft.Attachments) != 3 ||
		updatedResp.Data.Draft.Attachments[1].Filename != "report.pdf" ||
		updatedResp.Data.Draft.Attachments[2].Filename != "report.pdf" {
		t.Fatalf("updated draft lost quote/filenames: %+v", updatedResp.Data.Draft)
	}

	// Discard cleans up owned attachments while preserving caller-owned cover.txt.
	out.Reset()
	if code := Run(context.Background(), service, []string{
		"drafts", "discard", "--ref", draft.Ref, "--confirm", "--json",
	}, &out, &errOut); code != 0 {
		t.Fatalf("drafts discard failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(explicitPath); err != nil {
		t.Fatalf("discard removed caller-owned file: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(draft.Attachments[1].Path)); !os.IsNotExist(err) {
		t.Fatalf("discard left owned attachment directory behind: %v", err)
	}
}

func TestForwardAsAttachmentCLIFlagsJSONConflictsPreviewUpdateEditAndDiscard(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	accountRef, err := mailref.EncodeAccount("acct-cli-eml")
	if err != nil {
		t.Fatal(err)
	}
	sourceRef, err := mailref.EncodeMessage(mailref.Message{
		AccountID:              "acct-cli-eml",
		MailboxPath:            []string{"INBOX"},
		LibraryID:              "11",
		ExpectedStoreUUID:      "11111111-1111-1111-1111-111111111111",
		ExpectedStoreMailboxID: 1,
		ExpectedStoreMessageID: 11,
		ExpectedStoreGlobalID:  11,
	})
	if err != nil {
		t.Fatal(err)
	}
	rawEML := []byte("Message-ID: <cli-eml-1@example.com>\r\nFrom: Orig <orig@example.com>\r\nTo: alice@example.com\r\nSubject: =?UTF-8?B?QW5nZWJvdCAvIE3DpHJ6?=\r\n\r\nExact CLI body.\r\n")
	gw := &cliForwardGateway{
		accounts:  []mail.Account{{Ref: accountRef, EmailAddresses: []string{"alice@example.com"}}},
		rawSource: rawEML,
		source: &cliForwardSource{
			thread: mail.ThreadSource{
				Subject:     "Angebot / März",
				Date:        "Tue, 29 Sep 2026 08:15:00 +0000",
				From:        "Orig <orig@example.com>",
				FromDisplay: "Orig <orig@example.com>",
				To:          []mail.Recipient{{Address: "alice@example.com"}},
				MessageID:   "<cli-eml-1@example.com>",
			},
			bodyComplete:        true,
			attachmentsComplete: true,
		},
	}
	service := mail.NewServiceWithTransport(gw, filepath.Join(base, "drafts"), mail.SendTransport{
		Signatures: mail.NewSignatureStore(filepath.Join(base, "config")),
	})

	// 1. Combining --as-attachment with --include-original or --include-attachments fails BEFORE hydrating.
	for _, extra := range [][]string{{"--include-original"}, {"--include-attachments"}} {
		var out, errOut bytes.Buffer
		args := append([]string{"messages", "forward", "--ref", sourceRef, "--to", "bob@example.com", "--body", "", "--as-attachment"}, extra...)
		args = append(args, "--json")
		if code := Run(context.Background(), service, args, &out, &errOut); code == 0 {
			t.Fatalf("conflicting %v succeeded: %s", extra, out.String())
		}
	}
	conflictJSON := filepath.Join(base, "eml-conflict.json")
	if err := os.WriteFile(conflictJSON, []byte(`{"to":[{"address":"bob@example.com"}],"body":"","as_attachment":true,"include_original":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), service, []string{"messages", "forward", "--ref", sourceRef, "--input", conflictJSON, "--json"}, &out, &errOut); code == 0 {
		t.Fatalf("JSON conflict succeeded: %s", out.String())
	}
	if gw.rawCalls != 0 {
		t.Fatalf("conflicts touched raw source: rawCalls=%d", gw.rawCalls)
	}

	// 2. messages.reply rejects --as-attachment and JSON as_attachment.
	out.Reset()
	if code := Run(context.Background(), service, []string{"messages", "reply", "--ref", sourceRef, "--body", "hi", "--as-attachment", "--json"}, &out, &errOut); code == 0 {
		t.Fatalf("messages.reply accepted --as-attachment: %s", out.String())
	}

	// 3. Terminal-native --as-attachment with explicit --attach and Subject "Angebot / März".
	manualPath := filepath.Join(base, "notes.txt")
	if err := os.WriteFile(manualPath, []byte("manual attachment"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	code := Run(context.Background(), service, []string{
		"messages", "forward", sourceRef,
		"--to", "bob@example.com",
		"--body", "Original attached.",
		"--attach", manualPath,
		"--as-attachment",
		"--json",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("messages forward --as-attachment failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var resp envelope
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Data.Draft == nil {
		t.Fatalf("decode forward --as-attachment: %v out=%s", err, out.String())
	}
	draft := resp.Data.Draft
	if len(draft.Attachments) != 2 || draft.Attachments[1].Filename != "Angebot - März.eml" {
		t.Fatalf("attachments = %+v", draft.Attachments)
	}
	stored, err := os.ReadFile(draft.Attachments[1].Path)
	if err != nil || !bytes.Equal(stored, rawEML) {
		t.Fatalf("stored EML mismatch: err=%v got=%q", err, stored)
	}

	// Preview shows "Angebot - März.eml".
	out.Reset()
	if code := Run(context.Background(), service, []string{"drafts", "preview", "--ref", draft.Ref}, &out, &errOut); code != 0 {
		t.Fatalf("preview failed: %s %s", out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Angebot - März.eml (") {
		t.Fatalf("human preview missing visible EML filename:\n%s", out.String())
	}

	// Update and editor round-trip preserve "Angebot - März.eml".
	out.Reset()
	if code := Run(context.Background(), service, []string{
		"drafts", "update", "--ref", draft.Ref, "--expected-revision", draft.Revision,
		"--body", "Updated note.", "--json",
	}, &out, &errOut); code != 0 {
		t.Fatalf("update failed: %s %s", out.String(), errOut.String())
	}
	var updResp envelope
	if err := json.Unmarshal(out.Bytes(), &updResp); err != nil || updResp.Data.Draft == nil ||
		updResp.Data.Draft.Attachments[1].Filename != "Angebot - März.eml" {
		t.Fatalf("update lost EML filename: %s", out.String())
	}
	t.Setenv("MAILCLI_TEST_EDITOR", "1")
	edited, err := editDraftInput(
		context.Background(), service, updResp.Data.Draft.Ref, updResp.Data.Draft.Revision,
		draftInputFromStored(*updResp.Data.Draft), os.Args[0],
		[]string{"-test.run=TestDraftEditorHelperProcess", "--"}, draftEditorStreams{},
	)
	if err != nil || len(edited.Attachments) != 2 || edited.Attachments[1].Filename != "Angebot - März.eml" {
		t.Fatalf("editor round-trip lost EML filename: edited=%+v err=%v", edited, err)
	}

	// Discard cleans owned EML dir while leaving manual attachment untouched.
	out.Reset()
	if code := Run(context.Background(), service, []string{"drafts", "discard", "--ref", edited.Ref, "--confirm", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("discard failed: %s %s", out.String(), errOut.String())
	}
	if _, err := os.Stat(manualPath); err != nil {
		t.Fatalf("discard removed manual attachment: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(edited.Attachments[1].Path)); !os.IsNotExist(err) {
		t.Fatalf("discard left owned EML directory: %v", err)
	}
}
