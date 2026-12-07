package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func TestLinuxAccountSetupPersistsIndependentReadinessAndOwnedCredentials(t *testing.T) {
	manifest, outputs := fixtureOutputContracts(t)
	for _, shared := range []bool{false, true} {
		name := "split provider passwords"
		if shared {
			name = "shared password and SMTP policy rejection"
		}
		t.Run(name, func(t *testing.T) {
			const imapPassword = "fixture protected IMAP password"
			smtpPassword := "fixture separate SMTP password"
			if shared {
				smtpPassword = imapPassword
			}
			root := t.TempDir()
			cert := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(cert.Close)
			caPath := filepath.Join(root, "test-ca.pem")
			if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			invoke := func(input []byte, secrets []string, args ...string) envelope {
				t.Helper()
				result, payload := captureLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, caPath, input, secrets, 0, 12*time.Second, nil, args...)
				validateCommandFixture(t, payload, manifest, outputs)
				return result
			}
			imapPort, imapPeer := linuxSetupMailPeer(t, cert.TLS.Certificates, 1, func(conn net.Conn) error {
				return observeLinuxSetupIMAP(conn, imapPassword)
			})
			smtpPort, smtpPeer := linuxSetupMailPeer(t, cert.TLS.Certificates, 1, func(conn net.Conn) error {
				return observeLinuxSetupSMTP(conn, smtpPassword, shared)
			})
			public, private, err := credentials.GenerateServiceKey()
			if err != nil {
				t.Fatal(err)
			}
			document := linuxSetupDocument{SchemaVersion: 1, PrimarySender: "example@example.org", SharedCredential: shared,
				IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: imapPort, Username: "reader", TLSMode: accounts.TLSImplicit},
				SMTP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: smtpPort, Username: "sender", TLSMode: accounts.TLSImplicit}}
			input, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service",
				"--vault-recipient", public, "--unlock-fd", "3", "--json"}
			protected := []string{private, imapPassword}
			if shared {
				args = append(args, "--credential-fd", "4")
			} else {
				args = append(args, "--imap-credential-fd", "4", "--smtp-credential-fd", "5")
				protected = append(protected, smtpPassword)
			}
			created := invoke(input, protected, args...)
			change := created.Data.AccountChange
			wantSMTP := accounts.LegReady
			if shared {
				wantSMTP = accounts.LegPolicyDenied
			}
			if !created.OK || change == nil || change.Committed == nil || !*change.Committed || change.Revision != 1 || change.InitialSync != "pending" ||
				change.Readiness == nil || change.Readiness.IMAP.State != accounts.LegReady || change.Readiness.SMTP.State != wantSMTP {
				if change != nil && change.Readiness != nil {
					t.Fatalf("initial setup readiness: IMAP=%+v SMTP=%+v", change.Readiness.IMAP, change.Readiness.SMTP)
				}
				t.Fatalf("unexpected initial account setup evidence: %+v", change)
			}
			for _, peer := range []<-chan error{imapPeer, smtpPeer} {
				if err := <-peer; err != nil {
					t.Fatal(err)
				}
			}
			listed := runLinuxAccountFixtureCLI(t, root, caPath, nil, nil, 0, "accounts", "list", "--json")
			if listed.Data.Accounts == nil || len(*listed.Data.Accounts) != 1 {
				t.Fatal("fresh process did not reopen exactly one account")
			}
			observed := (*listed.Data.Accounts)[0]
			if observed.Ref != change.Ref || observed.Linux == nil || observed.Linux.Readiness == nil ||
				observed.Linux.Readiness.SMTP.State != wantSMTP || !observed.Linux.Readiness.ObservedAt.Equal(change.Readiness.ObservedAt) {
				t.Fatal("local account list lost the committed identity or readiness")
			}
			forgotten := invoke(nil, []string{private},
				"send", "setup", "--from", document.PrimarySender, "--account", change.Ref, "--remove", "--unlock-fd", "3", "--json")
			if forgotten.Data.SendSetup == nil || forgotten.Data.SendSetup.Action != "removed" || forgotten.Data.AccountChange.Revision != 2 {
				t.Fatal("SMTP forget did not commit the expected account revision")
			}
			assertLinuxFixtureVault(t, root, change.Ref, private, public, imapPassword)
			disabled := invoke(nil, []string{private},
				"accounts", "remove", "--account", change.Ref, "--expected-revision", "2", "--confirm", "--unlock-fd", "3", "--json")
			if disabled.Data.AccountChange == nil || disabled.Data.AccountChange.State != "disabled" || disabled.Data.AccountChange.Revision != 3 {
				t.Fatal("disable did not preserve the account identity and publish revision 3")
			}
			durable, err := os.ReadFile(filepath.Join(root, "config", "mailcli", "accounts.json"))
			if err != nil || bytes.Contains(durable, []byte(imapPassword)) || bytes.Contains(durable, []byte(smtpPassword)) || bytes.Contains(durable, []byte(private)) {
				t.Fatal("account metadata not available or exposed a credential")
			}
		})
	}
}

