package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func linuxDiscoveryCommandIDs() []string {
	if linuxMirrorAvailable {
		return []string{"capabilities", "version", "batch", "accounts.list", "accounts.setup", "accounts.remove",
			"mailboxes.list", "mailboxes.resolve", "messages.list", "messages.filter", "messages.search", "messages.get", "messages.raw", "messages.state", "messages.thread", "messages.new",
			"attachments.list", "attachments.save", "drafts.open", "drafts.adopt", "send.setup", "messages.reply", "messages.forward", "sync"}
	}
	return []string{"capabilities", "version", "accounts.list", "accounts.setup", "accounts.remove", "send.setup"}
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
				if !bytes.Contains(command.Schema, []byte(`"--index-only"`)) || len(command.Dependencies) != 2 ||
					command.Dependencies[0].Condition != dependencyConditionIfSyncRemote ||
					command.Dependencies[1].Condition != dependencyConditionIfSyncRemote {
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
