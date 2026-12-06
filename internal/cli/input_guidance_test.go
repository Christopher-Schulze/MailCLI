package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"testing"

	"mailcli/internal/mail"
)

func runEnvelope(t *testing.T, args ...string) (int, string, envelope) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), newTestService(), args, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("%v: decode %q: %v (stderr %q)", args, stdout.String(), err, stderr.String())
	}
	return code, stdout.String(), response
}

func TestDottedCommandRunsLikeItsWords(t *testing.T) {
	dottedCode, dotted, _ := runEnvelope(t, "messages.get", "--ref", "msg_ref", "--json")
	spacedCode, spaced, response := runEnvelope(t, "messages", "get", "--ref", "msg_ref", "--json")
	if dottedCode != spacedCode || dotted != spaced || !response.OK {
		t.Fatalf("dotted exit %d %s\nspaced exit %d %s", dottedCode, dotted, spacedCode, spaced)
	}
	resolved, jsonOutput, err := ResolveOutputMode([]string{"--json", "messages.raw", "--ref", "a.b"}, io.Discard, "")
	if err != nil || !jsonOutput || !slices.Equal(resolved[:4], []string{"messages", "raw", "--json", "--ref"}) || resolved[4] != "a.b" {
		t.Fatalf("ResolveOutputMode = %q, json %v, error %v", resolved, jsonOutput, err)
	}
	for _, unchanged := range [][]string{{"version"}, {"bogus.cmd"}, {"messages", "get", "--ref", "a.b"}} {
		if got := expandDottedCommand(unchanged); !slices.Equal(got, unchanged) {
			t.Fatalf("expandDottedCommand(%q) = %q", unchanged, got)
		}
	}
}

func TestUnknownNamesReturnChoices(t *testing.T) {
	for _, test := range []struct {
		args   []string
		code   string
		exit   int
		choice string
	}{
		{args: []string{"messages.bogus", "--json"}, code: "unknown_command", exit: 2, choice: "get"},
		{args: []string{"bogus.cmd", "--json"}, code: "unknown_command", exit: 2, choice: "messages"},
		{args: []string{"capabilities", "--for", "messages.bogus", "--json"}, code: "invalid_argument", exit: 2, choice: "messages.get"},
		{args: []string{"capabilities", "--for", "bogus.cmd", "--json"}, code: "invalid_argument", exit: 2, choice: "messages.*"},
	} {
		code, output, response := runEnvelope(t, test.args...)
		if code != test.exit || response.Error == nil || response.Error.Code != test.code ||
			response.Error.Data == nil || !slices.Contains(response.Error.Data.Choices, test.choice) {
			t.Fatalf("%q: exit %d, output %s; want %s with choice %q", test.args, code, output, test.code, test.choice)
		}
	}
}

func TestStaleInputNamesTheFreshListing(t *testing.T) {
	for _, test := range []struct {
		command, code, wantCommand string
	}{
		{command: "messages.list", code: "invalid_cursor", wantCommand: "messages.list"},
		{command: "messages.search", code: "search_cursor_stale", wantCommand: "messages.search"},
		{command: "drafts.inspect", code: "stale_reference", wantCommand: "drafts.list"},
		{command: "messages.get", code: "stale_reference"},
	} {
		failure := newErrorData(test.command, responseData{}, &mail.OperationError{Code: test.code, Message: "stale input"})
		next := envelopeNextAction(envelope{SchemaVersion: schemaVersion, Command: test.command, Error: failure})
		assertNextContract(t, next)
		if next.Do != "fix_input" || next.Command != test.wantCommand {
			t.Fatalf("%s/%s: next = %+v, want fix_input with command %q", test.command, test.code, next, test.wantCommand)
		}
	}
}