func TestLinuxAccountSetupRequiresVaultSelectionInJSON(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(root, "missing-bus"))
	input := []byte(`{"schema_version":1,"primary_sender":"fixture@example.org","imap":{"host":"127.0.0.1"}}`)
	for _, command := range [][]string{
		{"accounts", "setup", "--input", "-", "--json"},
		{"send", "setup", "--from", "fixture@gmail.com", "--json"},
	} {
		result := runLinuxAccountFixtureCLI(t, root, "", input, nil, 1, command...)
		if result.OK || result.Error == nil || result.Error.Code != linuxVaultSelectionRequiredCode ||
			result.Error.Guidance == nil || result.Error.Guidance.EffectCertainty != "none" || result.Error.Guidance.ReplayAllowed ||
			result.Next == nil || result.Next.Do != "ask_user" {
			t.Fatalf("setup did not return the explicit vault choice: %+v", result)
		}
	}
	assertLinuxVaultSetupUnpublished(t, root)
}

func assertLinuxVaultSetupUnpublished(t *testing.T, root string) {
	t.Helper()
	for _, path := range []string{"config/mailcli/accounts.json", "data/mailcli/credentials"} {
		if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("setup without approval initialized %s: %v", path, err)
		}
	}
}

func TestLinuxAccountNativeBackendSwitch(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_DATA") == "" {
		t.Skip("requires the isolated native Secret Service fixture")
	}
	const password = "fixture private password moved between backends"
	root := t.TempDir()
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(cert.Close)
	caPath := filepath.Join(root, "test-ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	port, peer := linuxSetupMailPeer(t, cert.TLS.Certificates, 1, func(conn net.Conn) error { return observeLinuxSetupIMAP(conn, password) })
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "fixture@example.org",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}})
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")}
	store := accounts.NewStore(paths)
	profiles := make([]accounts.Account, 0, 3)
	var ref string
	for index, step := range []struct {
		backend accounts.CredentialBackend
		args    []string
		inputs  []string
	}{
		{accounts.CredentialSecretService, []string{"--input", "-", "--credential-fd", "3"}, []string{password}},
		{accounts.CredentialVault, []string{"--vault-mode", "service", "--vault-recipient", public, "--unlock-fd", "3"}, []string{private}},
		{accounts.CredentialSecretService, []string{"--previous-unlock-fd", "3"}, []string{private}},
	} {
		args := []string{"accounts", "setup", "--json"}
		if index != 0 {
			args = append(args, "--credential-store", string(step.backend), "--account", ref, "--expected-revision", fmt.Sprint(index))
		}
		result := runLinuxAccountFixtureCLI(t, root, caPath, input, step.inputs, 0, append(args, step.args...)...)
		change := result.Data.AccountChange
		if change == nil || change.Revision != uint64(index+1) || change.CredentialBackend != step.backend || change.RetirementPending ||
			change.Readiness == nil || change.Readiness.IMAP.State != accounts.LegReady {
			t.Fatalf("backend %s was not committed and proved: %+v", step.backend, change)
		}
		if ref != "" && ref != change.Ref {
			t.Fatal("backend switch changed the account identity")
		}
		ref = change.Ref
		catalog, err := store.Load(context.Background())
		if err != nil || len(catalog.Accounts) != 1 {
			t.Fatal("reopen the migrated account catalog")
		}
		profiles = append(profiles, catalog.Accounts[0])
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal("reopen fixture recipient")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	keyring := credentials.NewSecretService(paths)
	for _, old := range []struct {
		profile accounts.Account
		backend credentials.Store
	}{{profiles[0], keyring}, {profiles[1], credentials.NewVault(paths, keys)}} {
		if _, err := credentials.Resolve(ctx, old.backend, old.profile, credentials.IMAP, false, false); !errors.Is(err, credentials.ErrNotFound) {
			t.Fatalf("old owned %s slot was not retired: %v", old.profile.CredentialBackend, err)
		}
	}
	latest, err := credentials.Resolve(ctx, keyring, profiles[2], credentials.IMAP, false, false)
	if err != nil || latest.Value.Password != password {
		t.Fatal("final Secret Service slot did not retain the authorized credential")
	}
}

