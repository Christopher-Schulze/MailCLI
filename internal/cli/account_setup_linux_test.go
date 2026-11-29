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
	port, peer := linuxSetupMailPeer(t, cert.TLS.Certificates, 3, func(conn net.Conn) error { return observeLinuxSetupIMAP(conn, password) })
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
		args := []string{"accounts", "setup", "--credential-store", string(step.backend), "--json"}
		if index != 0 {
			args = append(args, "--account", ref, "--expected-revision", fmt.Sprint(index))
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

func runLinuxFixtureProcess(t *testing.T, process, root, caPath string, input []byte, secrets []string, exit int,
	timeout time.Duration, fault []string, args ...string) envelope {
	t.Helper()
	decoded, _ := captureLinuxFixtureProcess(t, process, root, caPath, input, secrets, exit, timeout, fault, args...)
	return decoded
}

func captureLinuxFixtureProcess(t *testing.T, process, root, caPath string, input []byte, secrets []string, exit int,
	timeout time.Duration, fault []string, args ...string) (envelope, []byte) {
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
		return envelope{}, nil
	}
	if child.ProcessState == nil || child.ProcessState.ExitCode() != exit {
		t.Fatalf("CLI exit differs: %v; stdout=%s; stderr=%s", err, out, &diagnostics)
	}
	var decoded envelope
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("CLI did not emit one JSON envelope: %v", err)
	}
	return decoded, out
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
		{"220 fixture ESMTP ready", "EHLO localhost"},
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
