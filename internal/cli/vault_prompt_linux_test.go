package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

type vaultPromptCapture chan string

func (capture vaultPromptCapture) Write(payload []byte) (int, error) {
	capture <- string(payload)
	return len(payload), nil
}

func TestVaultPTYConfirmationAndRestoration(t *testing.T) {
	for _, test := range []struct {
		name     string
		first    string
		repeated string
		cancel   bool
	}{
		{"matching", " vault phrase ", " vault phrase ", false},
		{"mismatch", " vault phrase ", "vault phrase", false},
		{"oversized", strings.Repeat("x", maximumVaultTerminalPassphraseBytes+1), "", false},
		{"canceled", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			master, terminal := openEditorTestTerminal(t)
			original, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			diagnostics := make(vaultPromptCapture, 8)
			result := make(chan error, 1)
			go func() {
				passphrase, err := readVaultPassphraseFromTerminal(ctx, terminal, diagnostics, true)
				clear(passphrase)
				result <- err
			}()
			select {
			case prompt := <-diagnostics:
				if prompt != "Vault passphrase: " {
					t.Fatalf("unexpected first prompt: %q", prompt)
				}
			case <-ctx.Done():
				t.Fatal("vault did not prompt")
			}
			noEcho, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
			if err != nil || noEcho.Lflag&unix.ECHO != 0 {
				t.Fatalf("terminal echo stayed enabled: %v", err)
			}
			if test.cancel {
				cancel()
			} else {
				if _, err := io.WriteString(master, test.first+"\n"+test.repeated+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			err = <-result
			if (test.name == "matching" && err != nil) || (test.name != "matching" && err == nil) ||
				(test.cancel && !errors.Is(err, context.Canceled)) {
				t.Fatalf("confirmation outcome: %v", err)
			}
			restored, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
			if err != nil || *restored != *original {
				t.Fatalf("terminal settings were not restored: %v", err)
			}
			close(diagnostics)
			for output := range diagnostics {
				if output != "\n" && output != "Repeat vault passphrase: " {
					t.Fatal("unexpected vault diagnostic")
				}
			}
		})
	}
}

func TestVaultTTYCannotPromptInHeadlessProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestVaultWithoutTTYProcess$")
	child.Env = append(os.Environ(), "MAILCLI_TEST_VAULT_WITHOUT_TTY=1")
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("headless vault input: %v\n%s", err, output)
	}
}

func TestVaultWithoutTTYProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_VAULT_WITHOUT_TTY") != "1" {
		return
	}
	if _, err := readInteractiveVaultKeys(context.Background(), false); !errors.Is(err, credentials.ErrUnlockRequired) {
		t.Fatalf("headless vault did not return unlock-required: %v", err)
	}
}

