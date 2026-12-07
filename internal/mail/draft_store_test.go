package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

type draftGateway struct {
	gatewayStub
	saves   int
	saveErr error
}

type durableDraftSaveGateway struct {
	gatewayStub
	reconcileCalls int
}

type unknownDraftSaveGateway struct {
	durableDraftSaveGateway
}

type contentRenderCounter struct {
	calls atomic.Int64
}

func (c *contentRenderCounter) ContentRendered() {
	c.calls.Add(1)
}

func (g *durableDraftSaveGateway) ReconcileDraftSave(
	_ context.Context,
	_ Draft,
	attempt DraftSaveAttempt,
) (DraftSaveEvidence, error) {
	g.reconcileCalls++
	return DraftSaveEvidence{
		InvocationStarted: true, AcceptedByMail: true,
		ObservedMessage:     MessageSummary{Ref: "msg_observed", Subject: "Saved once"},
		ObservationBaseline: attempt.ObservationBaseline, Materialized: attempt.Materialized,
	}, nil
}

func (g *unknownDraftSaveGateway) ReconcileDraftSave(
	_ context.Context,
	_ Draft,
	attempt DraftSaveAttempt,
) (DraftSaveEvidence, error) {
	g.reconcileCalls++
	return DraftSaveEvidence{
		ObservationBaseline: attempt.ObservationBaseline,
		Materialized:        attempt.Materialized,
	}, nil
}

func (g *draftGateway) SaveDraft(_ context.Context, draft Draft) (MessageSummary, error) {
	g.saves++
	return MessageSummary{Ref: "msg_saved", Subject: draft.Subject}, g.saveErr
}

func TestPrepareDraftRejectsResourceExhaustion(t *testing.T) {
	recipient := Recipient{Address: "recipient@example.com"}
	tests := []struct {
		name  string
		input DraftInput
	}{
		{name: "subject", input: DraftInput{
			To: []Recipient{recipient}, Subject: strings.Repeat("x", MaximumDraftSubjectBytes+1), Body: "Body",
		}},
		{name: "body", input: DraftInput{
			To: []Recipient{recipient}, Body: strings.Repeat("x", MaximumDraftBodyBytes+1),
		}},
		{name: "recipients", input: DraftInput{
			To: make([]Recipient, MaximumDraftRecipients+1), Body: "Body",
		}},
		{name: "attachment count", input: DraftInput{
			To: []Recipient{recipient}, Body: "Body",
			Attachments: make([]string, MaximumDraftAttachments+1),
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := prepareDraft(CreateDraftRequest{Input: test.input}); err == nil {
				t.Fatal("prepareDraft() error = nil")
			}
		})
	}

	attachment, err := os.CreateTemp(t.TempDir(), "oversized-attachment-")
	if err != nil {
		t.Fatalf("CreateTemp() error = %v", err)
	}
	if err := attachment.Truncate(MaximumDraftAttachmentBytes + 1); err != nil {
		t.Fatalf("Truncate() error = %v", err)
	}
	if err := attachment.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := prepareDraft(CreateDraftRequest{Input: DraftInput{
		To: []Recipient{recipient}, Body: "Body", Attachments: []string{attachment.Name()},
	}}); err == nil {
		t.Fatal("prepareDraft(oversized attachment) error = nil")
	}
}

func TestMissingGatewayRejectsComposeWithoutPanicking(t *testing.T) {
	service := NewServiceWithDraftRoot(nil, filepath.Join(t.TempDir(), "drafts"))
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Local review", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SaveDraft(context.Background(), draft.Ref); errorCode(err) != "compose_automation_unsupported" {
		t.Fatalf("SaveDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "send_transport_unavailable" {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("GetDraft() after blocked compose error = %v", err)
	}
}

func TestSendDraftStopsWhenContextIsCanceledBeforeStart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := service.SendDraft(ctx, SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "draft_operation_canceled" {
		t.Fatalf("SendDraft() error = %v, want draft_operation_canceled", err)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("transport calls = submitter %d, mirror %d, want zero", submitter.calls, mirror.calls)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("GetDraft() after canceled send = %v", err)
	}
}

func TestSaveDraftStopsWhenContextIsCanceledBeforeStart(t *testing.T) {
	gateway := &draftGateway{}
	service := NewServiceWithDraftRoot(gateway, filepath.Join(t.TempDir(), "drafts"))
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "mail@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Canceled save", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := service.SaveDraft(ctx, draft.Ref); errorCode(err) != "draft_operation_canceled" {
		t.Fatalf("SaveDraft() error = %v, want draft_operation_canceled", err)
	}
	if gateway.saves != 0 {
		t.Fatalf("gateway saves = %d, want zero", gateway.saves)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("GetDraft() after canceled save = %v", err)
	}
}

func TestPrepareDraftHandoffRejectsUnsupportedSemantics(t *testing.T) {
	tests := []struct {
		name  string
		input DraftInput
	}{
		{name: "explicit sender", input: DraftInput{
			From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}}, Body: "Body",
		}},
		{name: "CC", input: DraftInput{
			To: []Recipient{{Address: "recipient@example.com"}}, CC: []Recipient{{Address: "cc@example.com"}}, Body: "Body",
		}},
		{name: "BCC", input: DraftInput{
			To: []Recipient{{Address: "recipient@example.com"}}, BCC: []Recipient{{Address: "bcc@example.com"}}, Body: "Body",
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := NewServiceWithDraftRoot(&gatewayStub{}, filepath.Join(t.TempDir(), "drafts"))
			draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: test.input})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := service.PrepareDraftHandoffContext(context.Background(), draft.Ref); err == nil {
				t.Fatal("PrepareDraftHandoff() error = nil")
			}
		})
	}
}

