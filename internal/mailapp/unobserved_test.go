package mailapp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

// The golden values were produced by the pre-change mapping; a fully
// observed payload must keep that output byte for byte.
const (
	goldenObservedMessage  = `{"ref":"msg_2KQBCmFjY291bnQtaWQBBUluYm94CA88bkBleGFtcGxlLm9yZz7mMrcJ","mailbox_ref":"mbx_2AAKYWNjb3VudC1pZAEFSW5ib3g","subject":"T","sender":"t@example.org","date_received":"1970-01-01T00:00:00.000Z","date_sent":"1970-01-01T00:00:00.000Z","read":true,"flagged":false,"junk":false,"deleted":false,"size":5,"attachment_count":1,"message_id":"` + "\\u003cn@example.org\\u003e" + `"}`
	goldenObservedAccounts = `[{"ref":"acct_2AAKYWNjb3VudC1pZA","name":"Ok","type":"unknown","display_name":"Ok","email_addresses":["a@example.org"],"discovered_sender_identities":["a@example.org"],"configured_sender_aliases":[],"identity_coverage":{"source":"mail_app","state":"complete","observed_messages":0,"limit":0,"more_available":false},"direct_ops_supported":false,"direct_ops_reason":"","state":"ok"}]`
)

func observedFixtureMessage() bridgeMessage {
	return bridgeMessage{AccountID: "account-id", MailboxPath: []string{"Inbox"}, LibraryID: "8", MessageID: "<n@example.org>",
		Subject: "T", Sender: "t@example.org", DateReceived: "1970-01-01T00:00:00.000Z", DateSent: "1970-01-01T00:00:00.000Z",
		Read: true, Size: 5, AttachmentCount: 1}
}

func TestBridgeMessageUnobservedFieldsAreNotObservations(t *testing.T) {
	observed, err := mapMessageSummary(observedFixtureMessage())
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(observed); err != nil || string(encoded) != goldenObservedMessage {
		t.Fatalf("fully observed summary changed:\n%s\nwant\n%s (%v)", encoded, goldenObservedMessage, err)
	}
	tests := []struct {
		name            string
		unobserved      []string
		flagsState      string
		attachmentState string
	}{
		{name: "read flag", unobserved: []string{"read"}, flagsState: mail.MessageServerStateUnverified},
		{name: "junk flag", unobserved: []string{"junk"}, flagsState: mail.MessageServerStateUnverified},
		{name: "attachment count", unobserved: []string{"attachment_count"}, attachmentState: mail.AttachmentCountUnknown},
		{name: "subject only", unobserved: []string{"subject"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			item := observedFixtureMessage()
			item.Unobserved = test.unobserved
			summary, err := mapMessageSummary(item)
			if err != nil || summary.FlagsState != test.flagsState || summary.AttachmentCountState != test.attachmentState {
				t.Fatalf("summary flags_state %q, attachment_count_state %q, %v; want %q, %q",
					summary.FlagsState, summary.AttachmentCountState, err, test.flagsState, test.attachmentState)
			}
		})
	}
	item := observedFixtureMessage()
	item.Unobserved = []string{"read_status"}
	if _, err := mapMessageSummary(item); err == nil || !strings.Contains(err.Error(), `unknown unobserved field "read_status"`) {
		t.Fatalf("unknown unobserved field error = %v", err)
	}
}

func TestBridgeAccountCatalogReportsUnobservedAccounts(t *testing.T) {
	observed := &Client{runner: &runnerStub{response: mustBridgeJSON(t, bridgeResponse{OK: true, Accounts: []bridgeAccount{
		{ID: "account-id", Name: "Ok", EmailAddresses: []string{"a@example.org"}}}})}}
	accounts, err := observed.ListAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if encoded, err := json.Marshal(accounts); err != nil || string(encoded) != goldenObservedAccounts {
		t.Fatalf("fully observed accounts changed:\n%s\nwant\n%s (%v)", encoded, goldenObservedAccounts, err)
	}
	catalog, err := observed.ListAccountCatalog(context.Background())
	if err != nil || !catalog.Complete {
		t.Fatalf("observed catalog = %+v, %v; want complete", catalog, err)
	}

	degraded := &Client{runner: &runnerStub{response: mustBridgeJSON(t, bridgeResponse{OK: true, Accounts: []bridgeAccount{
		{ID: "account-a", Name: "Unknown state", EmailAddresses: []string{"b@example.org"}, Unobserved: []string{"enabled"}},
		{ID: "", Name: "No identifier", EmailAddresses: []string{}, Unobserved: []string{"id"}},
	}})}}
	catalog, err = degraded.ListAccountCatalog(context.Background())
	if err != nil || catalog.Complete || len(catalog.Accounts) != 1 {
		t.Fatalf("degraded catalog = %+v, %v; want one listed account and complete:false", catalog, err)
	}
	account := catalog.Accounts[0]
	if account.State != "degraded" || account.DegradedReason != "mail_app_property_unreadable" ||
		!strings.Contains(account.DegradedRemediation, "enabled") ||
		account.IdentityCoverage.State != mail.SenderIdentityCoverageStateUnavailable {
		t.Fatalf("account with an unreadable enabled state = %+v", account)
	}

	unknown := &Client{runner: &runnerStub{response: mustBridgeJSON(t, bridgeResponse{OK: true, Accounts: []bridgeAccount{
		{ID: "account-a", Name: "Renamed", Unobserved: []string{"addresses"}}}})}}
	if _, err := unknown.ListAccountCatalog(context.Background()); err == nil || !strings.Contains(err.Error(), `unknown unobserved field "addresses"`) {
		t.Fatalf("unknown unobserved account field error = %v", err)
	}
}
