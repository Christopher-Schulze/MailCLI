package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

func TestMutationCommandsJSONTable(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		command string
	}{
		{name: "mark", args: []string{"messages", "mark", "--ref", "msg_ref", "--read", "true", "--json"}, command: "messages.mark"},
		{name: "move", args: []string{"messages", "move", "--ref", "msg_ref", "--mailbox", "mbx_ref", "--json"}, command: "messages.move"},
		{name: "copy", args: []string{"messages", "copy", "--ref", "msg_ref", "--mailbox", "mbx_ref", "--json"}, command: "messages.copy"},
		{name: "delete", args: []string{"messages", "delete", "--ref", "msg_ref", "--confirm", "--json"}, command: "messages.delete"},
		{name: "sync", args: []string{"sync", "--json"}, command: "sync"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			code := Run(context.Background(), newTestService(), test.args, &stdout, &stderr)
			if linuxMirrorAvailable && test.command == "sync" {
				var response envelope
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || stderr.Len() != 0 ||
					response.OK || response.Command != "sync" || response.Error == nil ||
					response.Error.Code != "linux_mail_store_unavailable" || response.Data.SyncResult != nil {
					t.Fatalf("sync without a native mirror: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
				}
				return
			}
			if code != 0 || !strings.Contains(stdout.String(), `"command":"`+test.command+`"`) {
				t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestMessageStateSeparatesServerAndLocalFlags(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), newTestService(),
		[]string{"messages", "state", "--ref", "msg_ref", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	output := stdout.String()
	if !strings.Contains(output, `"command":"messages.state"`) || !strings.Contains(output, `"server_flags":["\\Seen"]`) ||
		!strings.Contains(output, `"local_index_flags":{"read":true`) || !strings.Contains(output, `"flags_agree":true`) {
		t.Fatalf("state output lacks separated flag projections: %q", output)
	}
}

func TestMessageStateHumanOutput(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), newTestService(),
		[]string{"messages", "state", "--ref", "msg_ref"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "server=observed") || !strings.Contains(stdout.String(), "local\tread=true") {
		t.Fatalf("human state output = %q", stdout.String())
	}
}

func TestMessageDeleteReturnsServerTruth(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), newTestService(),
		[]string{"messages", "delete", "--ref", "msg_ref", "--confirm", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `"server_truth":{"command":"DELETE"`) {
		t.Fatalf("delete output lacks server truth: %q", stdout.String())
	}
}

func TestMutationMarkMoveCarryServerTruth(t *testing.T) {
	for _, args := range [][]string{
		{"messages", "mark", "--ref", "msg_ref", "--read", "true", "--json"},
		{"messages", "move", "--ref", "msg_ref", "--mailbox", "mbx_ref", "--json"},
	} {
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		code := Run(context.Background(), newTestService(), args, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("Run(%v) code = %d, stderr = %q", args, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"server_truth":{"command":"STORE"`) &&
			!strings.Contains(stdout.String(), `"server_truth":{"command":"MOVE"`) {
			t.Fatalf("output for %v lacks server truth: %q", args, stdout.String())
		}
	}
}

func TestMutationHumanOutputIncludesDuplicateEvidence(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), mail.NewService(duplicateEvidenceGateway{}),
		[]string{"messages", "mark", "--ref", "msg_ref", "--read", "true"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if got := stdout.String(); got != "msg_ref\tread=false\tflagged=false\tjunk=false\tduplicate_matches=2\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestMessageDeleteRequiresConfirmation(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(
		context.Background(), newTestService(),
		[]string{"messages", "delete", "--ref", "msg_ref", "--json"}, &stdout, &stderr,
	)
	if code != 1 || !strings.Contains(stdout.String(), `"code":"confirmation_required"`) {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}
