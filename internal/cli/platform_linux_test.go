package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func linuxDiscoveryCommandIDs() []string {
	if linuxMirrorAvailable {
		return []string{"capabilities", "version", "update", "doctor", "batch", "accounts.list", "accounts.setup", "accounts.authorize", "accounts.remove",
			"mailboxes.list", "mailboxes.resolve", "messages.list", "messages.filter", "messages.search", "messages.get", "messages.raw", "messages.state", "messages.thread", "messages.new",
			"attachments.list", "attachments.save", "drafts.create", "drafts.list", "drafts.inspect", "drafts.preview", "drafts.edit", "drafts.update",
			"drafts.open", "drafts.adopt", "drafts.send", "send.setup", "drafts.reconcile", "drafts.discard", "drafts.prune", "messages.reply", "messages.forward",
			"messages.mark", "messages.move", "messages.copy", "messages.delete", "sync"}
	}
	return []string{"capabilities", "version", "accounts.list", "accounts.setup", "accounts.authorize", "accounts.remove",
		"drafts.create", "drafts.list", "drafts.inspect", "drafts.preview", "drafts.edit", "drafts.update", "send.setup", "drafts.discard", "drafts.prune"}
}

func TestLinuxDiscoveryContract(t *testing.T) {
	var stdout, stderr bytes.Buffer
	discover := func(args ...string) envelope {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		if code := Run(context.Background(), nil, append(args, "--json"), &stdout, &stderr); code != 0 {
			t.Fatalf("discovery %v exited %d: %s %s", args, code, stdout.String(), stderr.String())
		}
		var value envelope
		if err := json.Unmarshal(stdout.Bytes(), &value); err != nil || !value.OK {
			t.Fatalf("discovery %v did not return a success envelope: %s (%v)", args, stdout.String(), err)
		}
		return value
	}

	full := discover("capabilities").Data.Capabilities
	if full == nil {
		t.Fatal("missing capabilities")
	}
	ids := make([]string, 0, len(full.Commands))
	for _, command := range full.Commands {
		ids = append(ids, command.ID)
	}
	if !reflect.DeepEqual(ids, linuxDiscoveryCommandIDs()) {
		t.Fatalf("unexpected Linux commands %v", ids)
	}
	if full.Limits.Platform != "linux" || full.Limits.Architecture != runtime.GOARCH ||
		full.Limits.VisibleComposeHandoff || full.Limits.VisibleAttachmentHandoff {
		t.Fatalf("unexpected Linux limits %+v", full.Limits)
	}
	for _, id := range ids {
		scoped := discover("capabilities", "--for", id, "--schemas", "--outputs").Data.Capabilities
		if scoped == nil || scoped.Scope != id || len(scoped.Commands) != 1 || scoped.Commands[0].ID != id ||
			scoped.ContractSHA256 != full.ContractSHA256 {
			t.Fatalf("unexpected scoped capabilities for %s: %+v", id, scoped)
		}
		if linuxMirrorAvailable {
			command := scoped.Commands[0]
			switch id {
			case "messages.search", "messages.filter":
				if command.StoreDependency != "linux-mail-store" || len(command.Dependencies) != 0 ||
					!bytes.Contains(command.Schema, []byte(`"--offline"`)) {
					t.Fatalf("unexpected local search capability: %+v", command)
				}
			case "sync":
				if !bytes.Contains(command.Schema, []byte(`"--index-only"`)) || len(command.Dependencies) != 3 ||
					command.Dependencies[0].Condition != dependencyConditionIfSyncRemote ||
					command.Dependencies[1].Condition != dependencyConditionIfSyncRemote ||
					command.Dependencies[2].Condition != dependencyConditionIfOAuthOnline || command.Dependencies[2].Target != dependencyTargetOAuthProvider {
					t.Fatalf("index-only synchronization still declares remote access: %+v", command)
				}
			}
		}
	}
	if got := discover("version").Data.ContractSHA256; got == "" || got != full.ContractSHA256 {
		t.Fatalf("version digest %q differs from capabilities %q", got, full.ContractSHA256)
	}
	stdout.Reset()
	if code := Run(context.Background(), nil, []string{"help"}, &stdout, &stderr); code != 0 ||
		!strings.Contains(stdout.String(), "capabilities:") || !strings.Contains(stdout.String(), "version:") ||
		strings.Contains(stdout.String(), "mailboxes:") != linuxMirrorAvailable {
		t.Fatalf("Linux help exited %d: %s", code, stdout.String())
	}
}

func TestLinuxOAuthUnregisteredBuildDoesNotStartAuthorization(t *testing.T) {
	if linuxGoogleOAuthClientID != "" || linuxMicrosoftOAuthClientID != "" {
		t.Skip("unregistered build fixture requires no linked OAuth client")
	}
	root := t.TempDir()
	for _, category := range []string{"CONFIG", "DATA", "STATE", "CACHE"} {
		t.Setenv("XDG_"+category+"_HOME", filepath.Join(root, strings.ToLower(category)))
	}
	for _, test := range []struct {
		provider, address, code string
		show                    bool
	}{
		{"google", "reader@gmail.com", "oauth_registration_unavailable", true},
		{"microsoft", "reader@outlook.com", "oauth_registration_unavailable", true},
		{"google", "reader@gmail.com", "invalid_argument", false},
	} {
		args := []string{"accounts", "authorize", "--address", test.address, "--provider", test.provider, "--json"}
		if test.show {
			args = append(args, "--show-challenge")
		}
		var stdout, stderr bytes.Buffer
		code := Run(t.Context(), nil, args, &stdout, &stderr)
		var response envelope
		if json.Unmarshal(stdout.Bytes(), &response) != nil || code == 0 || response.OK || response.Error == nil ||
			response.Error.Code != test.code || stderr.Len() != 0 {
			t.Fatalf("unqualified authorization attempted side effects: status=%d, stdout=%s, stderr=%s", code, &stdout, &stderr)
		}
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatalf("unregistered build created local account state: %v", err)
	}
}

func TestLinuxRejectsUnavailableCommandsBeforeDispatch(t *testing.T) {
	for _, contract := range commandContracts {
		if slices.Contains(linuxDiscoveryCommandIDs(), contract.ID) {
			continue
		}
		t.Run(contract.ID, func(t *testing.T) {
			args := append(strings.Split(contract.ID, "."), "--json")
			if RequiresMailService(args) || RequiresSignalContext(args) || RequiresMainThread(args) {
				t.Fatalf("unavailable command initialized application dependencies: %v", args)
			}
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), nil, args, &stdout, &stderr)
			var value envelope
			if err := json.Unmarshal(stdout.Bytes(), &value); err != nil {
				t.Fatalf("invalid failure envelope: %s (%v)", stdout.String(), err)
			}
			if code != 1 || value.OK || value.Command != contract.ID || value.Error == nil || value.Error.Code != "unsupported_platform" {
				t.Fatalf("command exited %d: %s %s", code, stdout.String(), stderr.String())
			}
		})
	}
}
