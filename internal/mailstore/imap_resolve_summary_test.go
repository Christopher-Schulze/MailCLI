package mailstore

import (
	"strings"
	"testing"

	"mailcli/internal/mailref"
)

// A target whose mailbox reference or summary cannot be built fails the
// resolution instead of continuing with an empty reference.
func TestResolvedTargetSummaryReturnsEveryEncodingError(t *testing.T) {
	valid := resolvedMessage{
		Reference:        mailref.Message{AccountID: "account", MailboxPath: []string{"INBOX"}},
		Record:           messageRecord{RowID: 7, RemoteID: 42, StoreMailboxID: 3},
		PhysicalLocation: mailboxLocation{VisiblePath: []string{"INBOX"}},
	}
	target := imapTarget{uid: 42, uidvalidity: 9, messageID: "<m@example.com>"}
	summary, err := resolvedTargetSummary(valid, target, "store")
	if err != nil || summary.Ref == "" || summary.MailboxRef == "" || summary.MessageID != "<m@example.com>" {
		t.Fatalf("valid summary = %+v, error = %v", summary, err)
	}

	oversizedAccount := valid
	oversizedAccount.Reference.AccountID = strings.Repeat("a", mailref.MaxCompactStringBytes+1)
	if summary, err := resolvedTargetSummary(oversizedAccount, target, "store"); err == nil || summary.Ref != "" ||
		!strings.Contains(err.Error(), "mailbox reference") {
		t.Fatalf("oversized account summary = %+v, error = %v; want the mailbox reference error", summary, err)
	}

	invalidIdentity := valid
	invalidIdentity.Record.RemoteID = -1
	if summary, err := resolvedTargetSummary(invalidIdentity, target, "store"); err == nil || summary.Ref != "" ||
		!strings.Contains(err.Error(), "invalid IMAP server identity") {
		t.Fatalf("invalid identity summary = %+v, error = %v; want the summary error", summary, err)
	}
}
