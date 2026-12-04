//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func TestLinuxVaultServiceKeyProvisioningUsesProtectedFile(t *testing.T) {
	root := t.TempDir()
	privateDirectory := filepath.Join(root, "keys")
	if err := os.Mkdir(privateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	identityFile := filepath.Join(privateDirectory, "generated.agekey")
	manifest, outputs := fixtureOutputContracts(t)
	generated, payload := captureLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, "", nil, nil, 0,
		12*time.Second, nil, "vault", "generate-service-key", "--output", identityFile, "--json")
	validateCommandFixture(t, payload, manifest, outputs)
	result := generated.Data.Vault
	if result == nil || result.State != "created" || result.IdentityPath != identityFile || !strings.HasPrefix(result.Recipient, "age1") {
		t.Fatal("service key generation did not return the public provisioning result")
	}
	info, err := os.Stat(identityFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal("generated identity is not owner-private")
	}
	private, err := os.ReadFile(identityFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(private)
	secret := strings.TrimSuffix(string(private), "\n")
	if bytes.Contains(payload, []byte(secret)) {
		t.Fatal("service identity was exposed in JSON")
	}
	if _, err := credentials.RecipientKeys(secret, result.Recipient); err != nil {
		t.Fatal("generated private service identity does not match its public recipient")
	}
	collision := runLinuxAccountFixtureCLI(t, root, "", nil, nil, 2,
		"vault", "generate-service-key", "--output", identityFile, "--json")
	original, err := os.ReadFile(identityFile)
	defer clear(original)
	if err != nil || collision.Error == nil || collision.Error.Code != "invalid_argument" ||
		!strings.Contains(collision.Error.Message, "output already exists") || !bytes.Equal(private, original) {
		t.Fatal("generation over an existing path changed the original identity")
	}

	const password = "fixture password protected by generated service identity"
	ca, certificate := linuxSetupTestCA(t, root)
	port, peer := linuxSetupMailPeer(t, certificate, 1, func(connection net.Conn) error {
		return observeLinuxSetupIMAP(connection, password)
	})
	input, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "fixture@example.org",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}})
	if err != nil {
		t.Fatal(err)
	}
	provisioned := runLinuxAccountFixtureCLI(t, root, ca, input, []string{secret, password}, 0, "accounts", "setup", "--input", "-",
		"--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", result.Recipient, "--unlock-fd", "3", "--credential-fd", "4", "--json")
	if provisioned.Data.AccountChange == nil || provisioned.Data.AccountChange.Committed == nil || !*provisioned.Data.AccountChange.Committed {
		t.Fatal("separate setup process did not provision a vault with the generated identity")
	}
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
}

