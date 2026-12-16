package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/transport"
)

func TestPlatformHelpGoldens(t *testing.T) {
	for _, fixture := range []struct {
		platform   platformContract
		help, send string
	}{
		{
			platformContract{operatingSystem: "darwin", architecture: "arm64"},
			"9937b4247110ced4e8cb7537f92f8941e76e79adac22b52dee091d86d2002b7a",
			"eac38ac8288c684dabc4e98e525982bbc321e63f0149b64be8b8bdf4e752725c",
		},
		{
			platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true},
			"ea38cd22644e5f15c05be1a8482d4ae8e5f4e516c2cfcae99705f85be56c96d7",
			"c4a09c17859e0f6aa1cd2be0d62ce7b7d82dbdb3ac5647ea360ef669de4beb22",
		},
	} {
		t.Run(fixture.platform.operatingSystem, func(t *testing.T) {
			var help, send bytes.Buffer
			fixture.platform.writeHelp(&help)
			fixture.platform.writeCommandFamilyUsage(&send, "send", fixture.platform.commandFamilyChoices("send"))
			if digest := fmt.Sprintf("%x", sha256.Sum256(help.Bytes())); digest != fixture.help {
				t.Errorf("top-level help digest = %s, want %s:\n%s", digest, fixture.help, help.String())
			}
			if digest := fmt.Sprintf("%x", sha256.Sum256(send.Bytes())); digest != fixture.send {
				t.Errorf("send usage digest = %s, want %s:\n%s", digest, fixture.send, send.String())
			}
		})
	}
}

func TestPlatformUnavailableCommands(t *testing.T) {
	native := nativePlatformContract()
	for _, fixture := range []struct {
		name     string
		platform platformContract
		commands []string
		suffix   string
	}{
		{"darwin", platformContract{operatingSystem: "darwin"},
			[]string{"accounts setup", "accounts authorize", "accounts remove", "vault unlock", "vault lock",
				"vault generate-service-key", "restore begin", "messages effect"}, " requires a Linux build."},
		{"linux", platformContract{operatingSystem: "linux", mirror: true},
			[]string{"drafts handoff"}, " is unavailable on Linux in this build."},
		{"linux without mirror", platformContract{operatingSystem: "linux"},
			[]string{"restore begin", "messages effect"}, " is unavailable on Linux in this build."},
	} {
		for _, command := range fixture.commands {
			t.Run(fixture.name+"/"+command, func(t *testing.T) {
				args := strings.Fields(command)
				contract, _ := commandContractForArgs(args)
				if contract == nil || fixture.platform.commandAvailable(*contract) {
					t.Fatalf("expected a recognized unavailable command: %s", command)
				}
				want := "mailcli " + command + fixture.suffix + " Run mailcli capabilities for supported commands."
				if message := fixture.platform.unavailableCommandMessage(contract.ID); message != want {
					t.Fatalf("message = %q, want %q", message, want)
				}
				if fixture.platform.operatingSystem != native.operatingSystem || fixture.platform.mirror != native.mirror {
					return
				}
				var stdout, stderr bytes.Buffer
				if code := Run(t.Context(), nil, args, &stdout, &stderr); code != 1 || stdout.Len() != 0 ||
					stderr.String() != want+"\n" {
					t.Fatalf("human refusal: code=%d, stdout=%q, stderr=%q", code, &stdout, &stderr)
				}
				stderr.Reset()
				code := Run(t.Context(), nil, append(args, "--json"), &stdout, &stderr)
				var response envelope
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || stderr.Len() != 0 ||
					response.OK || response.Command != contract.ID || response.Error == nil ||
					response.Error.Code != "unsupported_platform" || response.Error.Message != want {
					t.Fatalf("JSON refusal: code=%d, stdout=%q, stderr=%q, error=%v", code, &stdout, &stderr, err)
				}
			})
		}
	}
}

func TestAttemptedCommandPlatformFamilies(t *testing.T) {
	for _, fixture := range []struct {
		platform       platformContract
		vault, restore string
	}{
		{platformContract{operatingSystem: "darwin"}, "vault", "restore"},
		{platformContract{operatingSystem: "linux"}, "vault.unlock", "restore"},
		{platformContract{operatingSystem: "linux", mirror: true}, "vault.unlock", "restore.begin"},
	} {
		for _, test := range []struct{ command, want string }{
			{"vault unlock", fixture.vault}, {"restore begin", fixture.restore}, {"accounts list", "accounts.list"},
		} {
			if got := fixture.platform.attemptedCommand(strings.Fields(test.command)); got != test.want {
				t.Errorf("%+v %s: got %q, want %q", fixture.platform, test.command, got, test.want)
			}
		}
	}
}

