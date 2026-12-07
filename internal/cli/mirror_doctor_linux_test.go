//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailstore"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
	"mailcli/internal/transport/smtpclient"
)

func TestLinuxDoctorLiveProbeInterruption(t *testing.T) {
	imap := imapclient.New()
	t.Cleanup(func() {
		if err := imap.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range interruptedDoctorContexts(t) {
		imapCode, detail := transport.CodeIMAPTimeout, "Check connectivity"
		if tc.ctx.Err() == context.Canceled {
			imapCode, detail = transport.CodeIMAPCanceled, "was canceled"
		}
		for _, probe := range []struct {
			err  error
			code string
		}{
			{imap.Probe(tc.ctx, transport.ImapConfig{Host: "127.0.0.1", Port: 993, Username: "reader", Password: "fixture"}), imapCode},
			{smtpclient.New().Probe(tc.ctx, transport.SubmitConfig{Host: "127.0.0.1", Port: 587, Username: "reader", Password: "fixture"}), transport.CodeSMTPTimeout},
		} {
			check := linuxLiveCheck("live", probe.err)
			if check.Status != "fail" || check.Code != probe.code || !strings.Contains(check.Detail, detail) {
				t.Fatalf("probe %v: %+v", probe.err, check)
			}
		}
	}
}

func setLinuxDoctorTestPaths(t *testing.T) statepaths.Paths {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestLinuxDoctorLocalInterruption(t *testing.T) {
	paths := setLinuxDoctorTestPaths(t)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	profile := accounts.Account{
		ID: "CCCCCCCC-CCCC-4CCC-8CCC-CCCCCCCCCCCC", Enabled: true, DisplayName: "Reader",
		PrimarySender: "reader@example.org", SenderAliases: []string{"reader@example.org"},
		CredentialBackend: accounts.CredentialVault, Vault: &accounts.VaultSettings{Mode: accounts.VaultInteractive},
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "imap"},
	}
	if check := localLinuxCredentialChecks(t.Context(), paths, profile, "")[0]; check.Code != "account_credential_missing" {
		t.Fatalf("absent vault slot: %+v", check)
	}
	for _, tc := range interruptedDoctorContexts(t) {
		checks, _, _ := linuxDoctorLocal(tc.ctx, "")
		last := checks[len(checks)-1]
		if last.Name != "restore" || last.Status != "fail" || last.Code != tc.code || !strings.Contains(last.Detail, "interrupted") {
			t.Fatalf("local restore: %+v", checks)
		}
		if mail.IsHealthy(mail.DiagnosticReport{Checks: checks}) {
			t.Fatalf("interrupted doctor reported healthy: %+v", checks)
		}
		if check := inspectLinuxSendClaims(tc.ctx, paths); check.Status != "fail" || check.Code != tc.code || !strings.Contains(check.Detail, "interrupted") {
			t.Fatalf("opening drafts: %+v", check)
		}
		for _, vault := range []accounts.VaultSettings{
			{Mode: accounts.VaultInteractive},
			{Mode: accounts.VaultInteractive, IdentityID: "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA", Recipient: identity.Recipient().String()},
		} {
			profile.Vault = &vault
			cred := localLinuxCredentialChecks(tc.ctx, paths, profile, "")
			if cred[0].Status != "fail" || cred[0].Code != tc.code || !strings.Contains(cred[0].Detail, "interrupted") || cred[1].Status != "skip" {
				t.Fatalf("vault identity %q: %+v", vault.IdentityID, cred)
			}
		}
	}
}

func TestLinuxDoctorInterruptedDraftScan(t *testing.T) {
	paths := statepaths.Paths{Data: t.TempDir()}
	dir := filepath.Join(paths.Data, "drafts")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 129 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("draft_%d.send-claim", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if check := inspectLinuxSendClaims(t.Context(), paths); check.Status != "warn" || !strings.Contains(check.Detail, "129 active") {
		t.Fatalf("complete scan: %+v", check)
	}
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	check := scanLinuxSendClaims(ctx, func(n int) ([]os.DirEntry, error) {
		if ctx.Err() != nil {
			t.Fatal("read continued after cancellation")
		}
		entries, err := f.ReadDir(n)
		if len(entries) != 128 || err != nil {
			t.Fatalf("unexpected first read: %d, %v", len(entries), err)
		}
		cancel()
		return entries, nil
	}, mail.Check{Name: "draft_claims"})
	if check.Code != "operation_canceled" || check.Status != "fail" || !strings.Contains(check.Detail, "Retry doctor") {
		t.Fatalf("incomplete scan: %+v", check)
	}
}

func TestLinuxDoctorLiveInterruptedBeforeAccount(t *testing.T) {
	paths := setLinuxDoctorTestPaths(t)
	endpoint := &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit,
		Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "imap"}
	enabled := accounts.Account{ID: "CCCCCCCC-CCCC-4CCC-8CCC-CCCCCCCCCCCC", Enabled: true, IMAP: endpoint}
	disabled := accounts.Account{ID: "DDDDDDDD-DDDD-4DDD-8DDD-DDDDDDDDDDDD", IMAP: endpoint}
	for _, tc := range interruptedDoctorContexts(t) {
		checks := linuxDoctorLive(tc.ctx, paths, []accounts.Account{enabled, disabled}, -1, false)
		if len(checks) != 2 {
			t.Fatalf("expected one check per account: %+v", checks)
		}
		if checks[0].Status != "fail" || checks[0].Code != tc.code || !strings.Contains(checks[0].Detail, "Retry doctor") {
			t.Fatalf("interrupted live account: %+v", checks[0])
		}
		if checks[1].Status != "skip" || checks[1].Code != "" {
			t.Fatalf("disabled live account: %+v", checks[1])
		}
	}
}

// TestLinuxDoctorAccountsHaveOwnBudgets probes three accounts, the first of
// which hangs: the others still pass within their own budgets, the first
// times out, the probes overlap and the results keep catalog order.
func TestLinuxDoctorAccountsHaveOwnBudgets(t *testing.T) {
	const budget = 400 * time.Millisecond
	const healthyProbe = 200 * time.Millisecond
	started := time.Now()
	results := probeLinuxDoctorAccounts(t.Context(), 3, linuxAccountLimit(false), budget, func(ctx context.Context, index int) []mail.Check {
		name := fmt.Sprintf("account/%d/imap", index)
		if index == 0 {
			<-ctx.Done()
			return []mail.Check{linuxLiveCheck(name, ctx.Err())}
		}
		select {
		case <-ctx.Done():
			return []mail.Check{linuxLiveCheck(name, ctx.Err())}
		case <-time.After(healthyProbe):
			return []mail.Check{linuxLiveCheck(name, nil)}
		}
	})
	elapsed := time.Since(started)
	if len(results) != 3 {
		t.Fatalf("results = %+v, want three accounts", results)
	}
	for index, result := range results {
		if len(result) != 1 || result[0].Name != fmt.Sprintf("account/%d/imap", index) {
			t.Fatalf("result %d = %+v, want catalog order", index, result)
		}
	}
	if results[0][0].Status != "fail" || results[0][0].Code != "operation_timeout" {
		t.Fatalf("hanging account = %+v, want an operation timeout", results[0][0])
	}
	for _, result := range results[1:] {
		if result[0].Status != "pass" {
			t.Fatalf("healthy account = %+v, want pass", result[0])
		}
	}
	// Serial probing would take budget plus two healthy probes (800 ms).
	if elapsed < budget || elapsed >= budget+healthyProbe {
		t.Fatalf("three accounts took %v, want concurrent probes within %v", elapsed, budget+healthyProbe)
	}
}

func TestLinuxDoctorInterruptedMirrorCheck(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{{context.DeadlineExceeded, "operation_timeout"}, {context.Canceled, "operation_canceled"}} {
		joined := errors.Join(statepaths.ErrRestoreMarker, tc.err)
		if got := linuxLiveCheck("live", joined); got.Code != tc.code || !strings.Contains(got.Detail, "interrupted") {
			t.Fatalf("live restore: %+v", got)
		}
		check := linuxDoctorMirrorFailure(joined, "mirror", "open mirror", "Preserve the database before restoring.")
		if check.Code != tc.code || !strings.Contains(check.Detail, "interrupted") || strings.Contains(check.Detail, "restoring") {
			t.Fatalf("misclassified interrupted check: %+v", check)
		}
	}
}

func TestLinuxMirrorHumanSyncAccountReport(t *testing.T) {
	count := 3
	for _, tc := range []struct {
		count           *int
		gap, code, want string
	}{
		{&count, "", "", "acct_public\tindexed_documents=3\n"},
		{&count, "index_pending", "disk_space", "acct_public\tindexed_documents=3\tindex_pending\tdisk_space\n"},
		{nil, "", "", "acct_public\t1/2 mailboxes observed\n"},
		{nil, "", "imap_auth_failed", "acct_public\t1/2 mailboxes observed\timap_auth_failed\n"},
	} {
		var out strings.Builder
		writeLinuxSyncAccount(&out, mail.LinuxSyncAccountReport{AccountID: "internal-id", AccountRef: "acct_public", IndexedDocuments: tc.count, Gap: tc.gap, FailureCode: tc.code, ObservedMailboxes: 1, SelectedMailboxes: 2})
		if out.String() != tc.want {
			t.Fatalf("got %q want %q", out.String(), tc.want)
		}
	}
}
func TestLinuxDoctorConfirmedIntegrityPrecedesInterruptedRestore(t *testing.T) {
	setLinuxDoctorTestPaths(t)
	root := t.TempDir()
	paths := statepaths.Paths{Data: filepath.Join(root, "data"), Config: filepath.Join(root, "config"), State: filepath.Join(root, "state")}
	store, err := mailstore.OpenLinuxMirror(t.Context(), paths, mailstore.LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()
	db, err := sql.Open("sqlite3", filepath.Join(paths.Data, "mirror", "mail.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(t.Context(), "CREATE TABLE doctor_fixture(value INTEGER CHECK(value>0)); PRAGMA ignore_check_constraints=ON; INSERT INTO doctor_fixture VALUES(-1);")
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	_, err = store.LocalDiagnostics(t.Context(), nil)
	if err == nil {
		t.Fatal("integrity check unexpectedly passed")
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled} {
		joined := errors.Join(statepaths.ErrRestoreMarker, cause, err)
		ctx := WithLinuxMirror(t.Context(), func(context.Context, statepaths.Paths, bool) (LinuxMirrorBackend, error) {
			return nil, joined
		}, nil, nil)
		checks, _, _ := linuxDoctorLocal(ctx, "")
		local := checks[len(checks)-1]
		if local.Name != "mirror" {
			t.Fatalf("local doctor lost the mirror finding: %+v", checks)
		}
		for _, check := range []mail.Check{local, linuxDoctorMirrorFailure(joined, "mirror", "mirror", ""), linuxLiveCheck("live", joined)} {
			if check.Code != "linux_mail_store_unavailable" || !strings.Contains(check.Detail, "Preserve") || !strings.Contains(check.Detail, "SQLite quick_check") {
				t.Fatalf("lost confirmed integrity evidence: %+v", check)
			}
		}
	}
}

func TestLinuxDoctorSecretServiceCollectionStatus(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code string
		hint string
	}{
		{name: "ready", hint: "unlocked"},
		{name: "missing bus", err: credentials.ErrSessionBusMissing, code: linuxCredentialStoreUnavailableCode, hint: "No local user session bus"},
		{name: "wrong owner", err: credentials.ErrUntrustedBus, code: linuxCredentialStoreUnavailableCode, hint: "could not be trusted"},
		{name: "missing provider", err: credentials.ErrSecretServiceInactive, code: linuxCredentialStoreUnavailableCode, hint: "Start its Secret Service provider"},
		{name: "missing collection", err: credentials.ErrKeyringUnavailable, code: linuxCredentialStoreUnavailableCode, hint: "no default collection"},
		{name: "locked", err: credentials.ErrLocked, code: linuxCredentialUnlockRequiredCode, hint: "collection is locked"},
		{name: "denied", err: credentials.ErrKeyringDenied, code: linuxCredentialStoreUnavailableCode, hint: "denied access"},
		{name: "canceled", err: context.Canceled, code: "operation_canceled", hint: "Retry doctor"},
		{name: "timeout", err: context.DeadlineExceeded, code: "operation_timeout", hint: "Retry doctor"},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := linuxSecretServiceCollectionCheck(test.err)
			status := "warn"
			switch {
			case test.err == nil:
				status = "pass"
			case mail.ContextErrorCode(test.err) != "":
				status = "fail"
			}
			if check.Name != "secret_service_collection" || check.Status != status || check.Code != test.code || !strings.Contains(check.Detail, test.hint) {
				t.Fatalf("unexpected collection diagnostic: %+v", check)
			}
		})
	}
}

func TestLinuxDoctorOfflineReportsOnlySocketMetadata(t *testing.T) {
	for _, test := range []struct {
		name, address, hint string
	}{
		{name: "absent", address: "unix:path=" + filepath.Join(t.TempDir(), "absent"), hint: "No local user session bus"},
		{name: "untrusted", address: "tcp:host=localhost", hint: "could not be trusted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", test.address)
			profile := accounts.Account{Enabled: true, CredentialBackend: accounts.CredentialSecretService,
				IMAP: &accounts.Endpoint{}, SMTP: &accounts.Endpoint{}}
			checks := localLinuxCredentialChecks(t.Context(), statepaths.Paths{}, profile, "account/fixture/")
			if len(checks) != 2 {
				t.Fatalf("expected two per-protocol advisories, found %d", len(checks))
			}
			for _, check := range checks {
				if check.Status != "warn" || check.Code != linuxCredentialStoreUnavailableCode || !strings.Contains(check.Detail, test.hint) ||
					strings.Contains(check.Detail, test.address) {
					t.Fatalf("unexpected offline keyring advisory: %+v", check)
				}
			}
		})
	}
}