func TestVaultPTYProvisionAndRestartAuthenticatesIMAP(t *testing.T) {
	const password = "fixture credential only from the protected PTY"
	const passphrase = " fixture phrase only from the protected PTY "
	root := t.TempDir()
	cert := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(cert.Close)
	if err := os.WriteFile(filepath.Join(root, "loopback.pem"), pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: cert.Certificate().Raw,
	}), 0o600); err != nil {
		t.Fatal(err)
	}
	peer, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: cert.TLS.Certificates})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := peer.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	serverResult := make(chan error, 1)
	go func() { serverResult <- verifyVaultFixtureIMAP(ctx, peer, password) }()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []struct {
		name    string
		prompts []string
		inputs  []string
	}{
		{"provision", []string{"Provider password: ", "\nVault passphrase: ", "\nRepeat vault passphrase: "}, []string{password, passphrase, passphrase}},
		{"authenticate", []string{"Vault passphrase: "}, []string{passphrase}},
	} {
		master, terminal := openEditorTestTerminal(t)
		child := exec.CommandContext(ctx, executable, "-test.run=^TestVaultProvisionAndAuthenticateProcess$")
		child.Env = []string{"PATH=", "MAILCLI_TEST_VAULT_STAGE=" + stage.name, "MAILCLI_TEST_VAULT_ROOT=" + root,
			"MAILCLI_TEST_VAULT_PORT=" + strconv.Itoa(peer.Addr().(*net.TCPAddr).Port)}
		child.Stdin = terminal
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		var output bytes.Buffer
		child.Stdout = &output
		diagnostics, err := child.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if child.ProcessState == nil {
				if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					t.Error(err)
				}
				if err := child.Wait(); err != nil {
					t.Logf("discarding vault fixture process: %v", err)
				}
			}
		})
		for index, prompt := range stage.prompts {
			line := make([]byte, len(prompt))
			if _, err := io.ReadFull(diagnostics, line); err != nil || string(line) != prompt {
				t.Fatalf("%s did not present its expected prompt %d: %v", stage.name, index, err)
			}
			termios, err := unix.IoctlGetTermios(int(terminal.Fd()), unix.TCGETS)
			if err != nil || termios.Lflag&unix.ECHO != 0 {
				t.Fatalf("%s prompted with echo active: %v", stage.name, err)
			}
			if _, err := io.WriteString(master, stage.inputs[index]+"\n"); err != nil {
				t.Fatal(err)
			}
		}
		tail, readErr := io.ReadAll(diagnostics)
		waitErr := child.Wait()
		if strings.Contains(output.String(), password) || strings.Contains(output.String(), passphrase) ||
			bytes.Contains(tail, []byte(password)) || bytes.Contains(tail, []byte(passphrase)) {
			t.Fatalf("%s exposed a fixture secret in process output", stage.name)
		}
		if readErr != nil || waitErr != nil {
			t.Fatalf("%s process failed: %v; stdout=%s stderr=%s", stage.name, errors.Join(readErr, waitErr), &output, tail)
		}
	}
	select {
	case err := <-serverResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("no independently verified login and status query")
	}
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path)
		if bytes.Contains(contents, []byte(password)) || bytes.Contains(contents, []byte(passphrase)) {
			return errors.New("fixture secret found in a durable file")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestVaultProvisionAndAuthenticateProcess(t *testing.T) {
	stage := os.Getenv("MAILCLI_TEST_VAULT_STAGE")
	if stage == "" {
		return
	}
	port, err := strconv.Atoi(os.Getenv("MAILCLI_TEST_VAULT_PORT"))
	if err != nil {
		t.Fatal(err)
	}
	root := os.Getenv("MAILCLI_TEST_VAULT_ROOT")
	account := accounts.Account{
		ID: "11111111-1111-4111-8111-111111111111", Enabled: true,
		DisplayName: "Vault fixture", PrimarySender: "fixture@example.org", SenderAliases: []string{"fixture@example.org"},
		IMAP: &accounts.Endpoint{Host: "127.0.0.1", Port: port, TLSMode: accounts.TLSImplicit,
			Username: "fixture-user", AuthMethod: accounts.AuthPassword, CredentialID: "fixture-slot"},
	}
	slot, err := credentials.SlotFor(account, credentials.IMAP)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var password string
	if stage == "provision" {
		password, err = readPasswordLine(ctx, "Provider password: ")
		if err != nil {
			t.Fatal(err)
		}
	}
	keys, err := readInteractiveVaultKeys(ctx, stage == "provision")
	if err != nil {
		t.Fatal(err)
	}
	vault := credentials.NewVault(statepaths.Paths{Data: filepath.Join(root, "data")}, keys)
	if stage == "provision" {
		if record, err := vault.Replace(ctx, slot, 0, credentials.Value{Password: password}, true); err != nil || record.Revision != 1 {
			t.Fatalf("create vault slot: revision=%d error=%v", record.Revision, err)
		}
		return
	}
	record, err := vault.Read(ctx, slot, true)
	if err != nil || record.Revision != 1 {
		t.Fatalf("reopen vault slot: revision=%d error=%v", record.Revision, err)
	}
	certificate, err := os.ReadFile(filepath.Join(root, "loopback.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certificate) {
		t.Fatal("load controlled peer CA")
	}
	client := imapclient.New()
	client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	status, err := client.CheckStatus(ctx, transport.ImapConfig{Host: account.IMAP.Host, Port: port,
		Username: account.IMAP.Username, Password: record.Value.Password}, "INBOX")
	if err != nil || status.UIDValidity != 37 || status.Messages != 1 {
		t.Fatalf("check authenticated mailbox status: %+v, %v", status, err)
	}
}

func verifyVaultFixtureIMAP(ctx context.Context, listener net.Listener, password string) (resultErr error) {
	conn, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] ready\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(conn)
	for _, exchange := range []struct{ command, response string }{
		{`LOGIN "fixture-user" "` + password + `"`, "OK [CAPABILITY IMAP4rev1] authenticated"},
		{`STATUS "INBOX" (MESSAGES UNSEEN UIDNEXT UIDVALIDITY)`, "OK status complete"},
	} {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		tag, command, found := strings.Cut(strings.TrimSuffix(line, "\r\n"), " ")
		if !found || command != exchange.command {
			return errors.New("TLS mail peer received an unexpected or unauthenticated request")
		}
		if strings.HasPrefix(command, "STATUS") {
			if _, err := io.WriteString(conn, "* STATUS INBOX (MESSAGES 1 UNSEEN 1 UIDNEXT 2 UIDVALIDITY 37)\r\n"); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(conn, "%s %s\r\n", tag, exchange.response); err != nil {
			return err
		}
	}
	logout, err := reader.ReadString('\n')
	_, command, found := strings.Cut(strings.TrimSuffix(logout, "\r\n"), " ")
	if err != nil || !found || command != "LOGOUT" {
		return errors.New("TLS mail peer did not observe the final logout")
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		return errors.New("TLS mail peer did not observe a clean close after the status query")
	}
	return nil
}