func TestLinuxVaultScopedUnlockAndExpiry(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_VAULT_KEYRING") != "1" {
		t.Skip("requires independent keyrings on an explicitly selected Linux fixture host")
	}
	keyctl, err := exec.LookPath("keyctl")
	if err != nil {
		t.Fatal(err)
	}
	if err := credentials.InspectVaultUnlockScope(credentials.VaultUnlockSession); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	paths, profile, ref, caPath, peer := prepareLinuxScopedVaultFixture(t, root, 2)
	const passphrase = vaultScopeFixturePassphrase
	const password = vaultScopeFixturePassword
	manifest, outputs := fixtureOutputContracts(t)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for _, scope := range []credentials.VaultUnlockScope{credentials.VaultUnlockSession, credentials.VaultUnlockUser} {
			if err := credentials.LockCachedInteractiveVault(cleanup, paths, profile, scope); err != nil {
				t.Error(err)
			}
		}
	})
	probe := func(scope string, anotherSession, wantAccess bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
		defer cancel()
		launcher := []string(nil)
		if anotherSession {
			launcher = []string{keyctl, "session", "-"}
		}
		child := linuxVaultFixtureCommand(t, ctx, root, caPath, scope, launcher, "doctor", "--live", "--account", ref, "--json")
		var diagnostics bytes.Buffer
		child.Stderr = &diagnostics
		output, err := child.Output()
		if ctx.Err() != nil || child.ProcessState == nil || (child.ProcessState.ExitCode() == 0) != wantAccess {
			t.Fatalf("unexpected live doctor result: %v", err)
		}
		for _, secret := range []string{passphrase, password} {
			if bytes.Contains(output, []byte(secret)) || strings.Contains(diagnostics.String(), secret) {
				t.Fatal("live vault probe exposed a protected value")
			}
		}
		var result envelope
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		for _, check := range result.Data.Checks {
			if !strings.HasSuffix(check.Name, "/imap") {
				continue
			}
			if wantAccess && check.Status == "pass" || !wantAccess && check.Code == linuxCredentialUnlockRequiredCode {
				return
			}
		}
		t.Fatal("live doctor did not report the expected credential scope")
	}
	lock := func(scope string) {
		t.Helper()
		result, payload := captureLinuxFixtureProcess(t, "TestLinuxAccountCLIProcess", root, caPath, nil, nil, 0, 12*time.Second, nil,
			"vault", "lock", "--account", ref, "--scope", scope, "--json")
		validateCommandFixture(t, payload, manifest, outputs)
		if result.Data.Vault == nil || result.Data.Vault.State != "locked" || result.Data.Vault.Scope != scope {
			t.Fatal("lock did not report its selected scope")
		}
	}
	payload := unlockLinuxVaultFixture(t, root, caPath, ref, "session", "30s", passphrase)
	validateCommandFixture(t, payload, manifest, outputs)
	probe("", false, true)
	probe("", true, false)
	lock("session")
	probe("", false, false)

	unlockLinuxVaultFixture(t, root, caPath, ref, "user", "30s", passphrase)
	probe("", true, false)
	probe("user", true, true)
	lock("user")
	probe("user", true, false)

	unlockLinuxVaultFixture(t, root, caPath, ref, "session", "1s", passphrase)
	deadline, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := credentials.OpenCachedInteractiveVault(deadline, paths, profile, credentials.VaultUnlockSession)
		if errors.Is(err, credentials.ErrUnlockRequired) {
			break
		}
		if err != nil {
			t.Fatalf("observe expiry: %v", err)
		}
		select {
		case <-deadline.Done():
			t.Fatal("the kernel did not expire the cached identity")
		case <-ticker.C:
		}
	}
	probe("", false, false)
	if err := <-peer; err != nil {
		t.Fatal(err)
	}
	unlockLinuxVaultFixture(t, root, caPath, ref, "session", "30s", passphrase)
	vault, err := credentials.OpenInteractiveVault(t.Context(), paths, profile, []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.RewrapIdentity(t.Context(), []byte("fixture changed keyring envelope passphrase")); err != nil {
		t.Fatal(err)
	}
	if _, err := credentials.OpenCachedInteractiveVault(t.Context(), paths, profile, credentials.VaultUnlockSession); !errors.Is(err, credentials.ErrUnlockRequired) {
		t.Fatalf("rewrapped envelope retained its old cached authority: %v", err)
	}
	lock("session")
}

const (
	vaultScopeFixturePassphrase = "fixture passphrase for kernel keyring scopes"
	vaultScopeFixturePassword   = "fixture mail password for scoped unlock"
)

func TestLinuxVaultSSHFixtureProcess(t *testing.T) {
	root := os.Getenv("MAILCLI_TEST_VAULT_SSH_ROOT")
	if root == "" {
		return
	}
	_, _, ref, caPath, peer := prepareLinuxScopedVaultFixture(t, root, 2)
	file, err := os.OpenFile(filepath.Join(root, "fixture-ready.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := json.NewEncoder(file).Encode(struct {
		Account string `json:"account"`
		CAPath  string `json:"ca_path"`
	}{Account: ref, CAPath: caPath})
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	select {
	case err := <-peer:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("independent SSH and tmux TLS probes did not both complete")
	}
}