func TestHelpContractTable(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		want      string
		notWanted []string
	}{
		{name: "top level", args: []string{"help"}, want: "Usage:"},
		{name: "update", args: []string{"update", "--help"}, want: "mailcli update [options]"},
		{name: "capabilities", args: []string{"capabilities", "--help"}, want: "mailcli capabilities"},
		{name: "accounts", args: []string{"accounts", "--help"}, want: "mailcli accounts list"},
		{name: "accounts list", args: []string{"accounts", "list", "--help"}, want: "mailcli accounts list [options]"},
		{name: "mailboxes", args: []string{"mailboxes", "--help"}, want: "mailcli mailboxes"},
		{name: "mailboxes list", args: []string{"mailboxes", "list", "--help"}, want: "mailcli mailboxes list [options]"},
		{name: "mailboxes resolve", args: []string{"mailboxes", "resolve", "--help"}, want: "mailcli mailboxes resolve [options]"},
		{name: "messages", args: []string{"messages", "--help"}, want: "mailcli messages"},
		{name: "messages list", args: []string{"messages", "list", "--help"}, want: "mailcli messages list [options]"},
		{
			name: "messages filter", args: []string{"messages", "filter", "--help"},
			want: "mailcli messages filter [options]", notWanted: []string{"--query"},
		},
		{name: "messages search", args: []string{"messages", "search", "--help"}, want: "mailcli messages search [options]"},
		{name: "messages get", args: []string{"messages", "get", "--help"}, want: "mailcli messages get [REF] [options]"},
		{name: "messages raw", args: []string{"messages", "raw", "--help"}, want: "mailcli messages raw [REF] [options]"},
		{name: "messages state", args: []string{"messages", "state", "--help"}, want: "mailcli messages state [REF] [options]"},
		{name: "messages thread", args: []string{"messages", "thread", "--help"}, want: "mailcli messages thread [REF] [options]"},
		{name: "messages reply", args: []string{"messages", "reply", "--help"}, want: "mailcli messages reply [REF] [options]"},
		{
			name: "messages forward", args: []string{"messages", "forward", "--help"},
			want: "mailcli messages forward [REF] [options]", notWanted: []string{"--all"},
		},
		{name: "messages mark", args: []string{"messages", "mark", "--help"}, want: "mailcli messages mark [REF] [options]"},
		{name: "messages move", args: []string{"messages", "move", "--help"}, want: "mailcli messages move [REF] [options]"},
		{name: "messages copy", args: []string{"messages", "copy", "--help"}, want: "mailcli messages copy [REF] [options]"},
		{name: "messages delete", args: []string{"messages", "delete", "--help"}, want: "mailcli messages delete [REF] [options]"},
		{name: "attachments", args: []string{"attachments", "--help"}, want: "mailcli attachments"},
		{name: "attachments list", args: []string{"attachments", "list", "--help"}, want: "mailcli attachments list [REF] [options]"},
		{name: "attachments save", args: []string{"attachments", "save", "--help"}, want: "mailcli attachments save [REF] [options]"},
		{name: "drafts", args: []string{"drafts", "--help"}, want: "mailcli drafts"},
		{name: "drafts create", args: []string{"drafts", "create", "--help"}, want: "mailcli drafts create [options]"},
		{name: "drafts list", args: []string{"drafts", "list", "--help"}, want: "mailcli drafts list [options]"},
		{name: "drafts inspect", args: []string{"drafts", "inspect", "--help"}, want: "mailcli drafts inspect [REF] [options]"},
		{name: "drafts preview", args: []string{"drafts", "preview", "--help"}, want: "mailcli drafts preview [REF] [options]"},
		{name: "drafts edit", args: []string{"drafts", "edit", "--help"}, want: "mailcli drafts edit [REF] [options]"},
		{name: "drafts handoff", args: []string{"drafts", "handoff", "--help"}, want: "mailcli drafts handoff [REF] [options]"},
		{name: "drafts handoff reconcile", args: []string{"drafts", "handoff-reconcile", "--help"}, want: "mailcli drafts handoff-reconcile [REF] [options]"},
		{name: "drafts update", args: []string{"drafts", "update", "--help"}, want: "mailcli drafts update [REF] [options]"},
		{name: "drafts open", args: []string{"drafts", "open", "--help"}, want: "mailcli drafts open [REF] [options]"},
		{name: "drafts send", args: []string{"drafts", "send", "--help"}, want: "mailcli drafts send [REF] [options]"},
		{name: "send", args: []string{"send", "--help"}, want: "mailcli send setup"},
		{name: "send setup", args: []string{"send", "setup", "--help"}, want: "mailcli send setup [options]"},
		{name: "drafts reconcile", args: []string{"drafts", "reconcile", "--help"}, want: "mailcli drafts reconcile [REF] [options]"},
		{name: "drafts discard", args: []string{"drafts", "discard", "--help"}, want: "mailcli drafts discard [REF] [options]"},
		{name: "sync", args: []string{"sync", "--help"}, want: "mailcli sync [options]"},
		{name: "doctor", args: []string{"doctor", "--help"}, want: "mailcli doctor"},
		{name: "version", args: []string{"version", "--help"}, want: "mailcli version"},
	}
	available := expectedCapabilityCommandIDs()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testID := strings.Join(test.args[:len(test.args)-1], ".")
			want := test.want
			if testID == "accounts" && runtime.GOOS == "linux" {
				want = "mailcli accounts <list|setup|authorize|remove>"
			}
			variants := [][]string{test.args}
			if test.args[len(test.args)-1] == "--help" {
				wordVariant := append([]string(nil), test.args...)
				wordVariant[len(wordVariant)-1] = "help"
				variants = append(variants, wordVariant)
			}
			for _, args := range variants {
				var stdout bytes.Buffer
				var stderr bytes.Buffer
				code := Run(context.Background(), newTestService(), args, &stdout, &stderr)
				if testID != "" && !slices.Contains(available, testID) && !slices.ContainsFunc(available, func(id string) bool {
					return strings.HasPrefix(id, testID+".")
				}) {
					if stdout.Len() != 0 || (code != 1 && code != 2) ||
						!strings.Contains(stderr.String(), "unavailable on Linux") && !strings.Contains(stderr.String(), "unknown command") {
						t.Fatalf("unavailable help args = %q, code = %d, stdout = %q, stderr = %q", args, code, stdout.String(), stderr.String())
					}
					continue
				}
				if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), want) {
					t.Fatalf("args = %q, code = %d, stdout = %q, stderr = %q", args, code, stdout.String(), stderr.String())
				}
				for _, unwanted := range test.notWanted {
					if strings.Contains(stdout.String(), unwanted) {
						t.Fatalf("args = %q, stdout = %q, must not contain %q", args, stdout.String(), unwanted)
					}
				}
			}
		})
	}
}

