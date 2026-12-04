package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

func runSelectedOutputMode(t *testing.T, service *mail.Service, args []string) (int, envelope) {
	t.Helper()
	normalized, jsonOutput, err := ResolveOutputMode(args, &bytes.Buffer{}, "")
	if err != nil || !jsonOutput {
		t.Fatalf("mode=%t error=%v", jsonOutput, err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, normalized, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || stderr.Len() != 0 {
		t.Fatalf("code=%d stdout=%q stderr=%q decode=%v", code, &stdout, &stderr, err)
	}
	return code, response
}

func TestMissingFlagValueWritesNothing(t *testing.T) {
	for _, args := range [][]string{
		{"drafts", "create", "--to", "recipient@example.com", "--subject", "Subject", "--body"},
		{"drafts", "create", "--to", "recipient@example.com", "--subject"},
		{"messages", "reply", "--ref", "msg_x", "--body"},
		{"messages", "forward", "--ref", "msg_x", "--to", "recipient@example.com", "--body"},
		{"messages", "search", "--query"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := t.TempDir()
			code, response := runSelectedOutputMode(t, mail.NewServiceWithTransport(nil, root, mail.SendTransport{}), args)
			if code != 2 || response.OK || response.Error == nil || response.Error.Code != "invalid_argument" {
				t.Fatalf("code=%d response=%+v", code, response)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("draft directory changed: %v %v", entries, err)
			}
		})
	}
}

func TestMissingFlagValueKeepsExistingDraft(t *testing.T) {
	root := t.TempDir()
	service := mail.NewServiceWithTransport(nil, root, mail.SendTransport{})
	code, _ := runSelectedOutputMode(t, service, []string{"drafts", "create", "--to", "recipient@example.com", "--body", "Before"})
	draft := onlyPersistedOutputDraft(t, service, root)
	before, err := os.ReadFile(filepath.Join(root, draft.Ref+".json"))
	if code != 0 || err != nil {
		t.Fatalf("create code=%d error=%v", code, err)
	}
	code, response := runSelectedOutputMode(t, service, []string{
		"drafts", "update", "--ref", draft.Ref, "--expected-revision", draft.Revision, "--body",
	})
	after, err := os.ReadFile(filepath.Join(root, draft.Ref+".json"))
	if code != 2 || response.Error == nil || response.Error.Code != "invalid_argument" || err != nil || !bytes.Equal(before, after) {
		t.Fatalf("code=%d response=%+v changed=%t error=%v", code, response, !bytes.Equal(before, after), err)
	}
}

func TestExplicitFlagValueMayLookLikeOutputFlag(t *testing.T) {
	for _, value := range [][]string{{"--body", "--json"}, {"--body=--json"}} {
		root := t.TempDir()
		service := mail.NewServiceWithTransport(nil, root, mail.SendTransport{})
		args := append([]string{"drafts", "create", "--to", "recipient@example.com"}, value...)
		code, response := runSelectedOutputMode(t, service, args)
		if code != 0 || !response.OK {
			t.Fatalf("%q: code=%d response=%+v", value, code, response)
		}
		if body := onlyPersistedOutputDraft(t, service, root).Body; body != "--json" {
			t.Fatalf("%q: body=%q", value, body)
		}
	}
}

func TestResolveOutputMode(t *testing.T) {
	for _, test := range []struct {
		name, environment string
		args, want        []string
		jsonOutput, fails bool
	}{
		{"pipe default", "", []string{"version"}, []string{"version", "--json"}, true, false},
		{"environment human", "human", []string{"version"}, []string{"version"}, false, false},
		{"environment json", "json", []string{"version"}, []string{"version", "--json"}, true, false},
		{"explicit json wins", "human", []string{"--json", "version"}, []string{"version", "--json"}, true, false},
		{"explicit human wins", "json", []string{"version", "--human"}, []string{"version"}, false, false},
		{"repeat human", "", []string{"--human", "version", "--human"}, []string{"version"}, false, false},
		{"json false", "json", []string{"--json=false", "version"}, []string{"version"}, false, false},
		{"human false", "human", []string{"--human=false", "version"}, []string{"version", "--json"}, true, false},
		{"invalid boolean", "", []string{"version", "--json=invalid"}, nil, true, true},
		{"conflict", "", []string{"version", "--human", "--json"}, nil, true, true},
		{"reverse conflict", "human", []string{"--json", "version", "--human"}, nil, true, true},
		{"invalid environment", "xml", []string{"version"}, nil, true, true},
		{"invalid overridden environment", "xml", []string{"--human", "version"}, nil, false, true},
		{"subject value", "human", []string{"drafts", "create", "--subject", "--json"}, []string{"drafts", "create", "--subject", "--json"}, false, false},
		{"human value", "", []string{"drafts", "create", "--subject", "--human"}, []string{"drafts", "create", "--json", "--subject", "--human"}, true, false},
		{"delimiter value", "", []string{"drafts", "create", "--subject", "--"}, []string{"drafts", "create", "--json", "--subject", "--"}, true, false},
		{"equal value", "human", []string{"drafts", "create", "--subject=--json"}, []string{"drafts", "create", "--subject=--json"}, false, false},
		{"between nouns", "human", []string{"messages", "--json", "get", "--ref", "msg_x"}, []string{"messages", "get", "--json", "--ref", "msg_x"}, true, false},
		{"between nouns boolean", "human", []string{"messages", "--json=true", "get", "--ref", "msg_x"}, []string{"messages", "get", "--json", "--ref", "msg_x"}, true, false},
		{"missing value", "", []string{"drafts", "create", "--body"}, []string{"drafts", "create", "--json", "--body"}, true, false},
		{"environment json missing value", "json", []string{"drafts", "create", "--subject"}, []string{"drafts", "create", "--json", "--subject"}, true, false},
		{"human missing value", "json", []string{"drafts", "create", "--human", "--body"}, []string{"drafts", "create", "--body"}, false, false},
		{"operand delimiter", "", []string{"messages", "get", "--", "--human"}, []string{"messages", "get", "--json", "--", "--human"}, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := slices.Clone(test.args)
			args, jsonOutput, err := ResolveOutputMode(test.args, &bytes.Buffer{}, test.environment)
			if (err != nil) != test.fails || jsonOutput != test.jsonOutput {
				t.Fatalf("args=%q json=%t error=%v", args, jsonOutput, err)
			}
			if !test.fails && !slices.Equal(args, test.want) {
				t.Fatalf("args=%q, want %q", args, test.want)
			}
			if !test.fails {
				_, requested := NormalizeGlobalJSON(args)
				if requested != jsonOutput {
					t.Fatalf("dispatcher mode=%t, selected mode=%t", requested, jsonOutput)
				}
			}
			if !slices.Equal(test.args, original) {
				t.Fatal("input arguments changed")
			}
		})
	}
}

