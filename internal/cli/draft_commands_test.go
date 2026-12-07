package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mailcli/internal/compose"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

type postflightSaveGateway struct{ testGateway }

func (postflightSaveGateway) SaveDraft(context.Context, mail.Draft) (mail.MessageSummary, error) {
	return mail.MessageSummary{Ref: "msg_saved", Subject: "Saved"}, &mail.OperationError{
		Code: "bridge_cleanup_failed", Message: "private bridge request remained",
	}
}

func TestDecodeDraftInputStrictTable(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "valid", input: `{"to":[{"address":"ada@example.com"}],"subject":"Hello","body":"Line one\\nLine two"}`},
		{name: "explicit empty body", input: `{"to":[],"body":""}`},
		{name: "missing body", input: `{"to":[{"address":"ada@example.com"}]}`, wantErr: true},
		{name: "null body", input: `{"to":[],"body":null}`, wantErr: true},
		{name: "unknown field", input: `{"to":[],"body":"","html":"no"}`, wantErr: true},
		{name: "trailing object", input: `{"to":[],"body":""} {}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input, err := decodeDraftInput(strings.NewReader(test.input))
			if (err != nil) != test.wantErr {
				t.Fatalf("decodeDraftInput() input = %+v, error = %v", input, err)
			}
		})
	}
}

func TestDraftCreateAcceptsTerminalNativeInput(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftCreateContext(context.Background(), service, []string{
		"--to", "Ada Lovelace <ada@example.com>",
		"--subject", "Terminal draft",
		"--body", "**Hello**",
		"--format", "markdown",
		"--json",
	}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	draft := response.Data.Draft
	if draft == nil || draft.BodyFormat != mail.DraftBodyMarkdown || draft.Body != "Hello" ||
		len(draft.To) != 1 || draft.To[0].Name != "Ada Lovelace" {
		t.Fatalf("draft = %+v", draft)
	}
}

func TestDraftInputRejectsMixedJSONAndNativeFlags(t *testing.T) {
	flags := newFlagSet("test", &bytes.Buffer{})
	options := registerDraftInputFlags(flags)
	if err := flags.Parse([]string{"--input", "draft.json", "--body", "Body"}); err != nil {
		t.Fatal(err)
	}
	if _, err := options.read(context.Background()); err == nil {
		t.Fatal("read() error = nil")
	}
}

func TestDraftEditValidatesThenAtomicallyUpdates(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "ada@example.com"}}, Subject: "Before", Body: "Body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAILCLI_TEST_EDITOR", "1")
	updated, err := editDraftInput(
		context.Background(), service, draft.Ref, draft.Revision, draftInputFromStored(draft), os.Args[0],
		[]string{"-test.run=TestDraftEditorHelperProcess", "--"}, draftEditorStreams{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Ref != draft.Ref || updated.Subject != "After" {
		t.Fatalf("updated draft = %+v", updated)
	}
}

func TestDraftEditorHelperProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_EDITOR") != "1" {
		return
	}
	path := os.Args[len(os.Args)-1]
	payload, err := os.ReadFile(path)
	if err != nil {
		os.Exit(2)
	}
	var input mail.DraftInput
	if json.Unmarshal(payload, &input) != nil {
		os.Exit(3)
	}
	input.Subject = "After"
	updated, err := json.MarshalIndent(input, "", "  ")
	if err != nil || os.WriteFile(path, append(updated, '\n'), 0o600) != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func TestDraftHandoffUsesValidatedVisibleComposeRequest(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	attachmentPath := filepath.Join(t.TempDir(), "report.pdf")
	attachmentBytes := []byte("approved handoff bytes")
	if err := os.WriteFile(attachmentPath, attachmentBytes, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To:      []mail.Recipient{{Name: "Ada", Address: "ada@example.com"}},
		Subject: "Visible", Body: "**Hello**", BodyFormat: mail.DraftBodyMarkdown,
		Attachments: []string{attachmentPath},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var request compose.Request
	var stagedBytes []byte
	handoff := func(_ context.Context, value compose.Request) (compose.Result, error) {
		request = value
		if len(value.Attachments) != 1 {
			t.Fatalf("handoff attachments = %v, want one staged attachment", value.Attachments)
		}
		var err error
		stagedBytes, err = os.ReadFile(value.Attachments[0])
		if err != nil {
			t.Fatalf("ReadFile(staged attachment) error = %v", err)
		}
		return compose.Result{Opened: true, MailApplication: "com.apple.mail"}, nil
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftHandoffWith(
		context.Background(), service, []string{"--ref", draft.Ref, "--json"},
		&stdout, &stderr, handoff,
	)
	if code != 0 || stderr.Len() != 0 || request.Subject != "Visible" ||
		request.PlainBody != "Hello" || request.HTMLBody == "" ||
		len(request.Recipients) != 1 || request.Recipients[0] != "ada@example.com" ||
		len(stagedBytes) != len(attachmentBytes) || string(stagedBytes) != string(attachmentBytes) ||
		request.Attachments[0] == attachmentPath {
		t.Fatalf("code = %d, request = %+v, stdout = %q, stderr = %q", code, request, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(request.Attachments[0]); !os.IsNotExist(err) {
		t.Fatalf("staged attachment still exists after handoff: %v", err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("local draft was not retained: %v", err)
	}
}

func TestDraftHandoffUnknownOutcomeRetainsSnapshotUntilReconciliation(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	attachmentPath := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(attachmentPath, []byte("unknown outcome bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To:          []mail.Recipient{{Address: "ada@example.com"}},
		Subject:     "Unknown outcome",
		Body:        "Body",
		Attachments: []string{attachmentPath},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var stagedPath string
	handoff := func(_ context.Context, request compose.Request) (compose.Result, error) {
		if len(request.Attachments) != 1 {
			t.Fatalf("handoff attachments = %v, want one staged attachment", request.Attachments)
		}
		stagedPath = request.Attachments[0]
		if _, err := os.Stat(stagedPath); err != nil {
			t.Fatalf("Stat(staged attachment) error = %v", err)
		}
		return compose.Result{}, &compose.Error{
			Code: "handoff_outcome_unknown", Message: "macOS did not confirm that the compose window opened",
		}
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftHandoffWith(
		context.Background(), service, []string{"--ref", draft.Ref, "--json"},
		&stdout, &stderr, handoff,
	)
	if code != 1 || stderr.Len() != 0 ||
		!strings.Contains(stdout.String(), `"code":"handoff_outcome_unknown"`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(stagedPath); err != nil {
		t.Fatalf("staged attachment was not retained after unknown outcome: %v", err)
	}
	retained, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatalf("local draft was not retained: %v", err)
	}
	if retained.HandoffAttempt == nil || retained.HandoffAttempt.ID == "" || !retained.HandoffAttempt.SnapshotsRetained {
		t.Fatalf("retained handoff attempt = %+v", retained.HandoffAttempt)
	}
	if _, err := service.ReconcileDraftHandoffContext(context.Background(), draft.Ref, retained.HandoffAttempt.ID, mail.HandoffResolutionOpened); err != nil {
		t.Fatalf("ReconcileDraftHandoff() error = %v", err)
	}
	if _, err := os.Stat(stagedPath); !os.IsNotExist(err) {
		t.Fatalf("staged attachment still exists after reconciliation: %v", err)
	}
	reconciled, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatalf("GetDraft() after reconciliation error = %v", err)
	}
	if reconciled.HandoffAttempt != nil {
		t.Fatalf("handoff attempt remains after reconciliation: %+v", reconciled.HandoffAttempt)
	}
}

func TestDraftHandoffPreDispatchFailureCleansAttempt(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "ada@example.com"}}, Subject: "Failure", Body: "Body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	handoff := func(_ context.Context, _ compose.Request) (compose.Result, error) {
		return compose.Result{}, &compose.Error{
			Code: "compose_service_unavailable", Message: "service unavailable", State: compose.StateConfirmedFailure,
		}
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftHandoffWith(context.Background(), service, []string{"--ref", draft.Ref, "--json"}, &stdout, &stderr, handoff)
	if code != 1 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"outcome":"not_handed_off"`) ||
		!strings.Contains(stdout.String(), `"dispatch_started":false`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("draft after pre-dispatch failure = %v", err)
	}
	next, err := service.BeginDraftHandoffContext(context.Background(), draft.Ref)
	if err != nil {
		t.Fatalf("BeginDraftHandoff() after pre-dispatch failure = %v", err)
	}
	if err := next.CancelBeforeDispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDraftHandoffCancellationBeforeDispatchReportsCanceledState(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "ada@example.com"}}, Subject: "Canceled", Body: "Body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handoff := func(_ context.Context, _ compose.Request) (compose.Result, error) {
		cancel()
		return compose.Result{}, errors.Join(context.Canceled, &compose.Error{
			Code: "handoff_canceled_before_dispatch", Message: "not dispatched",
			State: compose.StateCanceledBeforeDispatch,
		})
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftHandoffWith(ctx, service, []string{"--ref", draft.Ref, "--json"}, &stdout, &stderr, handoff)
	if code != 1 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"outcome":"not_handed_off"`) ||
		!strings.Contains(stdout.String(), `"dispatch_started":false`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

func TestDraftHandoffDispatchMarkerCancellationReportsCanceledState(t *testing.T) {
	service := mail.NewServiceWithTransport(testGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "ada@example.com"}}, Subject: "Canceled marker", Body: "Body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	handoff := func(_ context.Context, _ compose.Request, observer compose.DispatchObserver) (compose.Result, error) {
		cancel()
		return compose.Result{}, observer()
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftHandoffWithDispatch(ctx, service, []string{"--ref", draft.Ref, "--json"}, &stdout, &stderr, handoff)
	if code != 1 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"outcome":"not_handed_off"`) ||
		!strings.Contains(stdout.String(), `"dispatch_started":false`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

func TestDraftSendRequiresConfirmation(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDraftSend(
		context.Background(), newTestService(), []string{"--ref", "draft_ref", "--json"}, &stdout, &stderr,
	)
	if code != 1 || !strings.Contains(stdout.String(), `"code":"confirmation_required"`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

func TestDraftReconcileTimeoutCoversTransferBudget(t *testing.T) {
	if draftReconcileTimeout < transport.TransferBudgetCap {
		t.Fatalf("draft reconcile timeout = %v, want at least transfer cap %v", draftReconcileTimeout, transport.TransferBudgetCap)
	}
}

func TestRemovedDraftSaveDoesNotStartNativePostflight(t *testing.T) {
	service := mail.NewServiceWithTransport(
		postflightSaveGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})

	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		From: "mail@example.com", To: []mail.Recipient{{Address: "recipient@example.com"}},
		Subject: "Saved", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(
		context.Background(), service, []string{"drafts", "save", "--ref", draft.Ref, "--json"}, &stdout, &stderr,
	)
	if code != 2 || stderr.Len() != 0 || !strings.Contains(stdout.String(), `"code":"unknown_command"`) ||
		strings.Contains(stdout.String(), `"saved_draft"`) || strings.Contains(stdout.String(), "draft_postflight_failed") {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	retained, err := service.GetDraftContext(context.Background(), draft.Ref)
	if err != nil || retained.Revision != draft.Revision || retained.SaveAttempt != nil {
		t.Fatalf("removed save changed the draft: %+v, error=%v", retained, err)
	}
}

type adoptableGateway struct{ testGateway }

func (adoptableGateway) OpenDraft(context.Context, string) (mail.Message, error) {
	return mail.Message{
		Summary:         mail.MessageSummary{Ref: "msg_store_draft", Sender: "Author <author@example.com>", Subject: "Store draft"},
		To:              []mail.Recipient{{Address: "to@example.com"}},
		Content:         "adopted body\n",
		ContentComplete: true,
		Attachments:     []mail.Attachment{{ID: "a1", Name: "file.txt", Size: 16, SizeKnown: true}},
	}, nil
}

type adoptFailGateway struct{ testGateway }

func (adoptFailGateway) OpenDraft(context.Context, string) (mail.Message, error) {
	return mail.Message{}, &mail.OperationError{Code: "not_found", Message: "draft not found"}
}

func TestDraftsAdoptCopiesStoreDraft(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := mail.NewServiceWithTransport(adoptableGateway{}, root, mail.SendTransport{})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDrafts(context.Background(), service, []string{
		"adopt", "--ref", "msg_store_draft", "--json",
	}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	draft := response.Data.Draft
	if draft == nil || draft.Subject != "Store draft" || draft.Body != "adopted body\n" ||
		len(draft.To) != 1 || len(draft.Attachments) != 1 {
		t.Fatalf("draft = %+v", draft)
	}
	directory := filepath.Join(root, draft.Ref+".attachments")
	if !strings.HasPrefix(draft.Attachments[0].Path, directory+string(filepath.Separator)) {
		t.Fatalf("adopted attachment path = %q", draft.Attachments[0].Path)
	}
	content, err := os.ReadFile(draft.Attachments[0].Path)
	if err != nil || string(content) != "attachment bytes" {
		t.Fatalf("adopted attachment content = %q, error = %v", content, err)
	}
}

func TestDraftsAdoptMissingStoreDraftFails(t *testing.T) {
	service := mail.NewServiceWithTransport(adoptFailGateway{}, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := runDrafts(context.Background(), service, []string{
		"adopt", "--ref", "msg_missing", "--json",
	}, &stdout, &stderr)
	if code == 0 || stderr.Len() != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, stdout = %q", err, stdout.String())
	}
	if response.OK || response.Error == nil || response.Error.Code != "not_found" || response.Error.Guidance == nil {
		t.Fatalf("missing-source response = %+v", response)
	}
	guidance := response.Error.Guidance
	if guidance.EffectCertainty != mail.EffectNone || guidance.Retryability != mail.RetryUserInputRequired ||
		guidance.ReplayAllowed || guidance.Recovery.Action != mail.RecoveryCorrect {
		t.Fatalf("missing-source guidance = %+v", guidance)
	}
}

func TestDraftsAdoptPublishedFailureGuidanceInspectsDraftList(t *testing.T) {
	guidance := guidanceForResponse("drafts.adopt", responseData{}, &mail.DraftAdoptionError{
		Ref: "draft_adopted", PublicationStarted: true, StagingRetained: true,
		Err: errors.New("directory sync failed"),
	})
	if guidance.EffectCertainty != mail.EffectUnknown || guidance.Retryability != mail.RetryObserveRequired ||
		guidance.ReplayAllowed || guidance.Recovery.Action != mail.RecoveryInspect ||
		guidance.Recovery.Command != "drafts.list" || !equalStrings(guidance.Recovery.Args, []string{"--json"}) ||
		!strings.Contains(guidance.Recovery.Instruction, "drafts inspect --ref REF --json") {
		t.Fatalf("published-adoption guidance = %+v", guidance)
	}
}

func TestForwardPublicationRecoveryInspectsRetainedDraft(t *testing.T) {
	service, _, _ := newCLIForwardFixture(t)
	ctx := context.Background()
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "recipient@example.com"}}, Body: "Retained body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, ref, command, staging, wantInstruction, forbidden string
		published, retained                                     bool
	}{
		{"published draft", draft.Ref, "drafts.inspect", "/tmp/staging", "If it cannot be found, that alone does not authorize repeating the forward; inspect the retained staging at /tmp/staging before any repetition", "", true, true},
		{"cleanup only", draft.Ref, "drafts.list", "", "An empty list alone does not authorize repeating the forward; the publication outcome remains unknown", "", false, true},
		{"unknown ref", "", "drafts.list", "", "An empty list alone does not authorize repeating the forward; the publication outcome remains unknown", "", true, true},
		{"cleaned staging not referenced", draft.Ref, "drafts.inspect", "/tmp/gone", "the publication outcome remains unknown", "/tmp/gone", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			options := outputOptions{target: projectionTargetDraft, view: defaultDraftOutputView, maxBytes: defaultJSONOutputBytes}
			code := failProjectedEmpty("messages.forward", true, options, &mail.DraftAdoptionError{
				Ref: test.ref, PublicationStarted: test.published, StagingRetained: test.retained, StagingPath: test.staging,
				Err: errors.New("retained publication evidence"),
			}, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || response.Error == nil || response.Error.Guidance == nil {
				t.Fatalf("forward failure: code=%d response=%s err=%v", code, &stdout, err)
			}
			guidance := response.Error.Guidance
			if guidance.EffectCertainty != mail.EffectUnknown || guidance.ReplayAllowed ||
				guidance.Retryability != mail.RetryObserveRequired || guidance.Recovery.Command != test.command {
				t.Fatalf("forward recovery: %+v", guidance)
			}
			if !strings.Contains(guidance.Recovery.Instruction, test.wantInstruction) {
				t.Fatalf("forward recovery instruction %q misses %q", guidance.Recovery.Instruction, test.wantInstruction)
			}
			if test.forbidden != "" && strings.Contains(guidance.Recovery.Instruction, test.forbidden) {
				t.Fatalf("forward recovery instruction %q references cleaned staging %q", guidance.Recovery.Instruction, test.forbidden)
			}
			stdout.Reset()
			command := strings.Split(test.command, ".")
			if code := Run(ctx, service, append(command, guidance.Recovery.Args...), &stdout, &stderr); code != 0 {
				t.Fatalf("recovery failed: code=%d response=%s", code, &stdout)
			}
			retained, err := service.GetDraftContext(context.Background(), draft.Ref)
			if err != nil || retained.Revision != draft.Revision {
				t.Fatalf("recovery changed retained draft: %+v %v", retained, err)
			}
		})
	}
}

func TestReplyInfersSenderOnlyForMatchingSelectedAccount(t *testing.T) {
	matching, err := mailref.EncodeAccount("acct-cli-fwd")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := mailref.EncodeToken("acct_", []byte(`{"version":1,"account_id":"acct-cli-fwd"}`))
	if err != nil {
		t.Fatal(err)
	}
	other, err := mailref.EncodeAccount("other")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, account, explicitFrom, wantFrom, wantAccount string
		fromSet                                            bool
	}{
		{"matching", matching, "", "alice@example.com", matching, false},
		{"legacy reference", legacy, "", "alice@example.com", legacy, false},
		{"different", other, "", "", other, false},
		{"explicit", matching, "named@example.com", "named@example.com", matching, true},
		{"explicit empty", matching, "", "", matching, true},
		{"no account derives", "", "", "alice@example.com", matching, false},
		{"no account explicit empty stays empty but binds account", "", "", "", matching, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, source, _ := newCLIForwardFixture(t)
			args := []string{"messages", "reply", "--ref", source, "--body", "Reply", "--json"}
			if test.account != "" {
				args = append(args, "--account", test.account)
			}
			if test.fromSet {
				args = append(args, "--from", test.explicitFrom)
			}
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), service, args, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK ||
				response.Data.Draft == nil || response.Data.Draft.From != test.wantFrom {
				t.Fatalf("reply: code=%d response=%s err=%v", code, &stdout, err)
			}
			if response.Data.Draft.AccountRef != test.wantAccount {
				t.Fatalf("reply account: want %q got %q", test.wantAccount, response.Data.Draft.AccountRef)
			}
		})
	}
}