func TestSaveDraftPersistsToMailBeforeLocalCleanup(t *testing.T) {
	gateway := &draftGateway{}
	gateway.mailboxes = nil
	service := NewServiceWithDraftRoot(gateway, filepath.Join(t.TempDir(), "drafts"))
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "mail@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Saved", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	gateway.accounts = []Account{{EmailAddresses: []string{"mail@example.com"}}}
	saved, err := service.SaveDraft(context.Background(), draft.Ref)
	if err != nil || saved.Message.Ref != "msg_saved" || gateway.saves != 1 {
		t.Fatalf("SaveDraft() = %+v, error = %v, saves = %d", saved, err, gateway.saves)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err == nil {
		t.Fatal("saved local draft still exists")
	}
}

func TestSaveDraftReconcilesHistoricalClaimWithoutNewInvocation(t *testing.T) {
	gateway := &durableDraftSaveGateway{}
	gateway.accounts = []Account{{EmailAddresses: []string{"mail@example.com"}}}
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(gateway, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "mail@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Saved once", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	baseline := &SendObservationBaseline{
		StoreUUID: "store", MaximumRowID: 1, CapturedUnix: 1, SentMailboxIDs: []int64{1},
	}
	writeLegacyDraftSaveAttempt(t, root, draft.Ref, baseline)
	saved, err := service.SaveDraft(context.Background(), draft.Ref)
	if err != nil || saved.Message.Ref != "msg_observed" {
		t.Fatalf("reconciled SaveDraft() = %+v, error = %v", saved, err)
	}
	if gateway.reconcileCalls != 1 {
		t.Fatalf("reconcile calls = %d, want 1", gateway.reconcileCalls)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); errorCode(err) != "not_found" {
		t.Fatalf("GetDraft() after reconcile error = %v", err)
	}
}

func TestSaveDraftRetainsLegacyClaimAfterUnprovenReconcile(t *testing.T) {
	gateway := &unknownDraftSaveGateway{}
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(gateway, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	writeLegacyDraftSaveAttempt(t, root, draft.Ref, &SendObservationBaseline{
		StoreUUID: "store", MaximumRowID: 1, CapturedUnix: 1, SentMailboxIDs: []int64{1},
	})
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := service.SaveDraft(context.Background(), draft.Ref); errorCode(err) != "draft_save_outcome_unknown" {
			t.Fatalf("SaveDraft() attempt %d error = %v", attempt, err)
		}
		current, err := service.GetDraftContext(context.Background(), draft.Ref)
		if err != nil {
			t.Fatalf("GetDraft() after attempt %d error = %v", attempt, err)
		}
		if current.SaveAttempt == nil || current.SaveAttempt.ID != "save_legacy" {
			t.Fatalf("SaveAttempt after attempt %d = %+v, want retained legacy claim", attempt, current.SaveAttempt)
		}
	}
	if gateway.reconcileCalls != 2 {
		t.Fatalf("reconcile calls = %d, want one idempotent retry per command", gateway.reconcileCalls)
	}
}

func TestSaveDraftReportsPostflightFailureWithoutRetainingLocalDraft(t *testing.T) {
	gateway := &draftGateway{saveErr: &OperationError{
		Code: "bridge_cleanup_failed", Message: "private bridge request remained",
	}}
	service := NewServiceWithDraftRoot(gateway, filepath.Join(t.TempDir(), "drafts"))
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "mail@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Saved", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	gateway.accounts = []Account{{EmailAddresses: []string{"mail@example.com"}}}
	saved, err := service.SaveDraft(context.Background(), draft.Ref)
	if errorCode(err) != "draft_postflight_failed" || saved.Message.Ref != "msg_saved" {
		t.Fatalf("SaveDraft() = %+v, error = %v", saved, err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err == nil {
		t.Fatal("observed native draft left a retryable local draft")
	}
}

// Listing returns summaries without body content and without canonical
// re-rendering: the render observer must not move during ListDrafts, even
// with Markdown and HTML drafts present.
func TestListDraftsReturnsSummariesWithoutRender(t *testing.T) {
	t.Parallel()
	service := NewServiceWithDraftRoot(nil, filepath.Join(t.TempDir(), "drafts"))
	observer := &contentRenderCounter{}
	service.contentObserver = observer
	t.Cleanup(func() { service.contentObserver = nil })
	plain, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "a@example.com"}},
		Subject: "Plain", Body: "Hello\n",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	rich, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "b@example.com"}},
		Subject: "Rich", Body: "# Title\n\nSome *text*.\n", BodyFormat: DraftBodyMarkdown,
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	html, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "c@example.com"}},
		Subject: "Page", Body: "<p>Hi</p>", BodyFormat: DraftBodyHTML,
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if calls := observer.calls.Load(); calls != 3 {
		t.Fatalf("CreateDraft() render calls = %d, want 3", calls)
	}
	observer.calls.Store(0)
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	summaries := page.Drafts
	if err != nil {
		t.Fatalf("ListDrafts() error = %v", err)
	}
	if calls := observer.calls.Load(); calls != 0 {
		t.Fatalf("ListDrafts() rendered %d bodies, want zero", calls)
	}
	if len(summaries) != 3 {
		t.Fatalf("ListDrafts() = %d summaries, want 3", len(summaries))
	}
	byRef := make(map[string]DraftSummary, len(summaries))
	for _, summary := range summaries {
		byRef[summary.Ref] = summary
	}
	for _, want := range []struct {
		ref     string
		subject string
		format  DraftBodyFormat
	}{
		{plain.Ref, "Plain", DraftBodyPlain},
		{rich.Ref, "Rich", DraftBodyMarkdown},
		{html.Ref, "Page", DraftBodyHTML},
	} {
		got, ok := byRef[want.ref]
		if !ok {
			t.Fatalf("missing summary for %s", want.ref)
		}
		if got.Subject != want.subject || got.From != "sender@example.com" || got.BodyFormat != want.format {
			t.Fatalf("summary = %+v, want subject/format envelope", got)
		}
		if len(got.To) != 1 || got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
			t.Fatalf("summary = %+v, want recipients and timestamps", got)
		}
		if got.EverSent || got.SendAttempt != nil || got.StateError != "" {
			t.Fatalf("summary = %+v, want pristine state", got)
		}
	}
	raw, err := json.Marshal(summaries)
	if err != nil {
		t.Fatalf("marshal summaries: %v", err)
	}
	for _, leaked := range []string{"Hello", "Title", "Hi</p>", "body_html", "body_source", `"body":`} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("list output contains %q: body content leaked into summaries", leaked)
		}
	}
}

