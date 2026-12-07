package mailstore

import (
	"path/filepath"
	"testing"

	"mailcli/internal/mail"
)

func TestNewClientOpensTheStoreOnFirstUse(t *testing.T) {
	fixture := createSearchFixtureData(t, 0, false)
	client := NewClient(t.Context(), nil, Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs}, mail.SendTransport{})
	defer closeTestResource(t, client, "lazy client")
	if client.storeOpened() {
		t.Fatal("NewClient opened the store before any use")
	}
	if _, known := client.StoreProfile(); known || client.storeOpened() {
		t.Fatalf("StoreProfile opened the store or knew a profile before first use (opened=%v)", client.storeOpened())
	}
	accounts, err := client.ListAccounts(t.Context())
	if err != nil || len(accounts) == 0 || !client.storeOpened() {
		t.Fatalf("ListAccounts() = %d accounts, %v; opened=%v", len(accounts), err, client.storeOpened())
	}
	if profile, known := client.StoreProfile(); !known || profile.State != mail.StoreProfileVerified {
		t.Fatalf("StoreProfile() after first use = %+v, %v", profile, known)
	}
}

func TestNewClientReportsTheStoreFailureOnFirstUse(t *testing.T) {
	missingRoot := filepath.Join(t.TempDir(), "no-such-mail-root")
	client := NewClient(t.Context(), nil, Config{MailRoot: missingRoot, ActiveAccountURLs: []string{"imap://account@example.com/"}}, mail.SendTransport{})
	if err := client.Close(); err != nil || client.storeOpened() {
		t.Fatalf("Close() before first use = %v, opened=%v", err, client.storeOpened())
	}
	_, err := client.ListAccounts(t.Context())
	if errorCodeForTest(err) != "mail_store_not_initialized" {
		t.Fatalf("ListAccounts() error = %v, want mail_store_not_initialized", err)
	}
	report, timings := client.ProbeWithDiagnostics(t.Context(), false)
	failed := false
	for _, check := range report.Checks {
		failed = failed || check.Name == "mail-store-read" && check.Status == "fail" && check.Code == "mail_store_not_initialized"
	}
	if !failed || len(timings) == 0 || timings[0].Phase != "store_open" {
		t.Fatalf("probe checks = %+v, timings = %+v", report.Checks, timings)
	}
}