func TestLinuxAccountProfileEditRetainsOAuthAndRetriesOnlyRetirement(t *testing.T) {
	for _, scenario := range []struct {
		name           string
		shared, legacy bool
	}{
		{name: "distinct credentials with an interrupted retirement", legacy: true},
		{name: "shared credential narrowed to the retained protocol", shared: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const replacement = "fixture explicitly replaced SMTP password"
			root := t.TempDir()
			caPath, certificate := linuxSetupTestCA(t, root)
			port, peer := linuxSetupMailPeer(t, certificate, 1, func(conn net.Conn) error {
				return observeLinuxSetupSMTP(conn, replacement, false)
			})
			paths, before, grant, private, backend := linuxSetupOAuthVault(t, root, port, scenario.shared, scenario.legacy)
			ref, err := mailref.EncodeAccount(before.ID)
			if err != nil {
				t.Fatal(err)
			}
			document, err := loadLinuxSetupDocument(t.Context(), "", before)
			if err != nil {
				t.Fatal(err)
			}
			document.DisplayName = "Edited local account name"
			input, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			manifest, outputs := fixtureOutputContracts(t)
			invoke := func(input []byte, secrets []string, exit int, args ...string) envelope {
				t.Helper()
				decoded, output := captureLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, caPath, input,
					secrets, exit, 12*time.Second, nil, args...)
				validateCommandFixture(t, output, manifest, outputs)
				if bytes.Contains(output, []byte(grant.RefreshToken)) {
					t.Fatal("profile result exposed a saved OAuth grant")
				}
				return decoded
			}
			edited := invoke(input, nil, 0, "accounts", "setup", "--account", ref, "--expected-revision", "1", "--input", "-", "--json")
			after := loadLinuxFixtureProfile(t, paths, before.ID)
			if edited.Data.AccountChange == nil || edited.Data.AccountChange.Revision != 2 || edited.Data.AccountChange.InitialSync != "" ||
				after.DisplayName != document.DisplayName || *after.IMAP != *before.IMAP || *after.SMTP != *before.SMTP ||
				*after.Readiness != *before.Readiness {
				t.Fatal("metadata edit changed credential bindings, readiness, or initial sync state")
			}

			oldSMTP := filepath.Join(paths.Data, "credentials", before.ID+"-"+before.SMTP.CredentialID+".age")
			exit := 0
			if !scenario.shared {
				exit = 1
				if err := os.Chmod(oldSMTP, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			replaceArgs := []string{"accounts", "setup", "--account", ref, "--expected-revision", "2",
				"--unlock-fd", "3", "--smtp-credential-fd", "4", "--json"}
			if scenario.shared {
				replaceArgs = append(replaceArgs, "--smtp-only")
			}
			replaced := invoke(nil, []string{private, replacement}, exit, replaceArgs...)
			change := replaced.Data.AccountChange
			if change == nil || change.Committed == nil || !*change.Committed || change.Revision != 3 || change.Readiness == nil ||
				change.Readiness.IMAP != before.Readiness.IMAP || change.Readiness.SMTP.State != accounts.LegReady ||
				!change.Readiness.SMTP.ObservedAt.After(before.Readiness.ObservedAt) {
				t.Fatal("SMTP replacement failed to preserve the IMAP observation or report the committed revision")
			}
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
			after = loadLinuxFixtureProfile(t, paths, before.ID)
			if after.IMAP.AuthMethod != accounts.AuthOAuth || after.SMTP.AuthMethod != accounts.AuthPassword ||
				(after.IMAP.CredentialID == before.IMAP.CredentialID) == scenario.shared {
				t.Fatal("SMTP replacement changed or retained the wrong credential binding")
			}
			preserved, err := credentials.Resolve(t.Context(), backend, after, credentials.IMAP, false, false)
			if err != nil || preserved.Value.OAuth == nil || preserved.Value.OAuth.RefreshToken != grant.RefreshToken {
				t.Fatal("remaining IMAP grant was not readable from the authenticated vault")
			}
			if !scenario.shared {
				if replaced.Error == nil || replaced.Error.Code != "account_credential_retirement_pending" ||
					replaced.Error.Guidance.ReplayAllowed || !change.RetirementPending ||
					!slices.Equal(change.RetirementRevisions, []uint64{2}) || !slices.Equal(after.RetirementRevisions(), []uint64{2}) {
					t.Fatal("cleanup failure lost the committed effect or durable retirement record")
				}
				stale := invoke(nil, nil, 1, "accounts", "setup", "--account", ref, "--expected-revision", "2", "--json")
				if stale.Error == nil || stale.Error.Code != "account_binding_changed" {
					t.Fatal("stale mutation replay was accepted")
				}
				if err := os.Chmod(oldSMTP, 0o600); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					retired := invoke(nil, []string{private}, 0, "accounts", "setup", "--account", ref, "--expected-revision", "3",
						"--retire-credentials", "2", "--unlock-fd", "3", "--json")
					if retired.Data.AccountChange == nil || retired.Data.AccountChange.Revision != 3 || retired.Data.AccountChange.RetirementPending {
						t.Fatal("retrying retirement republished the account or retained the cleanup marker")
					}
				}
			}
			if _, err := os.Stat(oldSMTP); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("obsolete credential was not removed: %v", err)
			}
			stored := loadLinuxFixtureProfile(t, paths, before.ID)
			smtp, err := credentials.Resolve(t.Context(), backend, stored, credentials.SMTP, false, false)
			if err != nil || smtp.Value.Password != replacement || stored.Revision != 3 {
				t.Fatal("retirement changed the current binding or password")
			}
			staleRemoval := invoke(nil, nil, 1, "accounts", "setup", "--account", ref, "--expected-revision", "2", "--remove-smtp", "--json")
			if staleRemoval.Error == nil || staleRemoval.Error.Code != "account_binding_changed" {
				t.Fatal("SMTP removal accepted an outdated account revision")
			}
			removed := invoke(nil, []string{private}, 0, "accounts", "setup", "--account", ref, "--expected-revision", "3",
				"--remove-smtp", "--unlock-fd", "3", "--json")
			reloaded := loadLinuxFixtureProfile(t, paths, before.ID)
			if removed.Data.AccountChange == nil || removed.Data.AccountChange.State != "smtp_removed" || reloaded.Revision != 4 ||
				reloaded.SMTP != nil || *reloaded.IMAP != *stored.IMAP || reloaded.Readiness.IMAP != stored.Readiness.IMAP {
				t.Fatal("SMTP removal changed the IMAP binding, readiness or committed revision")
			}
			if _, err := credentials.Resolve(t.Context(), backend, stored, credentials.SMTP, false, false); !errors.Is(err, credentials.ErrNotFound) {
				t.Fatalf("SMTP removal retained the retired credential: %v", err)
			}
			imap, err := credentials.Resolve(t.Context(), backend, reloaded, credentials.IMAP, false, false)
			if err != nil || imap.Value.OAuth == nil || imap.Value.OAuth.RefreshToken != grant.RefreshToken {
				t.Fatal("SMTP removal lost the independent OAuth grant")
			}
		})
	}
}

