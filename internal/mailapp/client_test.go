package mailapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"mailcli/internal/mail"
)

type runnerStub struct {
	response   string
	err        error
	notStarted bool
	request    string
	script     string
}

type blockedAccessGate struct{}

func (blockedAccessGate) Acquire(context.Context) (accessLease, error) {
	return nil, context.DeadlineExceeded
}

type accessLeaseRecorder struct {
	armErr       error
	armCalls     int
	releaseCalls int
	uncertain    bool
	targetPID    int
}

func (lease *accessLeaseRecorder) TargetPID() int {
	return lease.targetPID
}

func (lease *accessLeaseRecorder) ArmUncertainState() error {
	lease.armCalls++
	return lease.armErr
}

func (lease *accessLeaseRecorder) Release(uncertain bool) error {
	lease.releaseCalls++
	lease.uncertain = uncertain
	return nil
}

type accessGateStub struct {
	lease accessLease
}

func (gate accessGateStub) Acquire(context.Context) (accessLease, error) {
	return gate.lease, nil
}

type cancelingSuccessRunner struct {
	cancel context.CancelFunc
}

func (runner cancelingSuccessRunner) Run(context.Context, string, string) ([]byte, bool, error) {
	runner.cancel()
	return []byte(`{"ok":true,"error":null,"accounts":[]}`), true, nil
}

type cancelingBridgeErrorRunner struct {
	cancel context.CancelFunc
}

func (runner cancelingBridgeErrorRunner) Run(context.Context, string, string) ([]byte, bool, error) {
	runner.cancel()
	return []byte(`{"ok":false,"error":{"code":"compose_busy","message":"busy"}}`), true, nil
}

func (runner *runnerStub) Run(_ context.Context, script string, request string) ([]byte, bool, error) {
	runner.script = script
	runner.request = request
	return []byte(runner.response), !runner.notStarted, runner.err
}

func TestClientBindsBridgeRequestToGateProcess(t *testing.T) {
	runner := &runnerStub{response: `{"ok":true,"error":null,"accounts":[]}`}
	client := &Client{
		runner: runner,
		gate:   accessGateStub{lease: &accessLeaseRecorder{targetPID: 42}},
	}
	if _, err := client.ListAccounts(context.Background()); err != nil {
		t.Fatalf("ListAccounts() error = %v", err)
	}
	var request bridgeRequest
	if err := json.Unmarshal([]byte(runner.request), &request); err != nil {
		t.Fatalf("decode bridge request: %v", err)
	}
	if request.MailPID != 42 {
		t.Fatalf("bridge mail PID = %d, want 42", request.MailPID)
	}
}

func TestClientMapsMessagePageAndCursor(t *testing.T) {
	mailboxRef, err := encodeMailboxReference("account-id", []string{"Inbox"})
	if err != nil {
		t.Fatalf("encodeMailboxReference() error = %v", err)
	}
	nextOffset := 1
	nextPreviousID := "42"
	response := bridgeResponse{
		OK: true,
		Messages: []bridgeMessage{{
			AccountID: "account-id", MailboxPath: []string{"Inbox"},
			LibraryID: "42", MessageID: "message-id", Subject: "Subject",
		}},
		NextOffset: &nextOffset, NextPreviousID: &nextPreviousID,
	}
	payload := mustBridgeJSON(t, response)
	runner := &runnerStub{response: payload}
	client := &Client{runner: runner}

	page, err := client.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: mailboxRef, Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListMessages() error = %v", err)
	}
	if len(page.Messages) != 1 || !strings.HasPrefix(page.Messages[0].Ref, "msg_") {
		t.Fatalf("page = %+v", page)
	}
	if !strings.HasPrefix(page.NextCursor, "cur_") {
		t.Fatalf("next cursor = %q", page.NextCursor)
	}
	assertListCursorRequest(t, client, runner, mailboxRef, page.NextCursor)
}

func assertListCursorRequest(t *testing.T, client *Client, runner *runnerStub, mailboxRef string, cursor string) {
	t.Helper()
	runner.response = `{"ok":true,"error":null,"messages":[]}`
	_, err := client.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: mailboxRef, Cursor: cursor, Limit: 1,
	})
	if err != nil {
		t.Fatalf("ListMessages() with cursor error = %v", err)
	}
	if !strings.Contains(runner.request, `"offset":1`) || !strings.Contains(runner.request, `"expected_previous_id":"42"`) {
		t.Fatalf("bridge request = %q", runner.request)
	}
}

func TestClientRejectsIncompleteBridgeCursor(t *testing.T) {
	mailboxRef, err := encodeMailboxReference("account-id", []string{"Inbox"})
	if err != nil {
		t.Fatalf("encodeMailboxReference() error = %v", err)
	}
	nextOffset := 1
	client := &Client{runner: &runnerStub{response: mustBridgeJSON(t, bridgeResponse{
		OK: true, NextOffset: &nextOffset,
	})}}

	_, err = client.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: mailboxRef, Limit: 1,
	})
	if err == nil {
		t.Fatal("ListMessages() error = nil, want incomplete cursor error")
	}
}

