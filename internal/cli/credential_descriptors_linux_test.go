package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func TestLinuxRemoveRejectsAnUnlockDescriptorForANonServiceVaultBeforeDisabling(t *testing.T) {
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		vault *accounts.VaultSettings
		store accounts.CredentialBackend
	}{
		{name: "secret service", store: accounts.CredentialSecretService},
		{name: "service vault", store: accounts.CredentialVault, vault: &accounts.VaultSettings{Mode: accounts.VaultService, Recipient: public}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"),
				State: filepath.Join(root, "state", "mailcli")}
			profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
				ID: "22222222-2222-4222-8222-222222222222", Enabled: true, DisplayName: "Descriptor fixture",
				PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"},
				CredentialBackend: test.store, Vault: test.vault,
				SMTP: &accounts.Endpoint{Host: "127.0.0.1", Port: 1, Username: "sender", TLSMode: accounts.TLSImplicit,
					AuthMethod: accounts.AuthPassword, CredentialID: "fixture-smtp"},
			}, 0, nil)

			if err != nil {
				t.Fatal(err)
			}
			ref, err := mailref.EncodeAccount(profile.ID)
			if err != nil {
				t.Fatal(err)
			}
			exit := 0
			if test.vault == nil {
				exit = 2
			}
			result := runLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, "/dev/null", nil, []string{private}, exit, 10*time.Second, nil,
				"accounts", "remove", "--account", ref, "--expected-revision", "1", "--confirm", "--unlock-fd", "3", "--json")
			catalog, err := accounts.NewStore(paths).Load(t.Context())
			if err != nil || len(catalog.Accounts) != 1 {
				t.Fatalf("catalog unavailable after removal: %v", err)
			}
			after := catalog.Accounts[0]
			if test.vault == nil {
				if result.OK || result.Error == nil || result.Error.Code != "invalid_argument" ||
					result.Error.Message != "--unlock-fd requires a service vault account" {
					t.Fatalf("an unsuitable descriptor was not rejected: %+v", result.Error)
				}
				if !after.Enabled || after.Revision != profile.Revision || len(after.CredentialRetirements) != 0 {
					t.Fatalf("the rejected removal changed the profile: enabled=%v revision=%d retirements=%d",
						after.Enabled, after.Revision, len(after.CredentialRetirements))
				}
				return
			}
			if !result.OK || result.Data.AccountChange == nil || result.Data.AccountChange.State != "disabled" || after.Enabled ||
				after.Revision != profile.Revision+1 {
				t.Fatalf("service vault removal with a descriptor did not disable the account: %+v", result.Error)
			}
		})
	}
}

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

func TestLinuxAccountConfirmationIsAskedOfTheUser(t *testing.T) {
	account, err := mailref.EncodeAccount("fixture-account")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args       []string
		exit       int
		code       string
		mirrorOnly bool
	}{
		{args: []string{"accounts", "remove", "--account", account, "--expected-revision", "1"}, exit: 1, code: "confirmation_required"},
		{args: []string{"accounts", "setup", "--account", account, "--resume-restored"}, exit: 1, code: "confirmation_required", mirrorOnly: true},
		{args: []string{"accounts", "remove", "--expected-revision", "1"}, exit: 2, code: "invalid_argument"},
		{args: []string{"accounts", "remove", "--account", account, "--unlock-fd", "2"}, exit: 2, code: "invalid_argument"},
		{args: []string{"accounts", "setup", "--resume-restored"}, exit: 2, code: "invalid_argument", mirrorOnly: true},
		{args: []string{"accounts", "setup", "--account", account, "--confirm"}, exit: 2, code: "invalid_argument", mirrorOnly: true},
	} {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			if test.mirrorOnly && !linuxMirrorAvailable {
				t.Skip("restore resumption exists only in the mirror build")
			}
			root := t.TempDir()
			result := runLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, "/dev/null", nil, nil, test.exit, 6*time.Second, nil,
				append(test.args, "--json")...)
			if result.OK || result.Error == nil || result.Error.Code != test.code {
				t.Fatalf("error = %+v, want %s", result.Error, test.code)
			}
			wantDo := "fix_input"
			if test.code == "confirmation_required" {
				wantDo = "ask_user"
			}
			if result.Next == nil || result.Next.Do != wantDo {
				t.Fatalf("next = %+v, want do %s", result.Next, wantDo)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Fatalf("the command touched the application roots before asking: %v", err)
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