func TestLinuxAccountVaultRekeyVerifiesPreviousUnlockAndCopiesOAuth(t *testing.T) {
	root := t.TempDir()
	paths, before, grant, private, oldBackend := linuxSetupOAuthVault(t, root, 465, true, false)
	ref, err := mailref.EncodeAccount(before.ID)
	if err != nil {
		t.Fatal(err)
	}
	newPublic, newPrivate, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"accounts", "setup", "--account", ref, "--expected-revision", "1", "--rekey-vault",
		"--vault-mode", "service", "--vault-recipient", newPublic, "--unlock-fd", "3", "--previous-unlock-fd", "4", "--json"}
	rejected := runLinuxAccountFixtureCLI(t, root, "", nil, []string{newPrivate, newPrivate}, 1, args...)
	if rejected.Error == nil || rejected.Error.Code != linuxCredentialUnlockRequiredCode ||
		loadLinuxFixtureProfile(t, paths, before.ID).Revision != 1 {
		t.Fatal("wrong previous unlock changed the current profile")
	}
	previous, err := credentials.Resolve(t.Context(), oldBackend, before, credentials.IMAP, false, false)
	if err != nil || previous.Revision != 1 || previous.Value.OAuth == nil || previous.Value.OAuth.RefreshToken != grant.RefreshToken {
		t.Fatal("wrong previous unlock changed the original encrypted record")
	}
	result := runLinuxAccountFixtureCLI(t, root, "", nil, []string{newPrivate, private}, 0, args...)
	after := loadLinuxFixtureProfile(t, paths, before.ID)
	if result.Data.AccountChange == nil || result.Data.AccountChange.Revision != 2 || result.Data.AccountChange.RetirementPending ||
		!linuxProfileSharesCredential(after) || *after.Readiness != *before.Readiness || after.IMAP.CredentialID == before.IMAP.CredentialID {
		t.Fatal("vault rekey did not preserve readiness and replace the encrypted binding")
	}
	keys, err := credentials.RecipientKeys(newPrivate, newPublic)
	if err != nil {
		t.Fatal(err)
	}
	newBackend := credentials.NewVault(paths, keys)
	record, err := credentials.Resolve(t.Context(), newBackend, after, credentials.IMAP, false, false)
	if err != nil || record.Value.OAuth == nil || record.Value.OAuth.RefreshToken != grant.RefreshToken {
		t.Fatal("new vault did not contain the old verified grant")
	}
	if _, err := credentials.Resolve(t.Context(), oldBackend, before, credentials.IMAP, false, false); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("old verified grant was not retired: %v", err)
	}
}

func TestLinuxAccountVaultRecoveryPublishesFreshCredentialsAndRetainsCleanup(t *testing.T) {
	const password = "fixture vault recovery password"
	root := t.TempDir()
	caPath, certificate := linuxSetupTestCA(t, root)
	imapPort, imapPeer := linuxSetupMailPeer(t, certificate, 1, func(conn net.Conn) error {
		return observeLinuxSetupIMAP(conn, password)
	})
	smtpPort, smtpPeer := linuxSetupMailPeer(t, certificate, 1, func(conn net.Conn) error {
		return observeLinuxSetupSMTP(conn, password, false)
	})
	paths, before, _, oldPrivate, oldBackend := linuxSetupOAuthVault(t, root, smtpPort, false, false)
	ref, err := mailref.EncodeAccount(before.ID)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	document, err := loadLinuxSetupDocument(t.Context(), "", before)
	if err != nil {
		t.Fatal(err)
	}
	document.IMAP.Port = imapPort
	input, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	recovered := runLinuxAccountFixtureCLI(t, root, caPath, input, []string{private, password}, 1,
		"accounts", "setup", "--account", ref, "--expected-revision", "1", "--input", "-", "--recover-vault",
		"--vault-mode", "service", "--vault-recipient", public, "--unlock-fd", "3", "--credential-fd", "4", "--json")
	change := recovered.Data.AccountChange
	if recovered.Error == nil || recovered.Error.Code != "account_credential_retirement_pending" ||
		change == nil || change.Committed == nil || !*change.Committed || change.Revision != 2 || !slices.Equal(change.RetirementRevisions, []uint64{1}) {
		t.Fatal("explicit recovery failed to report its committed credentials and retained cleanup")
	}
	for _, peer := range []<-chan error{imapPeer, smtpPeer} {
		if err := <-peer; err != nil {
			t.Fatal(err)
		}
	}
	after := loadLinuxFixtureProfile(t, paths, before.ID)
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
		if _, err := credentials.Resolve(t.Context(), oldBackend, before, protocol, false, false); err != nil {
			t.Fatal("recovery removed an old record without authenticating the old vault")
		}
		record, err := credentials.Resolve(t.Context(), credentials.NewVault(paths, keys), after, protocol, false, false)
		if err != nil || record.Value.Password != password {
			t.Fatal("recovery did not publish verified replacement credentials")
		}
	}
	retired := runLinuxAccountFixtureCLI(t, root, caPath, nil, []string{oldPrivate}, 0, "accounts", "setup",
		"--account", ref, "--expected-revision", "2", "--retire-credentials", "1", "--unlock-fd", "3", "--json")
	if retired.Data.AccountChange == nil || retired.Data.AccountChange.RetirementPending || retired.Data.AccountChange.Revision != 2 {
		t.Fatal("retirement with the recovered old unlock changed the new profile")
	}
}