// A draft whose body fails canonical validation still appears in the list
// and in inspect: read paths validate structure only, while the mutation
// gates keep the full canonical check and reject the tampered draft.
func TestListDraftsKeepsCorruptBodyDraft(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	observer := &contentRenderCounter{}
	service.contentObserver = observer
	t.Cleanup(func() { service.contentObserver = nil })
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "a@example.com"}},
		Subject: "Rich", BodyFormat: DraftBodyHTML,
		Body: `<p onclick="private()">Visible</p><script>private()</script>`,
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if len(draft.ContentDiagnostics) == 0 {
		t.Fatal("fixture draft stores no diagnostics; the trust path is not exercised")
	}
	path := filepath.Join(root, draft.Ref+".json")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read draft file: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(payload, &document); err != nil {
		t.Fatalf("decode draft file: %v", err)
	}
	document["body"] = "tampered body that no longer matches the canonical rendering"
	tampered, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode tampered draft: %v", err)
	}
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatalf("write tampered draft: %v", err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("GetDraft() rejected a structurally valid draft: %v", err)
	}
	if calls := observer.calls.Load(); calls != 1 {
		t.Fatalf("draft preparation render calls = %d, want 1 (inspect must not re-render)", calls)
	}
	if _, err := service.UpdateDraftContext(context.Background(), UpdateDraftRequest{
		Ref: draft.Ref, ExpectedRevision: draft.Revision,
		Input: DraftInput{To: draft.To, Subject: draft.Subject, Body: draft.Body, BodyFormat: draft.BodyFormat},
	}); err == nil {
		t.Fatal("UpdateDraftContext() accepted a tampered body; the mutation gate is broken")
	}
	observer.calls.Store(0)
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	summaries := page.Drafts
	if err != nil {
		t.Fatalf("ListDrafts() error = %v", err)
	}
	if len(summaries) != 1 || summaries[0].Ref != draft.Ref || summaries[0].Subject != "Rich" {
		t.Fatalf("ListDrafts() = %+v, want the tampered draft listed by envelope", summaries)
	}
	if calls := observer.calls.Load(); calls != 0 {
		t.Fatalf("ListDrafts() rendered %d bodies, want zero", calls)
	}
}

// The summary carries attempt metadata and derives EverSent from send state,
// while materialized content stays out of the list projection.
func TestDraftSummaryFromKeepsAttemptState(t *testing.T) {
	body := "secret send body"
	attempt := &SendAttempt{
		ID: "attempt_1", Outcome: SendOutcomeUnknown,
		Materialized: &SendMaterialization{Subject: "secret subject", Body: &body},
	}
	saveAttempt := &DraftSaveAttempt{
		ID: "save_1", ObservationBaseline: &SendObservationBaseline{StoreUUID: "store"},
		Materialized: &SendMaterialization{Subject: "secret save subject", Body: &body},
	}
	summary := draftSummaryFrom(Draft{
		Ref: "draft_ref", Subject: "S", BodyFormat: DraftBodyPlain,
		SendAttempt: attempt, SaveAttempt: saveAttempt,
	})
	if !summary.EverSent || summary.SendAttempt == nil || summary.SendAttempt.ID != attempt.ID ||
		summary.SaveAttempt == nil || summary.SaveAttempt.ID != saveAttempt.ID {
		t.Fatalf("summary = %+v, want attempt state with EverSent", summary)
	}
	payload, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("json.Marshal(summary) error = %v", err)
	}
	output := string(payload)
	for _, leaked := range []string{"secret send body", "secret subject", "secret save subject", `"materialized"`} {
		if strings.Contains(output, leaked) {
			t.Fatalf("summary JSON contains %q: attempt content leaked: %s", leaked, output)
		}
	}
	plain := draftSummaryFrom(Draft{Ref: "draft_other"})
	if plain.EverSent || plain.SendAttempt != nil {
		t.Fatalf("summary = %+v, want pristine state", plain)
	}
}

