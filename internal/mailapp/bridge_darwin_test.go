package mailapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// startArmedDeadline is a context whose deadline is armed only after the child
// process has started, so slow process creation under load cannot expire it
// before Start and turn the started precondition false.
type startArmedDeadline struct {
	context.Context
	done   chan struct{}
	expire sync.Once
}

func newStartArmedDeadline() *startArmedDeadline {
	return &startArmedDeadline{Context: context.Background(), done: make(chan struct{})}
}

func (c *startArmedDeadline) Done() <-chan struct{} { return c.done }

func (c *startArmedDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *startArmedDeadline) arm(after time.Duration) {
	time.AfterFunc(after, func() { c.expire.Do(func() { close(c.done) }) })
}

func TestOSAScriptRunnerPreservesDeadlineAndReapsProcess(t *testing.T) {
	processID := 0
	ctx := newStartArmedDeadline()
	_, started, err := (osaScriptRunner{
		started: func(pid int) {
			processID = pid
			ctx.arm(20 * time.Millisecond)
		},
		cancellationGrace: 20 * time.Millisecond,
	}).Run(
		ctx,
		`function run(_) { delay(10); return "unreachable"; }`,
		`{}`,
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("osaScriptRunner.Run() error = %v, want deadline exceeded", err)
	}
	if !started {
		t.Fatal("osaScriptRunner.Run() started = false, want true")
	}
	if processID <= 0 {
		t.Fatal("osaScriptRunner.Run() did not report the started process")
	}
	if err := syscall.Kill(processID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("timed-out osascript PID %d still exists: %v", processID, err)
	}
	if err := syscall.Kill(-processID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("timed-out osascript process group %d still exists: %v", processID, err)
	}
}

func TestOSAScriptRunnerReapsSuccessfulProcess(t *testing.T) {
	processID := 0
	output, started, err := (osaScriptRunner{started: func(pid int) { processID = pid }}).Run(
		context.Background(), `function run(_) { return "complete"; }`, `{}`,
	)
	if err != nil || strings.TrimSpace(string(output)) != "complete" {
		t.Fatalf("osaScriptRunner.Run() output = %q, error = %v", output, err)
	}
	if !started {
		t.Fatal("osaScriptRunner.Run() started = false, want true")
	}
	if processID <= 0 {
		t.Fatal("osaScriptRunner.Run() did not report the started process")
	}
	if err := syscall.Kill(processID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("successful osascript PID %d still exists: %v", processID, err)
	}
	if err := syscall.Kill(-processID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("successful osascript process group %d still exists: %v", processID, err)
	}
}

func TestProductionBridgeReadsPrivateRequestFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, started, err := (osaScriptRunner{}).Run(ctx, bridgeScript, `{"mail_pid":0}`)
	if err != nil || !started {
		t.Fatalf("osaScriptRunner.Run() output = %q, started = %t, error = %v", output, started, err)
	}
	var response bridgeResponse
	if err := json.Unmarshal(output, &response); err != nil {
		t.Fatalf("json.Unmarshal() error = %v, output = %q", err, output)
	}
	if response.OK || response.Error == nil || response.Error.Code != "mail_not_running" {
		t.Fatalf("bridge response = %+v", response)
	}
}

