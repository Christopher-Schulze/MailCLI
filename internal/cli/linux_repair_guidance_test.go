package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

// Linux credential failures point to the Linux account commands, and the
// Linux catalog meanings of these codes carry no macOS-only instruction.
func TestLinuxCredentialRepairNamesLinuxCommands(t *testing.T) {
	macOSOnly := []string{"Full Disk Access", "app-specific", "send setup", "Mail.app"}
	for _, mirror := range []bool{true, false} {
		platform := platformContract{operatingSystem: "linux", architecture: "arm64", mirror: mirror}
		for _, test := range []struct {
			code string
			want []string
		}{
			{code: "imap_auth_failed", want: []string{"`accounts setup --expected-revision REV`", "`accounts authorize`"}},
			{code: "smtp_auth_failed", want: []string{"`accounts setup --expected-revision REV --smtp-only`", "`accounts authorize`"}},
			{code: "imap_credentials_missing", want: []string{"`accounts setup --expected-revision REV`", "`accounts authorize`"}},
			{code: "smtp_credentials_missing", want: []string{"`accounts setup --expected-revision REV --smtp-only`", "`accounts authorize`"}},
		} {
			failure := &errorData{Code: test.code, Guidance: &mail.OperationGuidance{
				EffectCertainty: mail.EffectNone, Retryability: mail.RetryUserInputRequired,
			}}
			next := platform.failureNextAction(failure, nil)
			if next == nil || next.Do != "ask_user" {
				t.Fatalf("mirror=%v %s: next = %+v, want ask_user", mirror, test.code, next)
			}
			assertNextContract(t, next)
			for _, want := range test.want {
				if !strings.Contains(next.Why, want) {
					t.Fatalf("mirror=%v %s: why %q does not name %q", mirror, test.code, next.Why, want)
				}
			}
			for _, phrase := range macOSOnly {
				if strings.Contains(next.Why, phrase) {
					t.Fatalf("mirror=%v %s: why %q names the macOS-only %q", mirror, test.code, next.Why, phrase)
				}
			}
		}
		for _, entry := range platform.buildErrorCatalog() {
			switch entry.Code {
			case "imap_auth_failed", "smtp_auth_failed", "imap_credentials_missing", "smtp_credentials_missing", "mail_store_unavailable":
			default:
				continue
			}
			encoded, err := json.Marshal(entry)
			if err != nil {
				t.Fatal(err)
			}
			for _, phrase := range macOSOnly {
				if strings.Contains(string(encoded), phrase) {
					t.Fatalf("mirror=%v catalog entry %s names the macOS-only %q: %s", mirror, entry.Code, phrase, encoded)
				}
			}
		}
	}
	darwin := platformContract{operatingSystem: "darwin", architecture: "arm64"}
	failure := &errorData{Code: "imap_auth_failed", Guidance: &mail.OperationGuidance{
		EffectCertainty: mail.EffectNone, Retryability: mail.RetryUserInputRequired,
	}}
	if next := darwin.failureNextAction(failure, nil); next == nil || next.Why != environmentRepairWhy["imap_auth_failed"] {
		t.Fatalf("macOS repair text changed: %+v", next)
	}
}