func TestCommandContractsAreUniqueAndDispatchable(t *testing.T) {
	seen := make(map[string]struct{}, len(commandContracts))
	for _, contract := range commandContracts {
		if _, exists := seen[contract.ID]; exists {
			t.Errorf("duplicate command contract %q", contract.ID)
		}
		seen[contract.ID] = struct{}{}
		if commandAvailable(contract) && contract.handler == nil {
			t.Errorf("command contract %q has no handler", contract.ID)
		}
		if len(commandFamilyChoices(strings.SplitN(contract.ID, ".", 2)[0])) > 0 &&
			commandFamilyContract(strings.SplitN(contract.ID, ".", 2)[0]).familyHandler == nil {
			t.Errorf("command family %q has no table router", strings.SplitN(contract.ID, ".", 2)[0])
		}
	}
}

func TestHelpAndFamilyChoicesComeFromCommandContracts(t *testing.T) {
	var topLevel bytes.Buffer
	var stderr bytes.Buffer
	if code := Run(context.Background(), newTestService(), []string{"help"}, &topLevel, &stderr); code != 0 {
		t.Fatalf("top-level help code = %d, stderr = %q", code, stderr.String())
	}
	for _, contract := range commandRootContracts() {
		command, _, _ := strings.Cut(contract.ID, ".")
		entry := fmt.Sprintf("%s: %s", command, contract.helpDescription)
		if contract.helpDescription == "" || !strings.Contains(topLevel.String(), entry) {
			t.Errorf("top-level help is missing contract entry %q", entry)
		}
		choices := commandFamilyChoices(command)
		if len(choices) == 0 {
			continue
		}
		var familyHelp bytes.Buffer
		if code := Run(context.Background(), newTestService(), []string{command, "--help"}, &familyHelp, &stderr); code != 0 {
			t.Errorf("%s help code = %d, stderr = %q", command, code, stderr.String())
		}
		if !strings.Contains(familyHelp.String(), strings.Join(choices, "|")) {
			t.Errorf("%s help = %q, want table choices %q", command, familyHelp.String(), choices)
		}
	}
}