func TestListDraftsRedactsLegacySaveAttemptMaterializedBody(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Listed", Body: "draft body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	attempt := writeLegacyDraftSaveAttempt(t, root, draft.Ref, &SendObservationBaseline{
		StoreUUID: "store", MaximumRowID: 1, CapturedUnix: 1, SentMailboxIDs: []int64{1},
	})
	body := "legacy save body"
	attempt.Materialized = &SendMaterialization{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "legacy save subject", Body: &body,
	}
	if err := replaceDraftSaveAttempt(context.Background(), root, draft.Ref, attempt); err != nil {
		t.Fatalf("replaceDraftSaveAttempt() error = %v", err)
	}

	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	summaries := page.Drafts
	if err != nil {
		t.Fatalf("ListDrafts() error = %v", err)
	}
	payload, err := json.Marshal(summaries)
	if err != nil {
		t.Fatalf("json.Marshal(summaries) error = %v", err)
	}
	output := string(payload)
	for _, leaked := range []string{"legacy save body", "legacy save subject", `"materialized"`} {
		if strings.Contains(output, leaked) {
			t.Fatalf("ListDrafts() JSON contains %q: save content leaked: %s", leaked, output)
		}
	}
	if !strings.Contains(output, `"save_attempt"`) {
		t.Fatalf("ListDrafts() JSON = %s, want redacted save-attempt metadata", output)
	}
}

func writeLegacyDraftSaveAttempt(
	t *testing.T,
	root string,
	ref string,
	baseline *SendObservationBaseline,
) DraftSaveAttempt {
	t.Helper()
	now := time.Unix(1, 0).UTC()
	attempt := DraftSaveAttempt{
		ID: "save_legacy", StartedAt: now, UpdatedAt: now,
		ObservationBaseline: cloneSendObservationBaseline(baseline),
	}
	if err := replaceDraftSaveAttempt(context.Background(), root, ref, attempt); err != nil {
		t.Fatalf("replaceDraftSaveAttempt() error = %v", err)
	}
	return attempt
}

func TestDraftSaveClaimRejectsNilBaselineBeforePersistence(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	attempt := DraftSaveAttempt{
		ID: "save_nil_baseline", StartedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
	}
	if err := replaceDraftSaveAttempt(context.Background(), root, draft.Ref, attempt); err == nil {
		t.Fatal("replaceDraftSaveAttempt() error = nil, want nil-baseline rejection")
	}
	path, err := saveClaimPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("saveClaimPath() error = %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("save claim stat error = %v, want no persisted claim", err)
	}
}

func TestDraftSaveClaimReadRejectsNilBaseline(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	path, err := saveClaimPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("saveClaimPath() error = %v", err)
	}
	payload, err := json.Marshal(storedDraftSaveAttempt{
		Version: 1, DraftRef: draft.Ref,
		Attempt: DraftSaveAttempt{
			ID: "save_nil_baseline", StartedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(),
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("write save claim: %v", err)
	}
	if _, err := readDraftSaveAttempt(context.Background(), root, draft.Ref); err == nil {
		t.Fatal("readDraftSaveAttempt() error = nil, want nil-baseline rejection")
	}
}

func TestListDraftsBoundsOversizedLegacySaveAttempt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Listed", Body: "draft body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	path, err := saveClaimPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("saveClaimPath() error = %v", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	if err := file.Truncate(maximumDraftStateBytes + 1); err != nil {
		_ = file.Close()
		t.Fatalf("Truncate() error = %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	summaries := page.Drafts
	if err != nil {
		t.Fatalf("ListDrafts() error = %v", err)
	}
	if len(summaries) != 1 || summaries[0].StateError == "" {
		t.Fatalf("ListDrafts() = %+v, want bounded save-claim state error", summaries)
	}
}

func TestDraftLifecycleAndAttachmentIntegrity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attachmentPath := filepath.Join(t.TempDir(), "brief.txt")
	if err := os.WriteFile(attachmentPath, []byte("version one"), 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	submitter := &stubSubmitter{evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK", MessageID: "<id@icloud.com>"}}
	mirror := &stubMirror{evidence: transport.AppendEvidence{Mailbox: "Sent", Appended: true}}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"},
	})
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Kind: DraftKindNew, Input: DraftInput{
		From:    "sender@icloud.com",
		To:      []Recipient{{Name: "Ada", Address: "ada@example.com"}},
		Subject: "Subject", Body: "Exact body\n", Attachments: []string{attachmentPath},
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].SHA256 == "" {
		t.Fatalf("draft attachments = %+v", draft.Attachments)
	}
	updated, err := service.UpdateDraftContext(context.Background(), UpdateDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision, Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "ada@example.com"}},
		Subject: "Updated", Body: "Exact body\n",
		Attachments: []string{attachmentPath},
	}})
	if err != nil || updated.Ref != draft.Ref || updated.CreatedAt != draft.CreatedAt {
		t.Fatalf("UpdateDraft() = %+v, error = %v", updated, err)
	}
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	drafts := page.Drafts
	if err != nil || len(drafts) != 1 || drafts[0].Subject != "Updated" {
		t.Fatalf("ListDrafts() = %+v, error = %v", drafts, err)
	}
	if err := os.WriteFile(attachmentPath, []byte("version two"), 0o600); err != nil {
		t.Fatalf("change attachment: %v", err)
	}
	result, sendErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: updated.Ref, ExpectedRevision: updated.Revision})
	if sendErr == nil || submitter.calls != 0 || !strings.Contains(sendErr.Error(), filepath.Base(attachmentPath)) {
		t.Fatalf("changed attachment send result = %+v, error = %v, submits = %d", result, sendErr, submitter.calls)
	}
	if err := os.WriteFile(attachmentPath, []byte("version one"), 0o600); err != nil {
		t.Fatalf("restore attachment: %v", err)
	}
	result, err = service.SendDraft(context.Background(), SendDraftRequest{Ref: updated.Ref, ExpectedRevision: updated.Revision})
	if err != nil || result.Outcome != SendOutcomeSent || !result.Accepted || submitter.calls != 1 || mirror.calls != 1 {
		t.Fatalf("SendDraft() = %+v, error = %v, submits = %d", result, err, submitter.calls)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err == nil {
		t.Fatal("sent draft still exists")
	}
}