func TestClientReturnsTypedBridgeError(t *testing.T) {
	client := &Client{runner: &runnerStub{response: `{"ok":false,"error":{"code":"not_found","message":"message not found"}}`}}
	_, err := client.ListAccounts(context.Background())
	if err == nil {
		t.Fatal("ListAccounts() error = nil")
	}
	var operationError *OperationError
	if !errors.As(err, &operationError) {
		t.Fatalf("error type = %T, want *OperationError", err)
	}
	if operationError.ErrorCode() != "not_found" {
		t.Fatalf("error code = %q", operationError.ErrorCode())
	}
}

func TestClientDoesNotInvokeBridgeWhenAccessGateIsBusy(t *testing.T) {
	runner := &runnerStub{response: `{"ok":true,"error":null}`}
	client := &Client{runner: runner, gate: blockedAccessGate{}}
	_, err := client.ListAccounts(context.Background())
	var operationError *OperationError
	if !errors.As(err, &operationError) || operationError.ErrorCode() != "mail_busy" {
		t.Fatalf("ListAccounts() error = %v, want mail_busy", err)
	}
	if runner.request != "" {
		t.Fatalf("bridge unexpectedly invoked with %q", runner.request)
	}
}

func TestClientDoesNotRunScriptWhenMailIsStopped(t *testing.T) {
	runner := &runnerStub{response: `{"ok":true,"accounts":[]}`}
	client := &Client{
		runner: runner,
		gate: &fileAccessGate{
			path: testAccessGatePath(t),
			mailPID: func(context.Context) (int, error) {
				return 0, nil
			},
		},
	}
	_, err := client.ListAccounts(context.Background())
	var operationError *OperationError
	if !errors.As(err, &operationError) || operationError.Code != "mail_not_running" ||
		!strings.Contains(operationError.Message, "Sending mail and `mailcli messages new` work without Mail.app; ask the user before opening it") {
		t.Fatalf("ListAccounts() error = %v", err)
	}
	if runner.request != "" {
		t.Fatalf("bridge unexpectedly invoked with %q", runner.request)
	}
}

func TestClientRepairsStoppedMailGateWithoutDispatching(t *testing.T) {
	path := testAccessGatePath(t)
	if err := os.WriteFile(path, []byte(`{"mail_pid":`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	runner := &runnerStub{response: `{"ok":true,"error":null,"accounts":[]}`}
	client := &Client{
		runner: runner,
		gate: &fileAccessGate{
			path: path, mailPID: func(context.Context) (int, error) { return 0, nil },
		},
	}
	_, err = client.ListAccounts(context.Background())
	var operationError *OperationError
	if !errors.As(err, &operationError) || operationError.Code != "mail_not_running" {
		t.Fatalf("ListAccounts() error = %v, want mail_not_running", err)
	}
	if runner.request != "" {
		t.Fatalf("bridge unexpectedly invoked with %q", runner.request)
	}
	payload, err := os.ReadFile(path)
	if err != nil || len(payload) != 0 {
		t.Fatalf("repaired gate contents = %q, error = %v", payload, err)
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("repair replaced the gate inode: before=%v after=%v error=%v", before, after, err)
	}
}

func TestClientDoesNotMarkSuccessfulCallUncertainAfterConcurrentCancel(t *testing.T) {
	lease := &accessLeaseRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{
		runner: cancelingSuccessRunner{cancel: cancel},
		gate:   accessGateStub{lease: lease},
	}

	accounts, err := client.ListAccounts(ctx)
	if err != nil || accounts == nil || lease.uncertain {
		t.Fatalf("ListAccounts() = %+v, error = %v, lease uncertain = %t", accounts, err, lease.uncertain)
	}
}

func TestClientDoesNotMarkCompletedBridgeErrorUncertainAfterConcurrentCancel(t *testing.T) {
	lease := &accessLeaseRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{
		runner: cancelingBridgeErrorRunner{cancel: cancel},
		gate:   accessGateStub{lease: lease},
	}

	_, err := client.ListAccounts(ctx)
	var operationError *OperationError
	if !errors.As(err, &operationError) || operationError.Code != "compose_busy" || lease.uncertain {
		t.Fatalf("ListAccounts() error = %v, lease uncertain = %t", err, lease.uncertain)
	}
}

func TestOperationCanLeaveUncertainMailState(t *testing.T) {
	tests := []struct {
		name      string
		operation string
		want      bool
	}{
		{name: "sync", operation: mailSyncOperation, want: true},
		{name: "accounts list", operation: "accounts.list", want: false},
		{name: "messages list", operation: "messages.list", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := operationCanLeaveUncertainMailState(test.operation); got != test.want {
				t.Fatalf("operationCanLeaveUncertainMailState(%q) = %t, want %t", test.operation, got, test.want)
			}
		})
	}
}

func TestClientMarksIncompleteSyncUncertain(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{err: errors.New("bridge interrupted")},
		gate:   accessGateStub{lease: lease},
	}

	if err := client.Sync(context.Background(), ""); err == nil {
		t.Fatal("Sync() error = nil, want interrupted bridge error")
	}
	if !lease.uncertain || lease.armCalls == 0 {
		t.Fatalf("Sync() lease uncertain = %t, arm calls = %d, want uncertain state", lease.uncertain, lease.armCalls)
	}
}

