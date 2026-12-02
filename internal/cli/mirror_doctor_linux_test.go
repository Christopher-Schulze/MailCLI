//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailstore"
	"mailcli/internal/statepaths"
)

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
		for _, check := range []mail.Check{linuxDoctorMirrorFailure(joined, "mirror", "mirror", ""), linuxLiveCheck("live", joined)} {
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
		{name: "canceled", err: context.Canceled, code: "operation_canceled", hint: "inspection was interrupted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := linuxSecretServiceCollectionCheck(test.err)
			status := "warn"
			if test.err == nil {
				status = "pass"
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