// The credential lookup mutates the path after send-time verification. The
// submitter must still receive the verified in-memory snapshot rather than
// causing a second read during composition.
func TestSendDraftUsesVerifiedAttachmentSnapshot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attachmentPath := filepath.Join(t.TempDir(), "brief.txt")
	original := []byte("version one")
	if err := os.WriteFile(attachmentPath, original, 0o600); err != nil {
		t.Fatalf("write attachment: %v", err)
	}
	submitter, mirror := sendTransportStubs()
	credentials := &stubCredentials{
		password: "secret",
		loadHook: func() {
			if err := os.WriteFile(attachmentPath, []byte("version two"), 0o600); err != nil {
				t.Fatalf("mutate attachment during credential load: %v", err)
			}
		},
	}
	service := newTransportService(root, submitter, mirror, credentials)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Send test", Body: "Body", Attachments: []string{attachmentPath},
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if submitter.calls != 1 {
		t.Fatalf("submitter calls = %d, want one", submitter.calls)
	}
	message := string(submitter.lastMessage)
	originalEncoded := base64.StdEncoding.EncodeToString(original)
	changedEncoded := base64.StdEncoding.EncodeToString([]byte("version two"))
	if !strings.Contains(message, originalEncoded) || strings.Contains(message, changedEncoded) {
		t.Fatalf("submitted message did not use the verified snapshot: %q", message)
	}
}

func TestSendNewDraftRequiresExplicitSender(t *testing.T) {
	service := NewServiceWithDraftRoot(&draftGateway{}, filepath.Join(t.TempDir(), "drafts"))
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Kind: DraftKindNew, Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Subject", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "invalid_argument" {
		t.Fatalf("SendDraft() error = %v, want invalid_argument", err)
	}
}

func TestDerivedDraftValidation(t *testing.T) {
	service := NewServiceWithDraftRoot(&draftGateway{}, filepath.Join(t.TempDir(), "drafts"))
	if _, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Kind: DraftKindReply, Input: DraftInput{Body: "Reply"}}); err == nil {
		t.Fatal("reply without source error = nil")
	}
	if _, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Kind: DraftKindReply, SourceRef: "msg_ref", Input: DraftInput{Body: "Reply"},
	}); errorCode(err) != "invalid_argument" {
		t.Fatalf("reply with non-store source error = %v", err)
	}
	if _, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Kind: DraftKindForward, SourceRef: storeBoundSourceRef(t), Input: DraftInput{Body: "Forward"},
	}); errorCode(err) != "invalid_argument" {
		t.Fatalf("forward without recipient error = %v", err)
	}
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{
		Kind: DraftKindReply, SourceRef: storeBoundSourceRef(t), ReplyAll: true, Input: DraftInput{Body: "Reply"},
	})
	if err != nil || draft.Kind != DraftKindReply || !draft.ReplyAll {
		t.Fatalf("reply draft = %+v, error = %v", draft, err)
	}
}

func TestDraftValidationRejectsDuplicateRecipientAcrossRoles(t *testing.T) {
	service := NewServiceWithDraftRoot(&draftGateway{}, filepath.Join(t.TempDir(), "drafts"))
	_, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "person@example.com"}},
		CC: []Recipient{{Address: "person@EXAMPLE.COM"}}, Body: "Body",
	}})
	if errorCode(err) != "invalid_argument" {
		t.Fatalf("CreateDraft() error = %v, want invalid_argument", err)
	}
}

func storeBoundSourceRef(t *testing.T) string {
	t.Helper()
	ref, err := mailref.EncodeMessage(mailref.Message{
		AccountID: "account", MailboxPath: []string{"Inbox"}, LibraryID: "42",
		ExpectedStoreUUID: "store", ExpectedStoreMailboxID: 1,
	})
	if err != nil {
		t.Fatalf("mailref.EncodeMessage() error = %v", err)
	}
	return ref
}

func TestClaimedDraftBlocksMutationUntilExplicitDiscard(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	_, updateErr := service.UpdateDraftContext(context.Background(), UpdateDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision, Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Body: "changed",
	}})
	if errorCode(updateErr) != "send_retry_blocked" {
		t.Fatalf("UpdateDraft() error = %v", updateErr)
	}
	if err := service.DiscardDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("DiscardDraft() error = %v", err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err == nil {
		t.Fatal("discarded claimed draft still exists")
	}
	claimPath, err := sendClaimPath(root, draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("send claim still exists: %v", err)
	}
}

