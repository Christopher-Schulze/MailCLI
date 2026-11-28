package credentials

import (
	"context"
	"errors"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
)

func testAccount(t *testing.T) accounts.Account {
	t.Helper()
	id, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	return accounts.Account{
		ID: id, Enabled: true, DisplayName: "Test account",
		PrimarySender: "test@example.org", SenderAliases: []string{"test@example.org"},
		IMAP: &accounts.Endpoint{Host: "imap.example.org", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "read-user", AuthMethod: accounts.AuthPassword, CredentialID: "id1"},
		SMTP: &accounts.Endpoint{Host: "smtp.example.org", Port: 587, TLSMode: accounts.TLSStart,
			Username: "send-user", AuthMethod: accounts.AuthPassword, CredentialID: "id1"},
	}
}

func TestCredentialReopensOnlyForBoundAccountAndEndpoints(t *testing.T) {
	account := testAccount(t)
	slot, err := SlotFor(account, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	sample := Record{Revision: 1, Value: Value{Password: "test secret"}}
	payload, err := encode(slot, sample)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*accounts.Account)
		want   error
	}{
		{"both permitted legs", func(*accounts.Account) {}, nil},
		{"changed host", func(a *accounts.Account) { a.SMTP.Host = "other.example.org" }, ErrBinding},
		{"changed user", func(a *accounts.Account) { a.SMTP.Username = "new-user" }, ErrBinding},
		{"changed port", func(a *accounts.Account) { a.SMTP.Port = 465 }, ErrBinding},
		{"changed slot", func(a *accounts.Account) { a.SMTP.CredentialID = "id2" }, ErrBinding},
		{"different account", func(a *accounts.Account) { a.ID = testAccount(t).ID }, ErrBinding},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := testAccount(t)
			input.ID = account.ID
			test.change(&input)
			selected, err := SlotFor(input, SMTP)
			if err != nil {
				t.Fatal(err)
			}
			record, err := decode(selected, payload)
			if !errors.Is(err, test.want) || (err == nil && record != sample) || (err != nil && record.Value.Password != "") {
				t.Fatalf("bound credential resolution returned revision %d and error %v", record.Revision, err)
			}
		})
	}
}

func TestCredentialChoicePreservesStoredBackend(t *testing.T) {
	for _, test := range []struct {
		name      string
		saved     accounts.CredentialBackend
		requested string
		probeErr  error
		calls     int
		want      accounts.CredentialBackend
		wantErr   error
	}{
		{"first desktop", "", "auto", nil, 1, accounts.CredentialSecretService, nil},
		{"first headless", "", "auto", ErrServiceUnavailable, 1, accounts.CredentialVault, nil},
		{"retained desktop", accounts.CredentialSecretService, "auto", ErrServiceUnavailable, 0, accounts.CredentialSecretService, nil},
		{"locked desktop", "", "auto", ErrLocked, 1, "", ErrLocked},
		{"explicit desktop", accounts.CredentialVault, "secret-service", ErrServiceUnavailable, 1, "", ErrServiceUnavailable},
		{"explicit vault", accounts.CredentialSecretService, "vault", nil, 0, accounts.CredentialVault, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			backend, err := ChooseBackend(context.Background(), test.saved, test.requested, func(context.Context) error {
				calls++
				return test.probeErr
			})
			if backend != test.want || !errors.Is(err, test.wantErr) || calls != test.calls {
				t.Fatalf("choice=%q, error=%v, probes=%d", backend, err, calls)
			}
		})
	}
}

func TestOfflineResolutionWorksWithoutOpeningAnyCredentialBackend(t *testing.T) {
	if _, err := Resolve(context.Background(), nil, testAccount(t), IMAP, true, false); !errors.Is(err, ErrOffline) {
		t.Fatalf("offline credential resolution: %v", err)
	}
}