func TestLinuxAccountVaultWrongPassphraseStopsBeforeCredentialInput(t *testing.T) {
	root := t.TempDir()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"), State: filepath.Join(root, "state", "mailcli")}
	const passphrase = "fixture correct passphrase"
	const wrong = "fixture wrong passphrase"
	const password = "fixture existing password"
	keys, err := credentials.PassphraseKeys(passphrase)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: "11111111-1111-4111-8111-111111111111", Enabled: true, DisplayName: "Interactive vault",
		PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"}, CredentialBackend: accounts.CredentialVault,
		SMTP: &accounts.Endpoint{Host: "127.0.0.1", Port: 1, Username: "sender", TLSMode: accounts.TLSImplicit,
			AuthMethod: accounts.AuthPassword, CredentialID: "original-smtp"},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	slot, err := credentials.SlotFor(profile, credentials.SMTP)
	if err != nil {
		t.Fatal(err)
	}
	backend := credentials.NewVault(paths, keys)
	if _, err := backend.Replace(t.Context(), slot, 0, credentials.Value{Password: password}, false); err != nil {
		t.Fatal(err)
	}
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(reader.Close(), writer.Close()); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	master, terminal := openEditorTestTerminal(t)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxAccountCLIProcess$", "--", "accounts", "setup",
		"--account", ref, "--expected-revision", "1", "--smtp-credential-fd", "3")
	child.Env = append(os.Environ(), "MAILCLI_TEST_ACCOUNT_CHILD=1", "XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_DATA_HOME="+filepath.Join(root, "data"), "XDG_STATE_HOME="+filepath.Join(root, "state"))
	child.Stdin, child.ExtraFiles = terminal, []*os.File{reader}
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var output bytes.Buffer
	child.Stdout = &output
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			cancel()
			if err := child.Wait(); err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		}
	})
	prompt := make([]byte, len("Vault passphrase: "))
	if _, err := io.ReadFull(stderr, prompt); err != nil || string(prompt) != "Vault passphrase: " {
		t.Fatalf("expected only the old vault prompt: %v", err)
	}
	if _, err := io.WriteString(master, wrong+"\n"); err != nil {
		t.Fatal(err)
	}
	diagnostics, readErr := io.ReadAll(stderr)
	waitErr := child.Wait()
	if readErr != nil || ctx.Err() != nil || child.ProcessState == nil || child.ProcessState.ExitCode() != 1 ||
		!bytes.Contains(diagnostics, []byte("unlock the configured account credential store")) || output.Len() != 0 {
		t.Fatalf("wrong passphrase did not stop before reading the replacement credential: %v", waitErr)
	}
	for _, secret := range []string{passphrase, wrong, password} {
		if bytes.Contains(diagnostics, []byte(secret)) {
			t.Fatal("wrong unlock exposed a protected input")
		}
	}
	record, err := backend.Read(t.Context(), slot, false)
	if err != nil || record.Revision != 1 || record.Value.Password != password || loadLinuxFixtureProfile(t, paths, profile.ID).Revision != 1 {
		t.Fatal("wrong vault passphrase changed the old credential or profile")
	}
}

