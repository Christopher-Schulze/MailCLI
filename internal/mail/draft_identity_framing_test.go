package mail

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/transport"
)

func framingRecipients(addresses ...string) []Recipient {
	values := make([]Recipient, 0, len(addresses))
	for _, address := range addresses {
		values = append(values, Recipient{Address: address})
	}
	return values
}

func framingDraft(to, cc, bcc []Recipient) Draft {
	return Draft{AccountRef: "account", From: "sender@example.com", To: to, CC: cc, BCC: bcc, Subject: "Subject", Body: "Body"}
}

func sentHeaders(to string, cc string) []byte {
	raw := "From: sender@example.com\r\nTo: " + to + "\r\n"
	if cc != "" {
		raw += "Cc: " + cc + "\r\n"
	}
	return []byte(raw + "Message-ID: <id@example.com>\r\nSubject: Subject\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
}

func TestIdentityFingerprintsFrameRecipientRoles(t *testing.T) {
	tests := []struct {
		name        string
		left, right Draft
	}{
		{name: "to cc boundary shift",
			left:  framingDraft(framingRecipients("a@example.com", "b@example.com"), framingRecipients("c@example.com"), nil),
			right: framingDraft(framingRecipients("a@example.com"), framingRecipients("b@example.com", "c@example.com"), nil)},
		{name: "to to cc move",
			left:  framingDraft(framingRecipients("a@example.com", "b@example.com"), nil, nil),
			right: framingDraft(framingRecipients("a@example.com"), framingRecipients("b@example.com"), nil)},
		{name: "cc to bcc move",
			left:  framingDraft(framingRecipients("a@example.com"), framingRecipients("b@example.com"), nil),
			right: framingDraft(framingRecipients("a@example.com"), nil, framingRecipients("b@example.com"))},
		{name: "to to bcc move",
			left:  framingDraft(framingRecipients("a@example.com", "b@example.com"), nil, nil),
			right: framingDraft(framingRecipients("a@example.com"), nil, framingRecipients("b@example.com"))},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if framedEnvelopeFingerprint(test.left, "<id@example.com>") == framedEnvelopeFingerprint(test.right, "<id@example.com>") {
				t.Fatal("envelope fingerprint ignores the recipient role move")
			}
			// Every move changes the visible To or Cc list, so the message
			// identity must differ as well.
			if messageIdentityFingerprint(test.left, "<id@example.com>") == messageIdentityFingerprint(test.right, "<id@example.com>") {
				t.Fatal("message identity ignores the recipient role move")
			}
		})
	}
}

func TestSentIdentityFramesRecipientRoles(t *testing.T) {
	first, _, err := rawMessageIdentitiesWithPolicy(strings.NewReader(string(sentHeaders("a@example.com, b@example.com", "c@example.com"))), "")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := rawMessageIdentitiesWithPolicy(strings.NewReader(string(sentHeaders("a@example.com", "b@example.com, c@example.com"))), "")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("Sent identity ignores the To/Cc boundary")
	}
	draft := framingDraft(framingRecipients("a@example.com", "b@example.com"), framingRecipients("c@example.com"), nil)
	if first != messageIdentityFingerprint(draft, "<id@example.com>") {
		t.Fatal("draft and Sent identities of the same message differ")
	}
}

func TestIdentityAddressKeepsLocalPartCase(t *testing.T) {
	tests := []struct {
		name, left, right string
		equal             bool
	}{
		{name: "local part case", left: "Max@example.org", right: "max@example.org"},
		{name: "domain case", left: "max@Example.ORG", right: "max@example.org", equal: true},
		{name: "display name", left: "Max <max@example.org>", right: "max@example.org", equal: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			left := messageIdentityFingerprint(framingDraft(framingRecipients(test.left), nil, nil), "<id@example.com>")
			right := messageIdentityFingerprint(framingDraft(framingRecipients(test.right), nil, nil), "<id@example.com>")
			if (left == right) != test.equal {
				t.Fatalf("identity equal = %t, want %t", left == right, test.equal)
			}
			header, err := sentIdentityForTo(test.left)
			if err != nil {
				t.Fatal(err)
			}
			if (header == right) != test.equal {
				t.Fatalf("Sent identity equal = %t, want %t", header == right, test.equal)
			}
		})
	}
}

func sentIdentityForTo(to string) (string, error) {
	raw := "From: sender@example.com\r\nTo: " + to + "\r\nMessage-ID: <id@example.com>\r\nSubject: Subject\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n"
	identity, _, err := rawMessageIdentitiesWithPolicy(strings.NewReader(raw), "")
	return identity, err
}

func TestEnvelopeFingerprintPolicyIsStoredAndLegacyStillVerifies(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	messageID := "<claim@example.com>"
	mimeFingerprint, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := beginSendAttempt(sendAttemptOptions{
		Root: root, Ref: draft.Ref, MessageID: messageID,
		EnvelopeFingerprint: framedEnvelopeFingerprint(draft, messageID),
		EnvelopePolicy:      envelopeFingerprintVersionV2,
		MIMEFingerprint:     mimeFingerprint,
	}); err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(filepath.Join(root, draft.Ref+".send-claim"))
	if err != nil || !strings.Contains(string(payload), `"envelope_policy":"envelope-v2"`) {
		t.Fatalf("stored claim = %s, error = %v", payload, err)
	}
	stored, err := readSendAttempt(context.Background(), root, draft.Ref)
	if err != nil || stored == nil || stored.envelopePolicy != envelopeFingerprintVersionV2 ||
		envelopeFingerprintForAttempt(draft, *stored) != stored.EnvelopeFingerprint {
		t.Fatalf("read claim = %+v, error = %v", stored, err)
	}
	legacy := SendAttempt{MessageID: messageID, EnvelopeFingerprint: envelopeFingerprint(draft, messageID)}
	if envelopeFingerprintForAttempt(draft, legacy) != legacy.EnvelopeFingerprint {
		t.Fatal("a claim without envelope policy no longer verifies with the legacy encoding")
	}
	unknown := strings.Replace(string(payload), `"envelope_policy":"envelope-v2"`, `"envelope_policy":"envelope-v9"`, 1)
	if err := os.WriteFile(filepath.Join(root, draft.Ref+".send-claim"), []byte(unknown), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSendAttempt(context.Background(), root, draft.Ref); err == nil {
		t.Fatal("a claim with an unknown envelope policy was accepted")
	}
}

func TestReconcileRejectsSentCopyWithShiftedRecipientRoles(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: framingRecipients("a@example.com", "b@example.com"), CC: framingRecipients("c@example.com"),
		Subject: "Send test", Body: "Body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	beginUnknownClaim(t, root, draft)
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		uid:       42,
		fetchRaw: []byte("From: sender@icloud.com\r\n" +
			"To: a@example.com\r\n" +
			"Cc: b@example.com, c@example.com\r\n" +
			"Message-ID: <claim@example.com>\r\n" +
			"Subject: Send test\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n"),
	}
	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "send_identity_mismatch" || result.Outcome != SendOutcomeUnknown {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
}