func TestOSAScriptRunnerTransportsRequestBeyondARGMAX(t *testing.T) {
	request := strings.Repeat("x", 2*1024*1024)
	testScript := `
function run(argv) {
    ObjC.import("Foundation");
    const data = $.NSData.dataWithContentsOfFile(argv[0]);
    return String(data.length);
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, started, err := (osaScriptRunner{}).Run(ctx, testScript, request)
	if err != nil || !started || strings.TrimSpace(string(output)) != "2097152" {
		t.Fatalf("osaScriptRunner.Run() output = %q, started = %t, error = %v", output, started, err)
	}
}

func TestOSAScriptRunnerAllowsCooperativeCancellationCleanup(t *testing.T) {
	// The script signals that it runs before the test cancels, so the check
	// reaches cooperative cleanup regardless of process start latency.
	startedPath := filepath.Join(t.TempDir(), "started")
	testScript := fmt.Sprintf(`
function run(argv) {
    ObjC.import("Foundation");
    $.NSFileManager.defaultManager.createFileAtPathContentsAttributes(%q, $(), $());
    while (!$.NSFileManager.defaultManager.fileExistsAtPath(argv[1])) {
        $.NSThread.sleepForTimeInterval(0.01);
    }
    return "cancelled-cleanly";
}`, startedPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type runResult struct {
		output  []byte
		started bool
		err     error
	}
	done := make(chan runResult, 1)
	go func() {
		output, started, err := (osaScriptRunner{cancellationGrace: time.Second}).Run(ctx, testScript, `{}`)
		done <- runResult{output: output, started: started, err: err}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(startedPath); err == nil {
			break
		}
		select {
		case result := <-done:
			t.Fatalf("script ended before signalling its start: output = %q, error = %v", result.output, result.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("script did not signal its start within 30 seconds")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	result := <-done
	if result.err != nil || !result.started || strings.TrimSpace(string(result.output)) != "cancelled-cleanly" {
		t.Fatalf("osaScriptRunner.Run() output = %q, started = %t, error = %v", result.output, result.started, result.err)
	}
}

func TestBridgeMapsAutomationDenial(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    const error = new Error("Not authorized to send Apple events. (-1743)");
    error.number = -1743;
    return JSON.stringify(bridgeFailure(error));
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	if !strings.Contains(string(output), `"code":"mail_automation_denied"`) ||
		!strings.Contains(string(output), `System Settings > Privacy & Security > Automation`) {
		t.Fatalf("automation failure = %q", output)
	}
}

func TestBridgeReportsAutomationDenialInsideDispatchAsNotDispatched(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    bridgeCancellationPath = "/nonexistent/mailcli-cancel-marker";
    const mail = {
        checkForNewMail: () => {
            const error = new Error("Not authorized to send Apple events to Mail. (-1743)");
            error.number = -1743;
            throw error;
        }
    };
    bridgeDispatched = false;
    try {
        dispatch(mail, {operation: "mail.sync"});
        return JSON.stringify({ok: true});
    } catch (error) {
        return JSON.stringify(bridgeFailure(error));
    }
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	var response bridgeResponse
	if err := json.Unmarshal(output, &response); err != nil {
		t.Fatalf("decode %q: %v", output, err)
	}
	if response.OK || response.Dispatched || response.RecoveryRequired ||
		response.Error == nil || response.Error.Code != "mail_automation_denied" {
		t.Fatalf("automation denial inside dispatch = %+v; want mail_automation_denied without dispatch", response)
	}
}

func TestBridgeRejectsNonMailProcessIdentity(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    ObjC.import("Foundation");
    const processID = Number($.NSProcessInfo.processInfo.processIdentifier);
    try {
        verifyMailProcess(processID);
        return JSON.stringify({code: "none"});
    } catch (error) {
        return JSON.stringify({code: error.bridgeCode});
    }
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	if strings.TrimSpace(string(output)) != `{"code":"mail_process_changed"}` {
		t.Fatalf("process identity result = %q", output)
	}
}

func TestBridgeCursorValidationDoesConstantWork(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    let reads = 0;
    const messages = [
        {id: () => { reads += 1; return 10; }},
        {id: () => { reads += 1; return 20; }},
        {id: () => { reads += 1; return 30; }}
    ];
    const start = pageStart(messages, 2, "20");
    return JSON.stringify({start: start, reads: reads});
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	if strings.TrimSpace(string(output)) != `{"start":2,"reads":1}` {
		t.Fatalf("output = %q", output)
	}
}

func TestBridgeCachesAccountAndMailboxResolutionPerRequest(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    let accountReads = 0;
    let rootMailboxReads = 0;
    let childMailboxReads = 0;
    const inbox = {
        name: () => "Inbox",
        mailboxes: () => { childMailboxReads += 1; return []; }
    };
    const account = {
        enabled: () => true,
        id: () => "account-id",
        name: () => "Primary",
        mailboxes: () => { rootMailboxReads += 1; return [inbox]; }
    };
    const mail = {accounts: () => { accountReads += 1; return [account]; }};
    const resolution = createResolutionContext();
    const firstAccount = resolveAccount(mail, "account-id", resolution);
    const secondAccount = resolveAccount(mail, "account-id", resolution);
    resolveMailbox(firstAccount, ["Inbox"], resolution);
    resolveMailbox(secondAccount, ["Inbox"], resolution);
    return JSON.stringify({
        account_reads: accountReads,
        root_mailbox_reads: rootMailboxReads,
        child_mailbox_reads: childMailboxReads
    });
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	if strings.TrimSpace(string(output)) != `{"account_reads":1,"root_mailbox_reads":1,"child_mailbox_reads":0}` {
		t.Fatalf("resolution reads = %q", output)
	}
}

func TestBridgeRejectsOversizedMessagePageBeforeMailAccess(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    let accountReads = 0;
    const mail = {accounts: () => { accountReads += 1; return []; }};
    try {
        listMessages(mail, {limit: 26}, createResolutionContext());
        return JSON.stringify({code: "none", account_reads: accountReads});
    } catch (error) {
        return JSON.stringify({code: error.bridgeCode, account_reads: accountReads});
    }
}`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	if strings.TrimSpace(string(output)) != `{"code":"invalid_request","account_reads":0}` {
		t.Fatalf("oversized page result = %q", output)
	}
}

func TestProductionBridgeContainsNoWhoseFilter(t *testing.T) {
	if strings.Contains(bridgeScript, ".whose(") {
		t.Fatal("bridge contains an unbounded whose filter")
	}
}

func TestProductionBridgeContainsNoMailboxWideMessageRead(t *testing.T) {
	if strings.Contains(bridgeScript, "mailbox.messages()") {
		t.Fatal("bridge contains a mailbox-wide message read")
	}
}

func TestProductionBridgeContainsNoUIOrPollingControl(t *testing.T) {
	forbidden := []string{"delay(", ".activate(", ".launch(", ".quit(", "System Events"}
	for _, fragment := range forbidden {
		if strings.Contains(bridgeScript, fragment) {
			t.Fatalf("bridge contains forbidden UI or polling control %q", fragment)
		}
	}
}

func TestProductionBridgeTargetsOnlyTheGatedMailProcess(t *testing.T) {
	if strings.Contains(bridgeScript, `Application("Mail")`) ||
		!strings.Contains(bridgeScript, "Application(request.mail_pid)") ||
		!strings.Contains(bridgeScript, "Number.isInteger(request.mail_pid)") {
		t.Fatal("bridge is not bound exclusively to the access-gate Mail PID")
	}
}
