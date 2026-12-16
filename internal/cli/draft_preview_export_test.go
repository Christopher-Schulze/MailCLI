package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

func createPreviewExportDraft(t *testing.T, format, body string) (*mail.Service, string) {
	t.Helper()
	root := t.TempDir()
	service := mail.NewServiceWithTransport(nil, root, mail.SendTransport{})
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{
		"drafts", "create", "--to", "recipient@example.com", "--format", format, "--body", body, "--json",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("create code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	return service, onlyPersistedOutputDraft(t, service, root).Ref
}

func TestDraftPreviewExportWritesSelectedView(t *testing.T) {
	for _, test := range []struct {
		format, body string
	}{
		{"markdown", "**Audit**"},
		{"plain", "Plain <body>"},
		{"html", "<p>Rich</p>"},
	} {
		service, ref := createPreviewExportDraft(t, test.format, test.body)
		draft, err := service.GetDraft(context.Background(), ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, view := range []string{"plain", "source", "html"} {
			t.Run(test.format+"/"+view, func(t *testing.T) {
				want, err := makeDraftPreview(draft, view)
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(t.TempDir(), "preview.out")
				var stdout, stderr bytes.Buffer
				code := Run(context.Background(), service, []string{
					"drafts", "preview", "--ref", ref, "--preview-format", view, "--export", path, "--json",
				}, &stdout, &stderr)
				var response struct {
					OK   bool `json:"ok"`
					Data struct {
						DraftPreview  map[string]json.RawMessage `json:"draft_preview"`
						ContentExport *mail.ContentExport        `json:"content_export"`
					} `json:"data"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK {
					t.Fatalf("code=%d stdout=%s stderr=%s decode=%v", code, &stdout, &stderr, err)
				}
				exported, err := os.ReadFile(path)
				if err != nil || string(exported) != want.Body {
					t.Fatalf("exported=%q want=%q error=%v", exported, want.Body, err)
				}
				if _, ok := response.Data.DraftPreview["body"]; ok || response.Data.ContentExport == nil ||
					response.Data.ContentExport.Path != path || response.Data.ContentExport.Size != int64(len(want.Body)) {
					t.Fatalf("response=%s", &stdout)
				}
				if string(response.Data.DraftPreview["view"]) != `"`+view+`"` || string(response.Data.DraftPreview["ref"]) != `"`+ref+`"` {
					t.Fatalf("metadata missing: %s", &stdout)
				}
			})
		}
	}
}

func TestDraftPreviewExportOfMarkdownDiffersFromPlainBody(t *testing.T) {
	service, ref := createPreviewExportDraft(t, "markdown", "**Audit**")
	for view, want := range map[string]string{"html": "<p><strong>Audit</strong></p>", "source": "**Audit**"} {
		path := filepath.Join(t.TempDir(), "preview.out")
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), service, []string{
			"drafts", "preview", "--ref", ref, "--preview-format", view, "--export", path, "--json",
		}, &stdout, &stderr); code != 0 {
			t.Fatalf("%s: code=%d stdout=%s stderr=%s", view, code, &stdout, &stderr)
		}
		exported, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(exported)) != want {
			t.Fatalf("%s: exported=%q error=%v", view, exported, err)
		}
	}
}

func TestDraftPreviewOverBudgetRecoveryKeepsView(t *testing.T) {
	service, ref := createPreviewExportDraft(t, "markdown", strings.Repeat("**Audit** ", 200))
	for _, view := range []string{"plain", "source", "html"} {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), service, []string{
			"drafts", "preview", "--ref", ref, "--preview-format", view, "--max-bytes", "512", "--json",
		}, &stdout, &stderr)
		output := stdout.String()
		want := "mailcli drafts preview --ref " + ref + " --preview-format " + view + " --export /absolute/new/path --json"
		if code == 0 || !strings.Contains(output, "output_too_large") || !strings.Contains(output, want) || strings.Contains(output, "drafts inspect") {
			t.Fatalf("%s: code=%d output=%s", view, code, output)
		}
	}
}

func TestDraftPreviewExportOverBudgetReportsCompletedExport(t *testing.T) {
	service, ref := createPreviewExportDraft(t, "plain", "Exported body")
	path := filepath.Join(t.TempDir(), "preview.out")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{
		"drafts", "preview", "--ref", ref, "--preview-format", "plain", "--export", path, "--max-bytes", "64", "--json",
	}, &stdout, &stderr)
	var response struct {
		OK   bool `json:"ok"`
		Data struct {
			ContentExport *mail.ContentExport `json:"content_export"`
		} `json:"data"`
		Error *struct {
			Code     string                  `json:"code"`
			Message  string                  `json:"message"`
			Guidance *mail.OperationGuidance `json:"guidance"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || response.OK || response.Error == nil {
		t.Fatalf("code=%d stdout=%s stderr=%s decode=%v", code, &stdout, &stderr, err)
	}
	if exported, err := os.ReadFile(path); err != nil || string(exported) != "Exported body" {
		t.Fatalf("exported=%q error=%v", exported, err)
	}
	guidance := response.Error.Guidance
	if response.Error.Code != "output_too_large" || response.Data.ContentExport == nil || response.Data.ContentExport.Path != path ||
		guidance == nil || guidance.EffectCertainty != mail.EffectComplete || guidance.ReplayAllowed ||
		strings.Contains(response.Error.Message, "--export /absolute/new/path") {
		t.Fatalf("completed export lost its outcome: %s", &stdout)
	}
}

func TestDraftPreviewExportRejectsExistingPathAndPrintsHumanLine(t *testing.T) {
	service, ref := createPreviewExportDraft(t, "plain", "Body")
	existing := filepath.Join(t.TempDir(), "existing")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{"drafts", "preview", "--ref", ref, "--export", existing, "--json"}, &stdout, &stderr)
	if kept, err := os.ReadFile(existing); code != 2 || !strings.Contains(stdout.String(), "invalid_argument") || err != nil || string(kept) != "keep" {
		t.Fatalf("existing path: code=%d stdout=%s kept=%q error=%v", code, &stdout, kept, err)
	}
	path := filepath.Join(t.TempDir(), "human.out")
	stdout.Reset()
	if code := Run(context.Background(), service, []string{"drafts", "preview", "--ref", ref, "--export", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("human code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
	}
	if !strings.Contains(stdout.String(), "Exported: "+path+" (4 bytes)") || strings.Contains(stdout.String(), "\nBody\n") {
		t.Fatalf("human output=%q", &stdout)
	}
}

// Human send receipts and export lines carry server- and user-controlled
// values; none of their control characters reaches the terminal.
func TestHumanReceiptAndExportOutputIsSanitized(t *testing.T) {
	hostile := "\x1b]0;owned\x07\x1b[2J\r\nInjected: yes "
	var stdout bytes.Buffer
	writeSendReceiptResponse(&stdout, "drafts.receipt", mail.SendReceipt{
		DraftRef: "draft_receipt", AttemptID: "attempt", Outcome: mail.SendOutcome("sent"),
		DraftRevision: "rev" + hostile, MessageID: "<id@example.com>" + hostile,
		ServerResponse: "250 OK" + hostile, SentMailbox: "Sent" + hostile, SentRef: "srv_ref" + hostile,
	}, false)
	output := stdout.String()
	if strings.ContainsAny(output, "\x1b\x07\r ") || strings.Count(output, "\n") != 13 || strings.Contains(output, "\nInjected") {
		t.Fatalf("receipt output = %q", output)
	}
	service, ref := createPreviewExportDraft(t, "plain", "Body")
	directory := filepath.Join(t.TempDir(), "export\x1b[31m\x07dir")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "inspect.out")
	stdout.Reset()
	var stderr bytes.Buffer
	if code := Run(context.Background(), service, []string{"drafts", "inspect", "--ref", ref, "--view", "full", "--export", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("inspect export code=%d stdout=%q stderr=%s", code, &stdout, &stderr)
	}
	if output := stdout.String(); strings.ContainsAny(output, "\x1b\x07") || strings.Count(output, "\n") != 1 ||
		!strings.HasPrefix(output, filepath.Join(filepath.Dir(directory), "export [31m dir", "inspect.out")+"\t") {
		t.Fatalf("export output = %q", output)
	}
}
