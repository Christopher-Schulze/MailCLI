package cli

import (
	"os"
	"strings"
	"testing"
	"time"

	"mailcli/internal/mailref"
)

func TestLinuxExplicitZeroExpectedRevisionIsRejectedAtEntry(t *testing.T) {
	account, err := mailref.EncodeAccount("fixture-account")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"accounts", "remove", "--account", account, "--expected-revision", "0", "--confirm"},
		{"accounts", "remove", "--account", account, "--expected-revision=0", "--confirm"},
		{"accounts", "setup", "--account", account, "--expected-revision", "0", "--input", "-"},
		{"accounts", "setup", "--expected-revision=0", "--input", "-"},
		{"accounts", "authorize", "--account", account, "--expected-revision", "0", "--show-challenge"},
		{"accounts", "authorize", "--address", "fixture@example.invalid", "--expected-revision", "0", "--show-challenge"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := t.TempDir()
			result := runLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, "/dev/null", nil, nil, 2, 6*time.Second, nil,
				append(args, "--json")...)
			if result.OK || result.Error == nil || result.Error.Code != "invalid_argument" ||
				result.Error.Message != "--expected-revision must be at least 1" {
				t.Fatalf("explicit --expected-revision 0 was not rejected at entry: %+v", result.Error)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("the command touched the application roots before rejecting the revision: %v", err)
			}
		})
	}
}

func TestLinuxCredentialFlagsRequireAnInheritedSourceBeforeMailAccess(t *testing.T) {
	account, err := mailref.EncodeAccount("fixture-account")
	if err != nil {
		t.Fatal(err)
	}
	const missingFD = "1073741824"
	for _, test := range []struct {
		command, flag string
		args          []string
		mirror        bool
	}{
		{command: "accounts.setup", flag: "--credential-fd"},
		{command: "accounts.setup", flag: "--imap-credential-fd"},
		{command: "accounts.setup", flag: "--smtp-credential-fd"},
		{command: "accounts.setup", flag: "--previous-unlock-fd"},
		{command: "accounts.setup"},
		{command: "accounts.setup", args: []string{"--account", account, "--resume-restored", "--confirm"}, mirror: true},
		{command: "accounts.authorize", args: []string{"--address", "fixture@example.invalid", "--show-challenge"}},
		{command: "accounts.remove", args: []string{"--account", account, "--confirm"}},
		{command: "send.setup", flag: "--credential-fd", args: []string{"--from", "fixture@example.invalid"}},
		{command: "send.setup", args: []string{"--from", "fixture@example.invalid"}},
		{command: "doctor", args: []string{"--account", account, "--live"}, mirror: true},
		{command: "sync", args: []string{"--account", account}, mirror: true},
		{command: "messages.new", args: []string{"--account", account}, mirror: true},
		{command: "messages.get", mirror: true},
		{command: "messages.raw", mirror: true},
		{command: "messages.state", mirror: true},
		{command: "messages.mark", mirror: true},
		{command: "messages.move", mirror: true},
		{command: "messages.copy", mirror: true},
		{command: "messages.delete", mirror: true},
		{command: "attachments.list", mirror: true},
		{command: "attachments.save", mirror: true},
		{command: "drafts.open", mirror: true},
		{command: "drafts.adopt", mirror: true},
		{command: "drafts.send", mirror: true},
		{command: "drafts.reconcile", mirror: true},
		{command: "messages.reply", mirror: true},
		{command: "messages.forward", mirror: true},
	} {
		if test.mirror && !linuxMirrorAvailable {
			continue
		}
		option := test.flag
		if option == "" {
			option = "--unlock-fd"
		}
		t.Run(test.command+"/"+option, func(t *testing.T) {
			root := t.TempDir()
			process := "TestLinuxAccountCLIProcess"
			if test.mirror {
				process = "TestMirrorCLIProcess"
			}
			args := append(strings.Split(test.command, "."), test.args...)
			if test.mirror && test.args == nil {
				args = append(args, "--ref", "fixture-ref")
			}
			args = append(args, option, missingFD, "--json")
			result := runLinuxFixtureProcess(t, process, root, "/dev/null", nil, nil, 2, 6*time.Second, nil, args...)
			if result.OK || result.Error == nil || result.Error.Code != "invalid_argument" ||
				result.Error.Message != "invalid account profile or protected input" {
				t.Fatalf("%s did not reject the descriptor at entry: %+v", test.command, result.Error)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("%s touched the application roots before rejecting the descriptor: %v", test.command, err)
			}
		})
	}
}