// The child process holds the lease until the parent closes its stdin, so the
// parent's acquisition is proven to wait on the held lock (it reaches its
// context wait) and to succeed only after the release, without fixed sleeps.
func TestDraftLeaseSerializesProcesses(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	ref := "draft_abcdefghijklmnopqrstuvwx"
	command, release := startDraftLockHelper(t, root, ref)
	waiting := &controlledDraftContext{done: make(chan struct{}), observed: make(chan struct{}), err: context.Canceled}
	result := make(chan error, 1)
	go func() {
		lease, err := acquireDraftLease(waiting, root, ref)
		if err == nil {
			err = lease.release()
		}
		result <- err
	}()
	select {
	case <-waiting.observed:
	case err := <-result:
		_ = release.Close()
		_ = command.Wait()
		t.Fatalf("acquisition finished without waiting for the held lease: %v", err)
	}
	select {
	case err := <-result:
		_ = release.Close()
		_ = command.Wait()
		t.Fatalf("acquisition finished while another process held the lease: %v", err)
	default:
	}
	if err := release.Close(); err != nil {
		t.Fatalf("signal release: %v", err)
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("helper Wait() error = %v", err)
	}
	if err := <-result; err != nil {
		t.Fatalf("acquisition after release: %v", err)
	}
}

func TestDraftLeaseTimeoutAndCancellationDoNotReleaseOtherOwner(t *testing.T) {
	tests := []struct {
		name       string
		contextErr error
		wantCode   string
		operation  string
	}{
		{name: "deadline", contextErr: context.DeadlineExceeded, wantCode: "draft_busy", operation: "send"},
		{name: "cancellation", contextErr: context.Canceled, wantCode: "draft_operation_canceled", operation: "send"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			ref := "draft_abcdefghijklmnopqrstuvwx"
			command, release := startDraftLockHelper(t, root, ref)
			defer func() { _ = release.Close(); _ = command.Wait() }()

			controlled := &controlledDraftContext{
				done:     make(chan struct{}),
				observed: make(chan struct{}),
				err:      test.contextErr,
			}
			if err := controlled.Err(); err != nil {
				t.Fatalf("uncanceled context = %v", err)
			}
			select {
			case <-controlled.observed:
				t.Fatal("preflight context check incorrectly signaled lock contention")
			default:
			}
			result := make(chan error, 1)
			go func() {
				_, err := acquireDraftLease(controlled, root, ref)
				result <- err
			}()
			<-controlled.observed
			close(controlled.done)
			leaseErr := <-result
			if test.name == "cancellation" {
				leaseErr = classifyDraftContextError(controlled, leaseErr, test.operation)
			}
			if errorCode(leaseErr) != test.wantCode {
				t.Fatalf("acquireDraftLease() error = %v, want %s", leaseErr, test.wantCode)
			}

			path, err := draftLockPath(root, ref)
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.OpenFile(path, os.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("open held lock: %v", err)
			}
			lockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			_ = file.Close()
			if !errors.Is(lockErr, syscall.EWOULDBLOCK) {
				t.Fatalf("held lock probe error = %v, want EWOULDBLOCK", lockErr)
			}
		})
	}
}

func TestAcquireDraftLeaseUsesUnheldStaleLockFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	ref := "draft_abcdefghijklmnopqrstuvwx"
	path, err := draftLockPath(root, ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("create stale lock: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	lease, err := acquireDraftLease(context.Background(), root, ref)
	if err != nil {
		t.Fatalf("acquireDraftLease() error = %v", err)
	}
	if err := lease.release(); err != nil {
		t.Fatalf("release() error = %v", err)
	}
}

func TestAcquireDraftLeaseCanceledBeforeOpenLeavesNoLock(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	ref := "draft_abcdefghijklmnopqrstuvwx"
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := acquireDraftLease(ctx, root, ref)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("acquireDraftLease() error = %v, want context.Canceled", err)
	}
	path, pathErr := draftLockPath(root, ref)
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("canceled acquisition left lock file: %v", statErr)
	}
}

type controlledDraftContext struct {
	done     chan struct{}
	observed chan struct{}
	err      error
	once     sync.Once
}

func (c *controlledDraftContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (c *controlledDraftContext) Done() <-chan struct{} {
	// Signal only after acquisition observed the held lock and began waiting.
	c.once.Do(func() { close(c.observed) })
	return c.done
}

func (c *controlledDraftContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

func (c *controlledDraftContext) Value(any) any { return nil }

func startDraftLockHelper(t *testing.T, root string, ref string) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=TestDraftLeaseProcessHelper")
	command.Env = append(os.Environ(),
		"MAILCLI_DRAFT_LEASE_HELPER=1", "MAILCLI_DRAFT_ROOT="+root,
		"MAILCLI_DRAFT_REF="+ref,
	)
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe() error = %v", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		t.Fatalf("helper start: %v", err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "locked\n" {
		_ = stdin.Close()
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("helper readiness = %q, error = %v", line, err)
	}
	return command, stdin
}

func TestDraftLeaseProcessHelper(t *testing.T) {
	if os.Getenv("MAILCLI_DRAFT_LEASE_HELPER") != "1" {
		t.Skip("subprocess helper")
	}
	root := os.Getenv("MAILCLI_DRAFT_ROOT")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, err := acquireDraftLease(context.Background(), root, os.Getenv("MAILCLI_DRAFT_REF"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("locked")
	// Hold until the parent closes stdin.
	_, _ = io.ReadAll(os.Stdin)
	if err := lease.release(); err != nil {
		t.Fatal(err)
	}
}

func createSendTestDraft(t *testing.T, service *Service) Draft {
	t.Helper()
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Send test", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	return draft
}

func errorCode(err error) string {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}

func TestDiscardDraftRemovesLockFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	if err := service.DiscardDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("DiscardDraft() error = %v", err)
	}
	assertNoDraftLockFiles(t, root)
}