func TestSyncHelpDocumentsRequireComplete(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), newTestService(), []string{"sync", "--help"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 || !strings.Contains(stdout.String(), "--require-complete") ||
		!strings.Contains(stdout.String(), "exit 3") {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
}

// The refresh is the one everyday macOS command that needs the running app, so
// its help names the commands that do not. Linux never uses Mail.app.
func TestSyncHelpNamesWhatWorksWithoutMailApp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), newTestService(), []string{"sync", "--help"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
	for _, want := range []string{"This refresh needs the running Mail.app", "mailcli messages new", "sending mail work without Mail.app"} {
		if strings.Contains(stdout.String(), want) != (runtime.GOOS != "linux") {
			t.Fatalf("sync help on %s: %q; contains %q is wrong", runtime.GOOS, stdout.String(), want)
		}
	}
}

func TestTopLevelHelpIsCompact(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	code := Run(context.Background(), newTestService(), []string{"help"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}
	if lines := strings.Count(strings.TrimSpace(stdout.String()), "\n") + 1; lines > 24 {
		t.Fatalf("help has %d lines, want at most 24:\n%s", lines, stdout.String())
	}
	for _, command := range []string{"messages", "drafts", "update", "doctor", "help"} {
		if !strings.Contains(stdout.String(), command) {
			t.Fatalf("help does not contain %q: %s", command, stdout.String())
		}
	}
	if stdout.Len() > 900 {
		t.Fatalf("help has %d bytes, want at most 900: %s", stdout.Len(), stdout.String())
	}
	t.Logf("top-level help: %d bytes", stdout.Len())
	if !strings.Contains(stdout.String(), "send: ") {
		t.Fatalf("help omits the send command: %s", stdout.String())
	}
	if !strings.Contains(stdout.String(), "Output: --json/--human > MAILCLI_OUTPUT=json|human > pipe:JSON, TTY:human.") {
		t.Fatalf("help omits the output rule: %s", stdout.String())
	}
	manual, err := os.ReadFile("../../docs/documentation.md")
	if err != nil {
		t.Fatal(err)
	}
	_, composition, _ := strings.Cut(string(manual), "\n## Drafts and composition\n")
	composition, _, _ = strings.Cut(composition, "\n### ")
	for _, caveat := range []string{"Mail 16", "transport_unsupported_provider", "handoff"} {
		if !strings.Contains(composition, caveat) {
			t.Fatalf("manual composition topic omits caveat %q", caveat)
		}
	}
}

func TestHelpSurvivesJSONFinalization(t *testing.T) {
	for _, contract := range commandContracts {
		if !commandIsPublished(contract) {
			continue
		}
		path := strings.Split(contract.ID, ".")
		for _, suffix := range [][]string{{"--help"}, {"help"}, {"--help", "--json"}} {
			args := append(append([]string(nil), path...), suffix...)
			var help bytes.Buffer
			var stderr bytes.Buffer
			if code := Run(context.Background(), newTestService(), args, &help, &stderr); code != 0 {
				t.Fatalf("args = %q, code = %d, stderr = %q", args, code, stderr.String())
			}
			var stdout bytes.Buffer
			if code := FinalizeJSON(&stdout, args, help.Bytes(), 0, nil); code != 0 || stdout.String() != help.String() {
				t.Errorf("args = %q, finalized code = %d, stdout = %q", args, code, stdout.String())
			}
		}
	}
}

func TestHelpOmitsRepositoryPaths(t *testing.T) {
	argumentSets := [][]string{{"help"}}
	for _, contract := range commandContracts {
		if commandIsPublished(contract) {
			argumentSets = append(argumentSets, append(strings.Split(contract.ID, "."), "--help"))
		}
	}
	for _, contract := range commandRootContracts() {
		argumentSets = append(argumentSets, []string{strings.SplitN(contract.ID, ".", 2)[0], "--help"})
	}
	for _, args := range argumentSets {
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		if code := Run(context.Background(), newTestService(), args, &stdout, &stderr); code != 0 {
			t.Fatalf("args = %q, code = %d, stderr = %q", args, code, stderr.String())
		}
		for _, path := range []string{"docs/", "README", ".md", "skills/", "scripts/"} {
			if strings.Contains(stdout.String(), path) {
				t.Errorf("args = %q help contains repository path %q: %s", args, path, stdout.String())
			}
		}
	}
}

func TestStandaloneAccountHelpRequiresTheLinuxPlatform(t *testing.T) {
	for _, action := range []string{"setup", "authorize", "remove"} {
		var stdout, stderr bytes.Buffer
		args := []string{"accounts", action, "--help"}
		exit := Run(context.Background(), nil, args, &stdout, &stderr)
		if runtime.GOOS == "linux" {
			if exit != 0 || !strings.Contains(stdout.String(), "mailcli accounts "+action) || stderr.Len() != 0 {
				t.Fatalf("Linux account help exited %d: %s %s", exit, &stdout, &stderr)
			}
		} else {
			want := "mailcli accounts " + action + " requires a Linux build."
			if exit != 1 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), want) {
				t.Fatalf("incompatible account help exited %d: %s %s", exit, &stdout, &stderr)
			}
			stdout.Reset()
			stderr.Reset()
			exit = Run(context.Background(), nil, []string{"accounts", action, "--json"}, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || exit != 1 || stderr.Len() != 0 ||
				response.OK || response.Command != "accounts."+action || response.Error == nil || response.Error.Code != "unsupported_platform" {
				t.Fatalf("incompatible account dispatch exited %d: %s %s (%v)", exit, &stdout, &stderr, err)
			}
		}
	}
}