func prepareLinuxScopedVaultFixture(t *testing.T, root string, connections int) (statepaths.Paths, accounts.Account, string, string, <-chan error) {
	t.Helper()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"), State: filepath.Join(root, "state", "mailcli")}
	caPath, certificate := linuxSetupTestCA(t, root)
	port, peer := linuxSetupMailPeer(t, certificate, connections, func(connection net.Conn) error {
		return observeLinuxSetupIMAP(connection, vaultScopeFixturePassword)
	})
	profile := accounts.Account{ID: "11111111-1111-4111-8111-111111111111", Enabled: true, DisplayName: "Scoped vault fixture",
		PrimarySender: "fixture@example.org", SenderAliases: []string{"fixture@example.org"}, CredentialBackend: accounts.CredentialVault,
		IMAP: &accounts.Endpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit,
			AuthMethod: accounts.AuthPassword, CredentialID: "imap"}}
	backend, settings, err := credentials.PrepareInteractiveVault(t.Context(), paths, profile.ID, []byte(vaultScopeFixturePassphrase))
	if err != nil {
		t.Fatal(err)
	}
	profile.Vault = &settings
	slot, err := credentials.SlotFor(profile, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	if published, err := backend.PublishPreparedIdentity(t.Context()); err != nil || !published {
		t.Fatalf("publish the fixture identity: %v", err)
	}
	if _, err := backend.Replace(t.Context(), slot, 0, credentials.Value{Password: vaultScopeFixturePassword}, false); err != nil {
		t.Fatal(err)
	}
	profile, err = accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	return paths, profile, ref, caPath, peer
}

func unlockLinuxVaultFixture(t *testing.T, root, caPath, ref, scope, ttl, passphrase string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := linuxVaultFixtureCommand(t, ctx, root, caPath, "", nil, "vault", "unlock", "--account", ref,
		"--scope", scope, "--ttl", ttl, "--json")
	master, terminal := openEditorTestTerminal(t)
	child.Stdin = terminal
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	stderr, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	child.Stdout = &output
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if child.ProcessState == nil {
			cancel()
			if err := child.Wait(); err != nil {
				t.Logf("discarding interrupted unlock fixture: %v", err)
			}
		}
	})
	prompt := make([]byte, len("Vault passphrase: "))
	if _, err := io.ReadFull(stderr, prompt); err != nil || string(prompt) != "Vault passphrase: " {
		t.Fatalf("unlock did not present its protected prompt: %v", err)
	}
	if _, err := io.WriteString(master, passphrase+"\n"); err != nil {
		t.Fatal(err)
	}
	diagnostics, readErr := io.ReadAll(stderr)
	waitErr := child.Wait()
	if bytes.Contains(diagnostics, []byte(passphrase)) || strings.Contains(output.String(), passphrase) {
		t.Fatal("vault unlock exposed its passphrase")
	}
	if err := errors.Join(readErr, waitErr); err != nil {
		t.Fatalf("vault unlock failed: %v %s", err, diagnostics)
	}
	var result envelope
	if err := json.Unmarshal(output.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Data.Vault == nil || result.Data.Vault.State != "unlocked" || result.Data.Vault.Scope != scope || result.Data.Vault.TTLSeconds == 0 {
		t.Fatal("vault unlock did not report its scope and finite TTL")
	}
	return output.Bytes()
}

func linuxVaultFixtureCommand(t *testing.T, ctx context.Context, root, ca, scope string, launcher []string, args ...string) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	argv := append([]string{"-test.run=^TestMirrorCLIProcess$", "--"}, args...)
	if len(launcher) != 0 {
		argv = append(append(append([]string(nil), launcher[1:]...), executable), argv...)
		executable = launcher[0]
	}
	child := exec.CommandContext(ctx, executable, argv...)
	child.Env = append(os.Environ(), "MAILCLI_TEST_ACCOUNT_CHILD=1", "SSL_CERT_FILE="+ca,
		"SSL_CERT_DIR="+filepath.Join(root, "no-host-certs"), "MAILCLI_VAULT_SCOPE="+scope,
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"), "XDG_DATA_HOME="+filepath.Join(root, "data"),
		"XDG_STATE_HOME="+filepath.Join(root, "state"), "XDG_CACHE_HOME="+filepath.Join(root, "cache"))
	return child
}
