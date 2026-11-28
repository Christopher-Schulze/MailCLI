package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/statepaths"
)

func TestLinuxAccountProfileSwitchSurvivesProcessLoss(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_ACCOUNT_CRASH") != "1" {
		t.Skip("requires the native syscall-tracing fixture")
	}
	tracer, err := exec.LookPath("strace")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name         string
		injection    string
		syscall      string
		traceAnchor  string
		wantRevision uint64
	}{
		{"before profile rename", "renameat:error=EIO:signal=SIGKILL:when=2", "renameat(", `"accounts.json"`, 1},
		{"after profile rename", "fsync:error=EIO:signal=SIGKILL:when=4", "fsync(", "/config/mailcli>", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			const password = "fixture value for interrupted account setup"
			root := t.TempDir()
			cert := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(cert.Close)
			caPath := filepath.Join(root, "test-ca.pem")
			if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			port, peer := linuxSetupMailPeer(t, cert.TLS.Certificates, 2, func(conn net.Conn) error { return observeLinuxSetupIMAP(conn, password) })
			public, private, err := credentials.GenerateServiceKey()
			if err != nil {
				t.Fatal(err)
			}
			document := linuxSetupDocument{SchemaVersion: 1, PrimarySender: "fixture@example.org",
				IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}}
			input, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			created := runLinuxAccountFixtureCLI(t, root, caPath, input, []string{private, password}, 0,
				"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service",
				"--vault-recipient", public, "--unlock-fd", "3", "--credential-fd", "4", "--json")
			if created.Data.AccountChange == nil || created.Data.AccountChange.Revision != 1 {
				t.Fatal("initial profile did not commit")
			}
			ref := created.Data.AccountChange.Ref
			paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")}
			store := accounts.NewStore(paths)
			ctx := context.Background()
			before, err := store.Load(ctx)
			if err != nil || len(before.Accounts) != 1 {
				t.Fatal("initial profile could not be independently read")
			}
			tracePath := filepath.Join(root, "publish.trace")
			fault := []string{tracer, "-f", "-yy", "-s", "256", "-e", "trace=fsync,renameat", "-e", "inject=" + test.injection, "-o", tracePath, "--"}
			runLinuxAccountFixtureCLIWithFault(t, root, caPath, nil, []string{private}, -1, fault,
				"accounts", "setup", "--account", ref, "--expected-revision", "1", "--unlock-fd", "3", "--json")
			trace, err := os.ReadFile(tracePath)
			if err != nil {
				t.Fatal(err)
			}
			interrupted, renameCompleted := false, false
			for line := range strings.SplitSeq(string(trace), "\n") {
				interrupted = interrupted || strings.Contains(line, test.syscall) && strings.Contains(line, test.traceAnchor) &&
					(strings.Contains(line, "= ?") || strings.Contains(line, "<unfinished ...>") || strings.Contains(line, "INJECTED"))
				renameCompleted = renameCompleted || strings.Contains(line, `"accounts.json") = 0`)
			}
			if !interrupted || renameCompleted != (test.wantRevision == 2) || !strings.Contains(string(trace), "killed by SIGKILL") {
				t.Fatalf("fault did not hit the intended publication boundary: %s", trace)
			}
			listed := runLinuxAccountFixtureCLI(t, root, caPath, nil, nil, 0, "accounts", "list", "--json")
			if listed.Data.Accounts == nil || len(*listed.Data.Accounts) != 1 {
				t.Fatal("fresh CLI process did not see the retained profile")
			}
			current := (*listed.Data.Accounts)[0]
			if current.Ref != ref || current.Linux == nil || current.Linux.Revision != test.wantRevision {
				t.Fatalf("fresh process did not observe revision %d", test.wantRevision)
			}
			after, err := store.Load(ctx)
			if err != nil || len(after.Accounts) != 1 {
				t.Fatal("retained profile could not be independently read")
			}
			sameSlot := after.Accounts[0].IMAP.CredentialID == before.Accounts[0].IMAP.CredentialID
			if sameSlot != (test.wantRevision == 1) {
				t.Fatal("retained profile selected the wrong credential slot")
			}
			keys, err := credentials.RecipientKeys(private, public)
			if err != nil {
				t.Fatal("reopen independent vault identity")
			}
			vault := credentials.NewVault(paths, keys)
			for _, profile := range []accounts.Account{before.Accounts[0], after.Accounts[0]} {
				record, err := credentials.Resolve(ctx, vault, profile, credentials.IMAP, false, false)
				if err != nil || record.Value.Password != password {
					t.Fatal("phase interruption lost the known old or active credential")
				}
			}
			if err := <-peer; err != nil {
				t.Fatal(err)
			}
		})
	}
}