func TestFocusedHelpUsesProfessionalOptionFormatting(t *testing.T) {
	tests := []struct {
		args    []string
		want    []string
		notWant []string
	}{
		{
			args: []string{"messages", "search", "help"},
			want: []string{"Options:", "--mailbox <ref>", "--attachment <true|false>", "--max-bytes <int>", "(default: 1 MiB)", "--max-scan-bytes <bytes>", "(default: 4 GiB)", "-h, --help"},
		},
		{
			args:    []string{"messages", "filter", "help"},
			want:    []string{"--max-messages <number>", "(default: 50000)", "--max-scan-bytes <bytes>", "(default: 4 GiB)"},
			notWant: []string{"--query"},
		},
		{
			args:    []string{"drafts", "preview", "help"},
			want:    []string{"--preview-format"},
			notWant: []string{"--format"},
		},
		{
			args:    []string{"messages", "copy", "help"},
			want:    []string{"Options:", "--ref <ref>", "--mailbox <ref>"},
			notWant: []string{"--allow-draft"},
		},
		{
			args: []string{"messages", "move", "help"},
			want: []string{"--allow-draft", "Allow moving a source message that is a draft"},
		},
		{
			args: []string{"drafts", "prune", "help"},
			want: []string{"Options:", "--older-than <int>", "(default: 30)", "--confirm", "--json"},
		},
		{
			args: []string{"send", "setup", "help"},
			want: []string{transport.ProviderSupportDescription()},
		},
	}
	for _, test := range tests {
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		code := Run(context.Background(), newTestService(), test.args, &stdout, &stderr)
		if code != 0 || stderr.Len() != 0 {
			t.Fatalf("args = %q, code = %d, stderr = %q", test.args, code, stderr.String())
		}
		for _, wanted := range test.want {
			if !strings.Contains(stdout.String(), wanted) {
				t.Fatalf("args = %q, stdout = %q, want %q", test.args, stdout.String(), wanted)
			}
		}
		for _, unwanted := range test.notWant {
			if strings.Contains(stdout.String(), unwanted) {
				t.Fatalf("args = %q, stdout = %q, must not contain %q", test.args, stdout.String(), unwanted)
			}
		}
	}
}

func TestOwnedIndexCommandsAreRejected(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "top-level index", args: []string{"index", "status"}},
		{name: "index refresh", args: []string{"index", "refresh"}},
		{name: "message index source", args: []string{"messages", "index-source"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			code := Run(context.Background(), newTestService(), test.args, &stdout, &stderr)
			if code != 2 || stderr.Len() == 0 {
				t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
			}
		})
	}
}