func TestSendDraftRemovesLockFileOnSuccess(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if result.Outcome != SendOutcomeSent {
		t.Fatalf("SendDraft() outcome = %s, want %s", result.Outcome, SendOutcomeSent)
	}
	assertNoDraftLockFiles(t, root)
}

func TestReconcileUnknownDraftLeavesNoLockFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	_, err := service.ReconcileDraft(context.Background(), "draft_000000000000000000000000")
	if errorCode(err) != "not_found" {
		t.Fatalf("ReconcileDraft() error = %v, want not_found", err)
	}
	// Reconciling never creates a missing draft directory, so no lock exists.
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("reconcile created the draft directory: %v", err)
	}
	// With an existing directory the unknown ref still leaves no lock behind.
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReconcileDraft(context.Background(), "draft_000000000000000000000000"); errorCode(err) != "not_found" {
		t.Fatalf("ReconcileDraft(existing root) error = %v, want not_found", err)
	}
	assertNoDraftLockFiles(t, root)
}

func TestSweepOrphanDraftLocksRemovesUnheldMissingDraftLock(t *testing.T) {
	root := t.TempDir()
	ref := "draft_000000000000000000000000"
	path := filepath.Join(root, ref+".lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	swept, failures, err := sweepOrphanDraftLocks(root, collectPruneTestInventory(t, root))
	if err != nil {
		t.Fatalf("sweepOrphanDraftLocks() error = %v", err)
	}
	if len(failures) != 0 || len(swept) != 1 || swept[0] != ref {
		t.Fatalf("swept = %v, failures = %v", swept, failures)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock stat error = %v, want not-exist", err)
	}
}

func TestSweepOrphanDraftLocksLeavesHeldLock(t *testing.T) {
	root := t.TempDir()
	ref := "draft_000000000000000000000001"
	path := filepath.Join(root, ref+".lock")
	helper := exec.Command(os.Args[0], "-test.run=TestDraftLockHelperProcess", "--", path)
	helper.Env = append(os.Environ(), "MAILCLI_DRAFT_LOCK_HELPER=1")
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe() error = %v", err)
	}
	if err := helper.Start(); err != nil {
		t.Fatalf("helper start: %v", err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		_ = helper.Process.Kill()
		t.Fatalf("helper readiness = %q, error = %v", line, err)
	}
	defer func() { _ = helper.Process.Kill(); _ = helper.Wait() }()

	swept, failures, err := sweepOrphanDraftLocks(root, collectPruneTestInventory(t, root))
	if err != nil {
		t.Fatalf("sweepOrphanDraftLocks() error = %v", err)
	}
	if len(swept) != 0 || len(failures) != 0 {
		t.Fatalf("swept = %v, failures = %v, want held lock untouched", swept, failures)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("held lock stat error = %v", err)
	}
}

func TestDraftLockHelperProcess(t *testing.T) {
	if os.Getenv("MAILCLI_DRAFT_LOCK_HELPER") != "1" {
		return
	}
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	path := os.Args[len(os.Args)-1]
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		os.Exit(2)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		_ = file.Close()
		os.Exit(2)
	}
	fmt.Println("locked")
	select {}
}

func assertNoDraftLockFiles(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".lock") {
			t.Fatalf("orphan draft lock left behind: %s", entry.Name())
		}
	}
}

func ageDraftFile(t *testing.T, root string, ref string, days int) {
	t.Helper()
	path := filepath.Join(root, ref+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	var stored map[string]any
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("Unmarshal draft error = %v", err)
	}
	stored["updated_at"] = time.Now().Add(-time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	payload, err := json.Marshal(stored)
	if err != nil {
		t.Fatalf("Marshal draft error = %v", err)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("WriteFile draft error = %v", err)
	}
}

func TestPruneDryRunListsOnlyStaleNeverSentDrafts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	stale := createSendTestDraft(t, service)
	fresh := createSendTestDraft(t, service)
	ageDraftFile(t, root, stale.Ref, 40)
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour})
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if !result.DryRun {
		t.Fatal("PruneDrafts() without confirm must be a dry run")
	}
	if len(result.Candidates) != 1 || result.Candidates[0].Ref != stale.Ref || result.Candidates[0].AgeDays < 39 {
		t.Fatalf("candidates = %+v, want only %s", result.Candidates, stale.Ref)
	}
	for _, candidate := range result.Candidates {
		if candidate.Ref == fresh.Ref {
			t.Fatalf("fresh draft %s selected for prune", fresh.Ref)
		}
	}
	if _, err := os.Stat(filepath.Join(root, stale.Ref+".json")); err != nil {
		t.Fatalf("dry run deleted the stale draft: %v", err)
	}
}

// Sub-day cutoffs would select every never-sent draft (or reach into the
// future for negative values); the service rejects them like the CLI does.
func TestPruneRejectsSubDayThresholds(t *testing.T) {
	service := NewServiceWithDraftRoot(&draftGateway{}, filepath.Join(t.TempDir(), "drafts"))
	draft := createSendTestDraft(t, service)
	for _, olderThan := range []time.Duration{0, -24 * time.Hour} {
		result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: olderThan, Confirm: true})
		if err == nil || len(result.Candidates) != 0 || result.Removed != nil {
			t.Fatalf("PruneDrafts(%v) = %+v, error = %v; want rejection before any listing", olderThan, result, err)
		}
		if errorCode(err) != "invalid_argument" {
			t.Fatalf("PruneDrafts(%v) error = %v, want invalid_argument", olderThan, err)
		}
	}
	if _, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour}); err != nil {
		t.Fatalf("PruneDrafts(24h) error = %v; the exact 1-day floor is valid", err)
	}
	if _, err := service.GetDraftContext(context.Background(), draft.Ref); err != nil {
		t.Fatalf("rejected prune deleted the draft: %v", err)
	}
}