func TestReplyJSONExplicitEmptySenderStaysEmptyButBindsAccount(t *testing.T) {
	service, source, _ := newCLIForwardFixture(t)
	matching, err := mailref.EncodeAccount("acct-cli-fwd")
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(input, []byte(`{"body":"Reply","from":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{
		"messages", "reply", "--ref", source, "--input", input, "--json",
	}, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK || response.Data.Draft == nil {
		t.Fatalf("reply: code=%d response=%s err=%v", code, &stdout, err)
	}
	if response.Data.Draft.From != "" || response.Data.Draft.AccountRef != matching {
		t.Fatalf("json explicit empty sender: from=%q account=%q", response.Data.Draft.From, response.Data.Draft.AccountRef)
	}
}

type derivedDraftGateway struct {
	testGateway
	source       mail.ThreadSource
	account      mail.Account
	accountErr   error
	accountCalls int
}

func (g *derivedDraftGateway) MessageThreadSource(context.Context, string) (mail.ThreadSource, error) {
	return g.source, nil
}

func (g *derivedDraftGateway) ListAccounts(context.Context) ([]mail.Account, error) {
	g.accountCalls++
	return []mail.Account{g.account}, g.accountErr
}

func TestDerivedDraftReplyIdentityAndNoDraftOnRecipientLoss(t *testing.T) {
	accountRef, err := mailref.EncodeAccount("account")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name                   string
		args                   []string
		state                  string
		malformed, unavailable bool
		wantFrom, wantError    string
		wantCC                 []mail.Recipient
		wantCalls              int
	}{
		{"ambiguous sender and own aliases", []string{"--all"}, "ok", false, false, "", "", []mail.Recipient{{Address: "external@example.com"}}, 1},
		{"explicit sender still filters generated CC", []string{"--all", "--from", "named@example.com"}, "ok", false, false, "named@example.com", "", []mail.Recipient{{Address: "external@example.com"}}, 1},
		{"explicit own CC survives", []string{"--all", "--from", "named@example.com", "--cc", "alias@example.com"}, "ok", false, false, "named@example.com", "", []mail.Recipient{{Address: "alias@example.com"}}, 0},
		{"malformed automatic reply-all", []string{"--all"}, "ok", true, false, "", "invalid_message_source", nil, 1},
		{"malformed ordinary reply", nil, "ok", true, false, "", "", []mail.Recipient{}, 1},
		{"malformed explicit CC", []string{"--all", "--cc", "alias@example.com"}, "ok", true, false, "", "", []mail.Recipient{{Address: "alias@example.com"}}, 1},
		{"malformed explicit empty CC", []string{"--all", "--cc", ""}, "ok", true, false, "", "", []mail.Recipient{}, 1},
		{"degraded has no invented own set", []string{"--all"}, "degraded", false, false, "", "", []mail.Recipient{{Address: "me@example.com"}, {Address: "alias@example.com"}, {Address: "external@example.com"}}, 1},
		{"unavailable has no invented own set", []string{"--all"}, "ok", false, true, "", "", []mail.Recipient{{Address: "me@example.com"}, {Address: "alias@example.com"}, {Address: "external@example.com"}}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			gateway := &derivedDraftGateway{account: mail.Account{Ref: accountRef, State: test.state, EmailAddresses: []string{"me@example.com"}, ConfiguredSenderAliases: []string{"alias@example.com"}},
				source: mail.ThreadSource{Subject: "[K List] AW[2]: Update", From: "sender@example.com", MessageID: "<source@example.com>",
					To: []mail.Recipient{{Address: "me@example.com"}}, CC: []mail.Recipient{{Address: "alias@example.com"}, {Address: "external@example.com"}}}}
			if test.malformed {
				gateway.source.RecipientParseError = errors.New("source recipient parse loss")
			}
			if test.unavailable {
				gateway.accountErr = errors.New("catalog unavailable")
			}
			service := mail.NewServiceWithTransport(gateway, root, mail.SendTransport{})
			var stdout, stderr bytes.Buffer
			args := append([]string{"--ref", jsonInputSourceRef(t), "--body", "Reply", "--json"}, test.args...)
			code := runMessageReply(context.Background(), service, args, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
				t.Fatalf("response = %q, error = %v", stdout.String(), err)
			}
			if gateway.accountCalls != test.wantCalls || stderr.Len() != 0 {
				t.Fatalf("account calls = %d, want %d; stderr = %q", gateway.accountCalls, test.wantCalls, stderr.String())
			}
			if test.wantError != "" {
				entries, err := os.ReadDir(root)
				if code != 1 || response.OK || response.Error == nil || response.Error.Code != test.wantError || response.Data.Draft != nil || err != nil || len(entries) != 0 {
					t.Fatalf("failed reply created state: code=%d response=%+v entries=%v error=%v", code, response, entries, err)
				}
				return
			}
			if code != 0 || !response.OK || response.Data.Draft == nil {
				t.Fatalf("code = %d, response = %s", code, stdout.String())
			}
			draft, err := service.GetDraftContext(context.Background(), response.Data.Draft.Ref)
			if err != nil || draft.From != test.wantFrom || !reflect.DeepEqual(draft.CC, test.wantCC) || draft.Subject != "Re: [K List] Update" || len(draft.To) != 1 || draft.To[0].Address != "sender@example.com" {
				t.Fatalf("persisted reply = %+v, error = %v", draft, err)
			}
			// The verified source account binds when the sender inference runs
			// and resolves it, even when the sender itself stays open, because
			// account resolution is independent of the sender choice. An explicit
			// sender needs no inference and binds nothing; an unusable or
			// unavailable account binds nothing either.
			if test.wantFrom == "" && test.state == "ok" && !test.unavailable && draft.AccountRef != accountRef {
				t.Fatalf("verified source account not bound: %q", draft.AccountRef)
			}
			if (test.wantFrom != "" || test.state != "ok" || test.unavailable) && draft.AccountRef != "" {
				t.Fatalf("unexpected inferred account binding: %q", draft.AccountRef)
			}
		})
	}
}

func TestReplyAmbiguousSenderEmptyVariantsBlockersAndUpdate(t *testing.T) {
	accountRef, err := mailref.EncodeAccount("account")
	if err != nil {
		t.Fatal(err)
	}
	newFixture := func(t *testing.T) (*mail.Service, *derivedDraftGateway) {
		t.Helper()
		gateway := &derivedDraftGateway{
			account: mail.Account{Ref: accountRef, State: "ok", EmailAddresses: []string{"me@example.com"}, ConfiguredSenderAliases: []string{"alias@example.com"}},
			source: mail.ThreadSource{Subject: "Update", From: "sender@example.com", MessageID: "<source@example.com>",
				To: []mail.Recipient{{Address: "me@example.com"}}, CC: []mail.Recipient{{Address: "alias@example.com"}, {Address: "external@example.com"}}},
		}
		return mail.NewServiceWithTransport(gateway, t.TempDir(), mail.SendTransport{}), gateway
	}

	// With two matching own identities the sender stays open in every input
	// variant, the verified source account binds, and the only content blocker
	// is the missing sender; a follow-up reviewed update keeps the binding and
	// clears the blocker.
	for _, variant := range []struct {
		name     string
		jsonBody bool
		args     []string
	}{
		{"omitted from", false, nil},
		{"flag empty from", false, []string{"--from", ""}},
		{"json empty from", true, nil},
	} {
		t.Run(variant.name, func(t *testing.T) {
			service, _ := newFixture(t)
			args := []string{"messages", "reply", "--ref", jsonInputSourceRef(t), "--json"}
			if variant.jsonBody {
				input := filepath.Join(t.TempDir(), "reply.json")
				if err := os.WriteFile(input, []byte(`{"body":"Reply","from":""}`), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--input", input)
			} else {
				args = append(args, "--body", "Reply")
			}
			args = append(args, variant.args...)
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), service, args, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK || response.Data.Draft == nil {
				t.Fatalf("reply: code=%d response=%s err=%v", code, &stdout, err)
			}
			draft := response.Data.Draft
			if draft.From != "" || draft.AccountRef != accountRef {
				t.Fatalf("from=%q account=%q, want empty sender bound to %q", draft.From, draft.AccountRef, accountRef)
			}
			var wire struct {
				Data struct {
					Draft struct {
						SendBlockers []string `json:"send_blockers"`
					} `json:"draft"`
				} `json:"data"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			if len(wire.Data.Draft.SendBlockers) != 1 || wire.Data.Draft.SendBlockers[0] != "from_missing" {
				t.Fatalf("send_blockers = %v, want exactly [from_missing]", wire.Data.Draft.SendBlockers)
			}

			var updateOut, updateErr bytes.Buffer
			updateCode := Run(context.Background(), service, []string{
				"drafts", "update", "--ref", draft.Ref, "--expected-revision", draft.Revision,
				"--from", "me@example.com", "--json",
			}, &updateOut, &updateErr)
			if updateCode != 0 {
				t.Fatalf("drafts update code=%d stdout=%s stderr=%s", updateCode, &updateOut, &updateErr)
			}
			updated, err := service.GetDraftContext(context.Background(), draft.Ref)
			if err != nil {
				t.Fatal(err)
			}
			if updated.From != "me@example.com" || updated.AccountRef != accountRef {
				t.Fatalf("updated draft: from=%q account=%q, want sender set with binding kept", updated.From, updated.AccountRef)
			}
			if blockers := mail.SendBlockers(updated); len(blockers) != 0 {
				t.Fatalf("send blockers after update = %v, want none", blockers)
			}
		})
	}

	// An explicit foreign account stays exactly as supplied without inference.
	t.Run("explicit other account preserved", func(t *testing.T) {
		service, _ := newFixture(t)
		otherRef, err := mailref.EncodeAccount("other")
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), service, []string{
			"messages", "reply", "--ref", jsonInputSourceRef(t), "--body", "Reply",
			"--account", otherRef, "--json",
		}, &stdout, &stderr)
		var response envelope
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK || response.Data.Draft == nil {
			t.Fatalf("reply: code=%d response=%s err=%v", code, &stdout, err)
		}
		if response.Data.Draft.AccountRef != otherRef {
			t.Fatalf("account = %q, want explicit %q", response.Data.Draft.AccountRef, otherRef)
		}
	})
}