func TestClientDoesNotMarkCompletedSyncUncertain(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{response: `{"ok":true,"error":null}`},
		gate:   accessGateStub{lease: lease},
	}

	if err := client.Sync(context.Background(), ""); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if lease.uncertain {
		t.Fatal("completed Sync() marked Mail state uncertain")
	}
}

func TestClientDoesNotMarkAutomationDenialUncertain(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{response: `{"ok":false,"dispatched":true,"recovery_required":false,` +
			`"error":{"code":"mail_automation_denied","message":"Automation access to Mail is denied"}}`},
		gate: accessGateStub{lease: lease},
	}

	err := client.Sync(context.Background(), "")
	var failure *OperationError
	if !errors.As(err, &failure) || failure.Code != "mail_automation_denied" {
		t.Fatalf("Sync() error = %v, want mail_automation_denied", err)
	}
	if lease.uncertain {
		t.Fatal("an automation denial inside the dispatch marked Mail state uncertain")
	}
}

func TestClientLatchesBridgeRequestedRecovery(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{response: `{"ok":false,"recovery_required":true,"error":{"code":"compose_cleanup_failed","message":"retained"}}`},
		gate:   accessGateStub{lease: lease},
	}
	_, err := client.ListAccounts(context.Background())
	var operationError *OperationError
	if !errors.As(err, &operationError) || operationError.Code != "compose_cleanup_failed" || !lease.uncertain {
		t.Fatalf("ListAccounts() error = %v, lease uncertain = %t", err, lease.uncertain)
	}
}

func TestClientTreatsPrivateBridgeCleanupFailureAsCompleted(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{
			response: `{"ok":true,"error":null,"accounts":[]}`,
			err:      &OperationError{Code: "bridge_cleanup_failed", Message: "private request remained"},
		},
		gate: accessGateStub{lease: lease},
	}

	_, err := client.ListAccounts(context.Background())
	if errorWithCode(err, "bridge_cleanup_failed") == nil || lease.uncertain {
		t.Fatalf("ListAccounts() error = %v, lease uncertain = %t", err, lease.uncertain)
	}
}

func TestClientDoesNotLatchIncompleteReadCompletion(t *testing.T) {
	tests := []struct {
		name     string
		response string
		err      error
	}{
		{name: "runner transport failed", err: errors.New("transport failed")},
		{name: "bridge response was truncated", response: `{"ok":true`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lease := &accessLeaseRecorder{}
			client := &Client{
				runner: &runnerStub{response: test.response, err: test.err},
				gate:   accessGateStub{lease: lease},
			}
			if _, err := client.ListAccounts(context.Background()); err == nil {
				t.Fatal("ListAccounts() error = nil")
			}
			if lease.uncertain {
				t.Fatal("incomplete read-only bridge completion latched Mail recovery")
			}
		})
	}
}

func TestClientDoesNotMarkPreStartRunnerFailureUncertain(t *testing.T) {
	lease := &accessLeaseRecorder{}
	client := &Client{
		runner: &runnerStub{err: errors.New("process did not start"), notStarted: true},
		gate:   accessGateStub{lease: lease},
	}
	if _, err := client.ListAccounts(context.Background()); err == nil {
		t.Fatal("ListAccounts() error = nil")
	}
	if lease.uncertain {
		t.Fatal("pre-start runner failure marked Mail state uncertain")
	}
}

func TestProbeReportsTypedBusyGate(t *testing.T) {
	report := Probe(context.Background(), true, blockedAccessGate{})
	check := report.Checks[len(report.Checks)-1]
	if check.Status != "fail" || check.Code != "mail_busy" {
		t.Fatalf("mail automation check = %+v", check)
	}
}

func TestProbeTargetsTheGatedMailProcess(t *testing.T) {
	runner := &runnerStub{response: "16.0"}
	check := probeAutomationWithRunner(
		context.Background(),
		accessGateStub{lease: &accessLeaseRecorder{targetPID: 77}},
		runner,
	)
	if check.Status != "pass" || !strings.Contains(runner.script, "const processID = 77") ||
		!strings.Contains(runner.script, "Application(processID)") ||
		!strings.Contains(runner.script, `bundleIdentifier !== "com.apple.mail"`) ||
		strings.Contains(runner.script, `Application("Mail")`) {
		t.Fatalf("probe check = %+v, script = %q", check, runner.script)
	}
}

