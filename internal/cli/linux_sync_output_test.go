package cli

import (
	"bytes"
	"testing"

	"mailcli/internal/mail"
)

// A deferred source collection adds one human line naming its reason.
func TestLinuxSyncHumanOutputNamesDeferredCollection(t *testing.T) {
	var out bytes.Buffer
	writeLinuxSyncAccount(&out, mail.LinuxSyncAccountReport{AccountRef: "acct_fixture", ObservedMailboxes: 2, SelectedMailboxes: 2,
		Collection: &mail.LinuxSyncCollection{State: "deferred", Reason: "draft_store_unreadable"}})
	if want := "acct_fixture\t2/2 mailboxes observed\nacct_fixture\tsource collection deferred: draft_store_unreadable\n"; out.String() != want {
		t.Fatalf("human sync output = %q, want %q", out.String(), want)
	}
	out.Reset()
	writeLinuxSyncAccount(&out, mail.LinuxSyncAccountReport{AccountRef: "acct_fixture", ObservedMailboxes: 1, SelectedMailboxes: 2})
	if want := "acct_fixture\t1/2 mailboxes observed\n"; out.String() != want {
		t.Fatalf("human sync output without deferral = %q, want %q", out.String(), want)
	}
}
