//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/statepaths"
)

func TestLinuxDoctorInterruptedMirrorCheck(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{{context.DeadlineExceeded, "operation_timeout"}, {context.Canceled, "operation_canceled"}} {
		check := linuxDoctorMirrorFailure(tc.err, "mirror", "open mirror", "Preserve the database before restoring.")
		if check.Code != tc.code || !strings.Contains(check.Detail, "interrupted") || strings.Contains(check.Detail, "restoring") {
			t.Fatalf("misclassified interrupted check: %+v", check)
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