func TestLinuxAccountMigratesAndRewrapsInteractiveVault(t *testing.T) {
	manifest, _ := fixtureOutputContracts(t)
	setup := findCapability(t, manifest, "accounts.setup")
	for _, state := range []string{"configured", "vault_rekeyed", "credentials_retired", "retirement_pending", "uncommitted", "publication_unknown"} {
		if !slices.Contains(setup.ResultStates, state) {
			t.Fatalf("accounts setup omitted the runtime result state %q", state)
		}
	}
	root := t.TempDir()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"), State: filepath.Join(root, "state", "mailcli")}
	const legacyPassphrase = "legacy fixture passphrase"
	const migratedPassphrase = "migrated fixture passphrase"
	const rewrappedPassphrase = "rewrapped fixture passphrase"
	const providerPassword = "fixture provider password preserved through migration"
	keys, err := credentials.PassphraseKeys(legacyPassphrase)
	if err != nil {
		t.Fatal(err)
	}
	profiles := accounts.NewStore(paths)
	profile, err := profiles.UpsertWithRetirement(t.Context(), accounts.Account{
		ID: "11111111-1111-4111-8111-111111111111", Enabled: true, DisplayName: "Legacy vault",
		PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"}, CredentialBackend: accounts.CredentialVault,
		IMAP: &accounts.Endpoint{Host: "127.0.0.1", Port: 1, Username: "reader", TLSMode: accounts.TLSImplicit,
			AuthMethod: accounts.AuthPassword, CredentialID: "legacy-imap"},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	legacySlot, err := credentials.SlotFor(profile, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	legacyVault := credentials.NewVault(paths, keys)
	for _, revision := range []uint64{0, 1} {
		if _, err := legacyVault.Replace(t.Context(), legacySlot, revision, credentials.Value{Password: providerPassword}, false); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	legacyFile := filepath.Join(paths.Data, "credentials", profile.ID+"-"+profile.IMAP.CredentialID+".age")
	before, err := os.ReadFile(legacyFile)
	if err != nil {
		t.Fatal(err)
	}

	for _, stage := range []struct {
		revision uint64
		from, to string
		race     bool
	}{
		{revision: 1, from: legacyPassphrase, to: migratedPassphrase, race: true},
		{revision: 2, from: legacyPassphrase, to: migratedPassphrase},
		{revision: 3, from: migratedPassphrase, to: rewrappedPassphrase},
	} {
		t.Run(fmt.Sprintf("rekey at profile revision %d", stage.revision), func(t *testing.T) {
			var beforeCommit func()
			if stage.race {
				beforeCommit = func() {
					edited := profile
					edited.DisplayName = "Concurrent local edit"
					if _, err := profiles.UpsertWithRetirement(t.Context(), edited, profile.Revision, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			runLinuxInteractiveRekey(t, root, ref, stage.revision, stage.from, stage.to, beforeCommit)
			current := loadLinuxFixtureProfile(t, paths, profile.ID)
			if stage.race {
				after, err := os.ReadFile(legacyFile)
				if err != nil || !bytes.Equal(before, after) || current.Revision != 2 || current.Vault != nil {
					t.Fatal("failed publication did not leave the legacy vault and winning metadata in place")
				}
				candidates, err := filepath.Glob(filepath.Join(paths.Data, "credentials", "identities", profile.ID, "*", "*.age"))
				if err != nil || len(candidates) != 0 {
					t.Fatal("failed publication left a staged encrypted credential")
				}
				return
			}
			if current.Revision != 3 || current.Vault == nil || current.Vault.IdentityID == "" ||
				*current.IMAP != *profile.IMAP || len(current.CredentialRetirements) != 0 {
				t.Fatal("vault upgrade did not preserve the live slot binding or recorded revision")
			}
			active, err := credentials.OpenInteractiveVault(t.Context(), paths, current, []byte(stage.to))
			if err != nil {
				t.Fatal(err)
			}
			record, err := credentials.Resolve(t.Context(), active, current, credentials.IMAP, false, false)
			if err != nil || record.Revision != 2 || record.Value.Password != providerPassword {
				t.Fatal("vault upgrade did not preserve the credential generation and value")
			}
			if _, err := os.Stat(legacyFile); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("published vault retained its old encrypted slot")
			}
		})
	}
}

func runLinuxInteractiveRekey(t *testing.T, root, ref string, revision uint64, oldPassphrase, newPassphrase string, beforeCommit func()) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	master, terminal := openEditorTestTerminal(t)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestLinuxAccountCLIProcess$", "--", "accounts", "setup",
		"--account", ref, "--expected-revision", fmt.Sprint(revision), "--rekey-vault")
	child.Env = append(os.Environ(), "MAILCLI_TEST_ACCOUNT_CHILD=1", "XDG_CONFIG_HOME="+filepath.Join(root, "config"),
		"XDG_DATA_HOME="+filepath.Join(root, "data"), "XDG_STATE_HOME="+filepath.Join(root, "state"))
	child.Stdin = terminal
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var output bytes.Buffer
	child.Stdout = &output
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			cancel()
			if err := child.Wait(); err != nil {
				t.Logf("discarding interrupted rekey fixture: %v", err)
			}
		}
	})
	for index, step := range []struct{ prompt, passphrase string }{
		{"Credential storage: vault\nUnlock the previous vault:\nVault passphrase: ", oldPassphrase},
		{"\nVault passphrase: ", newPassphrase},
		{"\nRepeat vault passphrase: ", newPassphrase},
	} {
		prompt := make([]byte, len(step.prompt))
		if _, err := io.ReadFull(stderr, prompt); err != nil || string(prompt) != step.prompt {
			t.Fatalf("rekey prompt %d differs: %q %v", index+1, prompt, err)
		}
		if index == 2 && beforeCommit != nil {
			beforeCommit()
		}
		if _, err := io.WriteString(master, step.passphrase+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	diagnostics, readErr := io.ReadAll(stderr)
	waitErr := child.Wait()
	if readErr != nil || ctx.Err() != nil || child.ProcessState == nil {
		t.Fatalf("rekey did not complete: %v", errors.Join(readErr, waitErr))
	}
	if beforeCommit != nil {
		if child.ProcessState.ExitCode() != 1 || !bytes.Contains(diagnostics, []byte("account revision changed")) {
			t.Fatalf("old rekey writer did not lose the profile CAS: %v", waitErr)
		}
	} else if waitErr != nil || !strings.Contains(output.String(), "vault_rekeyed") {
		t.Fatalf("rekey failed: %v %s", waitErr, diagnostics)
	}
	for _, secret := range []string{oldPassphrase, newPassphrase} {
		if bytes.Contains(diagnostics, []byte(secret)) || strings.Contains(output.String(), secret) {
			t.Fatal("rekey exposed a passphrase")
		}
	}
}

func linuxSetupTestCA(t *testing.T, root string) (string, []tls.Certificate) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	filename := filepath.Join(root, "test-ca.pem")
	if err := os.WriteFile(filename, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return filename, server.TLS.Certificates
}

func linuxSetupOAuthVault(t *testing.T, root string, smtpPort int, shared, legacy bool) (statepaths.Paths, accounts.Account, credentials.OAuthGrant, string, *credentials.Vault) {
	t.Helper()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"), State: filepath.Join(root, "state", "mailcli")}
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	id, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	smtpSlot := "original-smtp"
	if shared {
		smtpSlot = "original-imap"
	}
	observed := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	readiness := &accounts.Readiness{ObservedAt: observed, IMAP: accounts.LegReadiness{State: accounts.LegReady}, SMTP: accounts.LegReadiness{State: accounts.LegReady}}
	if !legacy {
		readiness.IMAP.ObservedAt, readiness.SMTP.ObservedAt = observed.Add(-time.Hour), observed
	}
	profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: id, Enabled: true, DisplayName: "Local OAuth fixture", PrimarySender: "owner@example.org", SenderAliases: []string{"owner@example.org"},
		CredentialBackend: accounts.CredentialVault, Vault: &accounts.VaultSettings{Mode: accounts.VaultService, Recipient: public}, Readiness: readiness,
		IMAP: &accounts.Endpoint{Host: "127.0.0.1", Port: 1, Username: "reader", TLSMode: accounts.TLSImplicit, AuthMethod: accounts.AuthOAuth, CredentialID: "original-imap"},
		SMTP: &accounts.Endpoint{Host: "127.0.0.1", Port: smtpPort, Username: "sender", TLSMode: accounts.TLSImplicit, AuthMethod: accounts.AuthOAuth, CredentialID: smtpSlot},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	backend := credentials.NewVault(paths, keys)
	grant := credentials.OAuthGrant{Provider: "google", ClientID: "fixture.apps.googleusercontent.com", Issuer: "https://accounts.google.com",
		RefreshToken: "fixture stored rotating grant", Scopes: []string{"https://mail.google.com/"}}
	for _, protocol := range []credentials.Protocol{credentials.IMAP, credentials.SMTP} {
		if protocol == credentials.SMTP && shared {
			continue
		}
		slot, err := credentials.SlotFor(profile, protocol)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Replace(t.Context(), slot, 0, credentials.Value{OAuth: &grant}, false); err != nil {
			t.Fatal(err)
		}
	}
	return paths, profile, grant, private, backend
}

func loadLinuxFixtureProfile(t *testing.T, paths statepaths.Paths, id string) accounts.Account {
	t.Helper()
	catalog, err := accounts.NewStore(paths).Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(id)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func runLinuxAccountFixtureCLI(t *testing.T, root, caPath string, input []byte, secrets []string, exit int, args ...string) envelope {
	t.Helper()
	return runLinuxAccountFixtureCLIWithFault(t, root, caPath, input, secrets, exit, nil, args...)
}

func runLinuxAccountFixtureCLIWithFault(t *testing.T, root, caPath string, input []byte, secrets []string, exit int,
	fault []string, args ...string) envelope {
	t.Helper()
	return runLinuxAccountFixtureCLIFor(t, root, caPath, input, secrets, exit, 12*time.Second, fault, args...)
}

func runLinuxAccountFixtureCLIFor(t *testing.T, root, caPath string, input []byte, secrets []string, exit int,
	timeout time.Duration, fault []string, args ...string) envelope {
	t.Helper()
	return runLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, caPath, input, secrets, exit, timeout, fault, args...)
}

func runLinuxFixtureProcess(t testing.TB, process, root, caPath string, input []byte, secrets []string, exit int,
	timeout time.Duration, fault []string, args ...string) envelope {
	t.Helper()
	decoded, _ := captureLinuxFixtureProcess(t, process, root, caPath, input, secrets, exit, timeout, fault, args...)
	return decoded
}

func captureLinuxFixtureProcess(t testing.TB, process, root, caPath string, input []byte, secrets []string, exit int,
	timeout time.Duration, fault []string, args ...string) (envelope, []byte) {
	t.Helper()
	response, out, _ := measureLinuxFixtureProcess(t, process, root, caPath, input, secrets, exit, timeout, fault, args...)
	return response, out
}

func measureLinuxFixtureProcess(t testing.TB, process, root, caPath string, input []byte, secrets []string, exit int, timeout time.Duration, fault []string, args ...string) (envelope, []byte, *os.ProcessState) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	arguments := append([]string{"-test.run=^" + process + "$", "--"}, args...)
	if binary := os.Getenv("MAILCLI_TEST_MIRROR_BINARY"); process == "TestMirrorCLIProcess" && binary != "" {
		executable, arguments = binary, args
	}
	if len(fault) > 0 {
		arguments = append(append(slices.Clone(fault[1:]), executable), arguments...)
		executable = fault[0]
	}
	child := exec.CommandContext(ctx, executable, arguments...)
	child.Env = append(os.Environ(), "MAILCLI_TEST_ACCOUNT_CHILD=1", "SSL_CERT_FILE="+caPath, "SSL_CERT_DIR="+filepath.Join(root, "no-host-certs"),
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"), "XDG_DATA_HOME="+filepath.Join(root, "data"), "XDG_STATE_HOME="+filepath.Join(root, "state"),
		"XDG_CACHE_HOME="+filepath.Join(root, "cache"))
	child.Stdin = bytes.NewReader(input)
	for _, secret := range secrets {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := reader.Close(); err != nil {
				t.Error(err)
			}
		}()
		_, writeErr := io.WriteString(writer, secret+"\n")
		if err := errors.Join(writeErr, writer.Close()); err != nil {
			t.Fatal(err)
		}
		child.ExtraFiles = append(child.ExtraFiles, reader)
	}
	var diagnostics bytes.Buffer
	child.Stderr = &diagnostics
	out, err := child.Output()
	for _, secret := range secrets {
		if bytes.Contains(out, []byte(secret)) || strings.Contains(diagnostics.String(), secret) {
			t.Fatal("CLI exposed a protected value")
		}
	}
	if len(fault) > 0 {
		if err == nil || ctx.Err() != nil || len(out) != 0 {
			t.Fatalf("injected process loss did not terminate the CLI before output: %v", err)
		}
		return envelope{}, nil, child.ProcessState
	}
	if child.ProcessState == nil || child.ProcessState.ExitCode() != exit {
		t.Fatalf("CLI exit differs: %v; stdout=%s; stderr=%s", err, out, &diagnostics)
	}
	var decoded envelope
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("CLI did not emit one JSON envelope: %v", err)
	}
	return decoded, out, child.ProcessState
}

func TestLinuxAccountCLIProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_ACCOUNT_CHILD") != "1" {
		return
	}
	if os.Getenv("MAILCLI_TEST_ACCOUNT_CRASH") == "1" {
		// strace counts injected syscall occurrences per OS thread.
		runtime.LockOSThread()
	}
	index := slices.Index(os.Args, "--")
	if index < 0 {
		t.Fatal("fixture command delimiter missing")
	}
	ctx, closeCredentials := WithLinuxCredentialScope(context.Background())
	code := Run(ctx, nil, os.Args[index+1:], os.Stdout, os.Stderr)
	if err := closeCredentials(); err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}

func assertLinuxFixtureVault(t *testing.T, root, ref, private, public, imapPassword string) {
	t.Helper()
	ctx := context.Background()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")}
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	account, err := mailref.DecodeAccount(ref)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(account.AccountID)
	if err != nil || linuxProfileSharesCredential(profile) {
		t.Fatal("SMTP forget did not preserve and separate the IMAP binding")
	}
	keys, err := credentials.RecipientKeys(private, public)
	if err != nil {
		t.Fatal("reopen fixture vault key")
	}
	vault := credentials.NewVault(paths, keys)
	imap, err := credentials.Resolve(ctx, vault, profile, credentials.IMAP, false, false)
	if err != nil || imap.Value.Password != imapPassword {
		t.Fatal("SMTP forget damaged the independent IMAP access")
	}
	if _, err := credentials.Resolve(ctx, vault, profile, credentials.SMTP, false, false); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatal("SMTP forget left a usable SMTP credential")
	}
}

