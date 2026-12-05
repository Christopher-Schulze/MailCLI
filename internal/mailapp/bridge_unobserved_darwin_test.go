package mailapp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestBridgeReportsFailedReadsAsUnobserved runs the real bridge functions in
// osascript against stand-in Mail objects; it needs no Mail automation.
func TestBridgeReportsFailedReadsAsUnobserved(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    const fail = () => { throw new Error("property read failed"); };
    const mail = {accounts: () => [
        {id: () => "B", enabled: fail, name: () => "Unknown state", emailAddresses: () => ["b@example.org"]},
        {id: () => "A", enabled: () => true, name: () => "Observed", emailAddresses: fail},
        {id: () => "C", enabled: () => false, name: () => "Disabled", emailAddresses: () => []},
        {id: fail, enabled: () => true, name: () => "No identifier", emailAddresses: () => []}
    ]};
    const date = () => new Date(0);
    const observed = {id: () => 8, messageId: () => "<n@example.org>", subject: () => "T", sender: () => "t@example.org",
        dateReceived: date, dateSent: date, readStatus: () => true, flaggedStatus: () => false, junkMailStatus: () => false,
        deletedStatus: () => false, messageSize: () => 5, mailAttachments: () => [1]};
    const failed = Object.assign({}, observed, {dateReceived: fail, readStatus: fail, mailAttachments: fail});
    return JSON.stringify({
        accounts: dispatch(mail, {operation: "accounts.list"}).accounts,
        observed: messageSummary(observed, "A", ["Inbox"]),
        failed: messageSummary(failed, "A", ["Inbox"])
    });
}`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	var result struct {
		Accounts []bridgeAccount `json:"accounts"`
		Observed json.RawMessage `json:"observed"`
		Failed   bridgeMessage   `json:"failed"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode %q: %v", output, err)
	}
	identifiers := make([]string, 0, len(result.Accounts))
	for _, account := range result.Accounts {
		identifiers = append(identifiers, account.ID+":"+strings.Join(account.Unobserved, ","))
	}
	if want := []string{":id", "A:email_addresses", "B:enabled"}; !slices.Equal(identifiers, want) {
		t.Fatalf("accounts = %v; want %v (the disabled account dropped, unreadable ones kept)", identifiers, want)
	}
	// The pre-change bridge emitted exactly these keys in this order.
	wantObserved := `{"account_id":"A","mailbox_path":["Inbox"],"library_id":"8","message_id":"<n@example.org>","subject":"T",` +
		`"sender":"t@example.org","date_received":"1970-01-01T00:00:00.000Z","date_sent":"1970-01-01T00:00:00.000Z",` +
		`"read":true,"flagged":false,"junk":false,"deleted":false,"size":5,"attachment_count":1}`
	if string(result.Observed) != wantObserved {
		t.Fatalf("observed message = %s\nwant %s", result.Observed, wantObserved)
	}
	if want := []string{"date_received", "read", "attachment_count"}; !slices.Equal(result.Failed.Unobserved, want) ||
		result.Failed.Read || result.Failed.AttachmentCount != 0 || result.Failed.DateReceived != "" {
		t.Fatalf("failed message = %+v; want unobserved %v with fallbacks", result.Failed, want)
	}
}

// TestBridgeUnreadableAccountIdentifierIsNotNotFound resolves an account
// reference while another account's id() read fails: the wanted account may
// be that one, so the bridge reports mail_error instead of not_found.
func TestBridgeUnreadableAccountIdentifierIsNotNotFound(t *testing.T) {
	testScript := bridgeScript + `
function run(_) {
    const fail = () => { throw new Error("property read failed"); };
    const observed = {id: () => "A", enabled: () => true, name: () => "A", emailAddresses: () => []};
    const unreadable = {id: fail, enabled: () => true, name: () => "B", emailAddresses: () => []};
    const respond = accounts => {
        try {
            return dispatch({accounts: () => accounts, synchronize: () => {}}, {operation: "mail.sync", account_id: "B"});
        } catch (error) {
            return bridgeFailure(error);
        }
    };
    return JSON.stringify([respond([observed, unreadable]), respond([observed])]);
}`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, _, err := (osaScriptRunner{}).Run(ctx, testScript, `{}`)
	if err != nil {
		t.Fatalf("osaScriptRunner.Run() error = %v", err)
	}
	var results []bridgeResponse
	if err := json.Unmarshal(output, &results); err != nil || len(results) != 2 {
		t.Fatalf("decode %q: %v", output, err)
	}
	unreadable, absent := results[0], results[1]
	if unreadable.OK || unreadable.Dispatched || unreadable.Error == nil || unreadable.Error.Code != "mail_error" {
		t.Fatalf("lookup beside an unreadable id = %+v; want mail_error without dispatch", unreadable)
	}
	if absent.OK || absent.Error == nil || absent.Error.Code != "not_found" {
		t.Fatalf("lookup with every id read = %+v; want not_found", absent)
	}
}