func TestProbeMapsAutomationFailureTable(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		response   string
		wantCode   string
		wantDetail string
	}{
		{
			name: "tcc denied", err: errors.New("osascript exited"),
			response: "Not authorized to send Apple events to Mail. (-1743)",
			wantCode: "mail_automation_denied", wantDetail: "System Settings > Privacy & Security > Automation",
		},
		{name: "timeout", err: context.DeadlineExceeded, wantCode: "mail_automation_timeout", wantDetail: "retry after Mail.app becomes responsive"},
		{name: "other", err: errors.New("transport"), wantCode: "mail_automation_failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lease := &accessLeaseRecorder{}
			check := probeAutomationWithRunner(
				context.Background(), accessGateStub{lease: lease},
				&runnerStub{err: test.err, response: test.response},
			)
			if check.Status != "fail" || check.Code != test.wantCode ||
				!strings.Contains(check.Detail, test.wantDetail) {
				t.Fatalf("check = %+v", check)
			}
			if lease.uncertain {
				t.Fatalf("lease uncertain = %t", lease.uncertain)
			}
		})
	}
}

func TestClientRejectsCursorForDifferentMailbox(t *testing.T) {
	firstMailbox, err := encodeMailboxReference("account-id", []string{"Inbox"})
	if err != nil {
		t.Fatalf("encodeMailboxReference() error = %v", err)
	}
	secondMailbox, err := encodeMailboxReference("account-id", []string{"Archive"})
	if err != nil {
		t.Fatalf("encodeMailboxReference() error = %v", err)
	}
	cursor, err := encodeListCursor(listCursor{MailboxRef: firstMailbox, Offset: 1, PreviousID: "42"})
	if err != nil {
		t.Fatalf("encodeListCursor() error = %v", err)
	}
	client := &Client{runner: &runnerStub{response: `{"ok":true,"error":null,"messages":[]}`}}

	_, err = client.ListMessages(context.Background(), mail.ListMessagesRequest{
		MailboxRef: secondMailbox, Cursor: cursor, Limit: 1,
	})
	if err == nil {
		t.Fatal("ListMessages() error = nil, want cursor scope error")
	}
}

type cancelingOutputRunner struct {
	cancel context.CancelFunc
	output string
}

func (runner cancelingOutputRunner) Run(context.Context, string, string) ([]byte, bool, error) {
	runner.cancel()
	return []byte(runner.output), true, nil
}

// A sync the bridge stopped before its Apple Event dispatch carries the
// caller's context cause and leaves Mail access clean; a failure after the
// dispatch leaves the effect unknown and arms recovery.
func TestClientSyncSeparatesCancellationBeforeAndAfterDispatch(t *testing.T) {
	const stopped = `{"ok":false,"dispatched":false,"error":{"code":"operation_cancelled","message":"Mail.app operation was cancelled before mutation"}}`
	tests := []struct {
		name          string
		output        string
		deadline      bool
		wantCause     error
		wantCode      string
		wantUncertain bool
	}{
		{name: "cancel before dispatch", output: stopped, wantCause: context.Canceled},
		{name: "deadline before dispatch", output: stopped, deadline: true, wantCause: context.DeadlineExceeded},
		{name: "failure after dispatch", wantCode: "mail_error", wantUncertain: true,
			output: `{"ok":false,"dispatched":true,"error":{"code":"mail_error","message":"Mail.app Apple Events operation failed"}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lease := &accessLeaseRecorder{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var runner scriptRunner = cancelingOutputRunner{cancel: cancel, output: test.output}
			if test.deadline {
				expired, stop := context.WithDeadline(context.Background(), time.Now())
				defer stop()
				ctx, runner = expired, &runnerStub{response: test.output}
			}
			client := &Client{runner: runner, gate: accessGateStub{lease: lease}}
			err := client.Sync(ctx, "")
			var operationError *OperationError
			coded := errors.As(err, &operationError)
			if test.wantCause != nil && (!errors.Is(err, test.wantCause) || coded) {
				t.Fatalf("Sync() error = %v, want only the context cause %v", err, test.wantCause)
			}
			if test.wantCode != "" && (!coded || operationError.Code != test.wantCode) {
				t.Fatalf("Sync() error = %v, want %s", err, test.wantCode)
			}
			if lease.releaseCalls != 1 || lease.uncertain != test.wantUncertain {
				t.Fatalf("lease released %d times, uncertain = %t; want once, %t", lease.releaseCalls, lease.uncertain, test.wantUncertain)
			}
		})
	}
}