func linuxSetupMailPeer(t *testing.T, certificates []tls.Certificate, connections int, observe func(net.Conn) error) (int, <-chan error) {
	t.Helper()
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: certificates})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	result := make(chan error, 1)
	go func() {
		for range connections {
			conn, err := listener.Accept()
			if err != nil {
				result <- err
				return
			}
			err = conn.SetDeadline(time.Now().Add(12 * time.Second))
			if err == nil {
				err = observe(conn)
			}
			closeErr := conn.Close()
			if errors.Is(closeErr, net.ErrClosed) {
				closeErr = nil
			}
			if err := errors.Join(err, closeErr); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	return listener.Addr().(*net.TCPAddr).Port, result
}

func observeLinuxSetupIMAP(conn net.Conn, password string) error {
	if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] ready\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	tag, command, found := strings.Cut(strings.TrimSpace(line), " ")
	if err != nil || !found || command != `LOGIN "reader" "`+password+`"` {
		return errors.New("IMAP peer did not see the expected separate credential")
	}
	if _, err := fmt.Fprintf(conn, "%s OK [CAPABILITY IMAP4rev1] authenticated\r\n", tag); err != nil {
		return err
	}
	line, err = reader.ReadString('\n')
	if err != nil || !strings.HasSuffix(strings.TrimSpace(line), " LOGOUT") {
		return errors.New("IMAP probe did not log out after authentication")
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected post-logout IMAP probe operation")
	}
	return nil
}

func observeLinuxSetupSMTP(conn net.Conn, password string, deny bool) error {
	reader := bufio.NewReader(conn)
	for _, pair := range []struct{ reply, command string }{
		{"220 fixture ESMTP ready", "EHLO [127.0.0.1]"},
		{"250-fixture\r\n250 AUTH PLAIN", "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00sender\x00"+password))},
	} {
		if _, err := io.WriteString(conn, pair.reply+"\r\n"); err != nil {
			return err
		}
		line, err := reader.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != pair.command {
			return errors.New("SMTP peer received the wrong command or credential during the probe")
		}
	}
	response := "235 2.7.0 Authenticated\r\n"
	if deny {
		response = "535 5.7.139 SMTP authentication is disabled\r\n"
	}
	if _, err := io.WriteString(conn, response); err != nil {
		return err
	}
	line, err := reader.ReadString('\n')
	if deny && err == nil && strings.TrimSpace(line) == "*" {
		if _, err := io.WriteString(conn, "501 authentication canceled\r\n"); err != nil {
			return err
		}
		line, err = reader.ReadString('\n')
	}
	if err != nil || strings.TrimSpace(line) != "QUIT" {
		return errors.New("SMTP probe did not terminate without submitting mail")
	}
	_, err = io.WriteString(conn, "221 closing\r\n")
	return err
}