func TestPruneConfirmRemovesStaleDraftsAndLockFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	stale := createSendTestDraft(t, service)
	fresh := createSendTestDraft(t, service)
	ageDraftFile(t, root, stale.Ref, 40)
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true})
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if len(result.Removed) != 1 || result.Removed[0] != stale.Ref || len(result.Failed) != 0 {
		t.Fatalf("result = %+v, want only %s removed", result, stale.Ref)
	}
	if _, err := os.Stat(filepath.Join(root, stale.Ref+".json")); !os.IsNotExist(err) {
		t.Fatalf("stale draft still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, fresh.Ref+".json")); err != nil {
		t.Fatalf("fresh draft was removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, stale.Ref+".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed draft lock remains: %v", err)
	}
	identity, err := os.Lstat(filepath.Join(root, fresh.Ref+".lock"))
	if err != nil || !identity.Mode().IsRegular() || identity.Mode().Perm() != 0o600 {
		t.Fatalf("live draft lost its private regular lock: %v", err)
	}
}

func TestPruneSkipsDraftsWithSendAttempt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft := createSendTestDraft(t, service)
	ageDraftFile(t, root, draft.Ref, 40)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true})
	if err != nil {
		t.Fatalf("PruneDrafts() error = %v", err)
	}
	if len(result.Candidates) != 0 || len(result.Removed) != 0 {
		t.Fatalf("claimed draft was selected: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("claim-guarded draft was removed: %v", err)
	}
}

func TestListDraftsSurfacesCorruptFiles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Kind: DraftKindNew, Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Valid", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	// Write a corrupt draft file alongside the valid one.
	corruptPath := filepath.Join(root, "draft_corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("write corrupt draft: %v", err)
	}
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	drafts := page.Drafts
	if err != nil {
		t.Fatalf("ListDrafts() error = %v", err)
	}
	if len(drafts) != 2 {
		t.Fatalf("ListDrafts() = %+v, want valid and state-error entries", drafts)
	}
	var foundValid, foundCorrupt bool
	for _, summary := range drafts {
		if summary.Ref == draft.Ref && summary.StateError == "" {
			foundValid = true
		}
		if summary.Ref == "draft_corrupt" {
			foundCorrupt = summary.StateError != ""
		}
	}
	if !foundValid || !foundCorrupt {
		t.Fatalf("ListDrafts() = %+v, want valid and draft_corrupt with state_error", drafts)
	}
}

func TestCreateDraftIsAtomic(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(&draftGateway{}, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Kind: DraftKindNew, Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Atomic", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	// The final draft file must exist and be valid JSON.
	path := filepath.Join(root, draft.Ref+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read draft file: %v", err)
	}
	var stored Draft
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatalf("draft file is not valid JSON: %v", err)
	}
	if stored.Ref != draft.Ref {
		t.Fatalf("stored ref = %q, want %q", stored.Ref, draft.Ref)
	}
	// No temp files should remain.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read draft dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}

// expiringContext reports a deadline from its expireAt-th Err check on.
type expiringContext struct {
	context.Context
	checks, expireAt int
}

func (c *expiringContext) Err() error {
	c.checks++
	if c.checks >= c.expireAt {
		return context.DeadlineExceeded
	}
	return nil
}

func TestDraftHandoffTimeoutNamesTheHandoff(t *testing.T) {
	service := NewServiceWithDraftRoot(nil, t.TempDir())
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Body: "Reviewed",
	}})
	if err != nil {
		t.Fatal(err)
	}
	// The first check admits the handoff; the deadline passes inside the
	// draft read, which reports the handoff.
	_, err = service.PrepareDraftHandoffContext(&expiringContext{Context: context.Background(), expireAt: 2}, draft.Ref)
	if errorCode(err) != "draft_operation_timeout" || !strings.Contains(err.Error(), "draft handoff timed out") {
		t.Fatalf("handoff timeout = %q, %v", errorCode(err), err)
	}
}

func TestFullDraftReadsStopOnCancellation(t *testing.T) {
	root := t.TempDir()
	service := NewServiceWithDraftRoot(nil, root)
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, BodyFormat: DraftBodyHTML,
		Body: "<p>" + strings.Repeat("Large reviewed content. ", 40000) + "</p>",
	}})
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if loaded, err := loadDraftDocument(canceled, root, draft.Ref); !errors.Is(err, context.Canceled) || loaded.Ref != "" {
		t.Fatalf("canceled full draft read = %q, %v", loaded.Ref, err)
	}
	file, err := os.Open(filepath.Join(root, draft.Ref+".json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if payload, err := readFullDraftRecord(canceled, file, info.Size()); !errors.Is(err, context.Canceled) || payload != nil {
		t.Fatalf("canceled full record read = %d bytes, %v", len(payload), err)
	}
	// A cancellation during the read is not damaged draft state.
	if _, err := readDraftFileForInspection(canceled, root, draft.Ref, nil); !errors.Is(err, context.Canceled) || errorCode(err) == "draft_state_error" {
		t.Fatalf("canceled inspection read = %q, %v", errorCode(err), err)
	}
}