func TestResolveOutputModeTerminal(t *testing.T) {
	_, terminal := openEditorTestTerminal(t)
	for _, test := range []struct {
		environment string
		args        []string
		wantJSON    bool
	}{
		{"", []string{"version"}, false},
		{"json", []string{"version"}, true},
		{"human", []string{"version", "--json"}, true},
		{"json", []string{"version", "--human"}, false},
	} {
		args, jsonOutput, err := ResolveOutputMode(test.args, terminal, test.environment)
		if err != nil || jsonOutput != test.wantJSON {
			t.Fatalf("args=%q environment=%q json=%t error=%v", args, test.environment, jsonOutput, err)
		}
	}
}

func TestOutputModePreservesEveryPublishedFlagValue(t *testing.T) {
	for _, contract := range commandContracts {
		arity := commandGlobalJSONFlagArity(&contract)
		for name, takesValue := range arity {
			if !takesValue {
				continue
			}
			args := append(strings.Split(contract.ID, "."), "--"+name, "--human")
			normalized, jsonOutput, err := ResolveOutputMode(args, &bytes.Buffer{}, "human")
			if err != nil || jsonOutput || !slices.Equal(normalized, args) {
				t.Fatalf("%s --%s: args=%q json=%t error=%v", contract.ID, name, normalized, jsonOutput, err)
			}
		}
	}
}

func TestDefaultJSONErrorsMatchExplicitJSONForEveryPublishedCommand(t *testing.T) {
	for _, contract := range commandContracts {
		if !contract.published {
			continue
		}
		t.Run(contract.ID, func(t *testing.T) {
			args := append(strings.Split(contract.ID, "."), "--invalid-output-mode-probe")
			normalized, jsonOutput, err := ResolveOutputMode(args, &bytes.Buffer{}, "")
			if err != nil || !jsonOutput {
				t.Fatalf("mode=%t error=%v", jsonOutput, err)
			}
			var automatic, explicit, stderr bytes.Buffer
			code := Run(context.Background(), newTestService(), normalized, &automatic, &stderr)
			explicitCode := Run(context.Background(), newTestService(), append(args, "--json"), &explicit, &stderr)
			var response envelope
			if code == 0 || code != explicitCode || stderr.Len() != 0 || !bytes.Equal(automatic.Bytes(), explicit.Bytes()) {
				t.Fatalf("code=%d explicit=%d automatic=%q explicit=%q stderr=%q", code, explicitCode, &automatic, &explicit, &stderr)
			}
			if err := json.Unmarshal(automatic.Bytes(), &response); err != nil || response.OK || response.Error == nil || response.Command != contract.ID {
				t.Fatalf("response=%+v decode=%v", response, err)
			}
		})
	}
}
