//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

const fixtureSubmissionPassword = "distinct synthetic SMTP authentication input"

type linuxFixtureDelivery struct {
	from       string
	recipients []string
	rfc822     string
}

type linuxSubmissionFixture struct {
	mu         sync.Mutex
	imap       *linuxMirrorFixture
	mode       string
	data       int
	deliveries []linuxFixtureDelivery
}

func TestLinuxMirrorReviewedSubmissionUsesExactSentBytes(t *testing.T) {
	root, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	attachment := filepath.Join(root, "original.bin")
	original := []byte{0x00, 0x88, 0x15, 0xff, 0x01, 0x02}
	if err := os.WriteFile(attachment, original, 0o600); err != nil {
		t.Fatal(err)
	}
	input := mail.DraftInput{AccountRef: account, From: "reader@example.invalid", Subject: "reviewed message",
		Body: "Pending terminal review.", To: []mail.Recipient{{Address: "to@example.invalid"}},
		CC: []mail.Recipient{{Address: "cc@example.invalid"}}, BCC: []mail.Recipient{{Address: "private@example.invalid"}},
		Attachments: []string{attachment}}
	draft := createLinuxReviewedFixtureDraft(t, run, input)
	input.Body = "The approved text.\n.Second dotted line."
	edited := editLinuxReviewedFixtureDraft(t, root, draft.Ref, input)
	if edited.Revision == draft.Revision || edited.Body != input.Body {
		t.Fatal("the terminal editor did not publish a new reviewed revision")
	}
	draft = edited
	review := run(0, nil, "drafts", "inspect", draft.Ref, "--view", "full").Data.Draft
	if review == nil || review.Revision != draft.Revision || review.Body != input.Body ||
		len(review.Attachments) != 1 || review.Attachments[0].SHA256 == "" {
		t.Fatalf("review did not expose the same draft and attachment: %+v", review)
	}
	missing := run(1, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision)
	assertFixtureSendCode(t, missing, "confirmation_required")
	stale := run(1, nil, "drafts", "send", draft.Ref, "--expected-revision", strings.Repeat("a", len(draft.Revision)), "--confirm")
	assertFixtureSendCode(t, stale, "draft_revision_conflict")
	if err := os.WriteFile(attachment, []byte("fixture input changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := run(2, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
	assertFixtureSendCode(t, changed, "invalid_argument")
	if !strings.Contains(changed.Error.Message, "changed after review") {
		t.Fatal("changed attachment lost its recovery guidance")
	}
	if data, deliveries := smtp.snapshot(); data != 0 || len(deliveries) != 0 {
		t.Fatalf("preconditions reached SMTP DATA: %d", data)
	}
	if err := os.WriteFile(attachment, original, 0o600); err != nil {
		t.Fatal(err)
	}
	draft = createLinuxReviewedFixtureDraft(t, run, input)
	sent := run(0, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm").Data.SendResult
	assertFixtureSentResult(t, sent, draft.Revision, true, true)
	data, deliveries := smtp.snapshot()
	if data != 1 || len(deliveries) != 1 {
		t.Fatalf("the controlled recipients saw %d accepted messages from %d DATA commands", len(deliveries), data)
	}
	delivery := deliveries[0]
	if delivery.from != "reader@example.invalid" ||
		!slices.Equal(delivery.recipients, []string{"to@example.invalid", "cc@example.invalid", "private@example.invalid"}) {
		t.Fatalf("unexpected SMTP envelope: %+v", delivery.recipients)
	}
	header, body, attachmentHash := parseLinuxFixtureMIME(t, delivery.rfc822)
	for field, want := range map[string]string{"From": input.From, "To": "to@example.invalid", "Cc": "cc@example.invalid"} {
		addresses, err := header.AddressList(field)
		if err != nil || len(addresses) != 1 || addresses[0].Address != want {
			t.Fatalf("%s differs from the reviewed address: %s (%v)", field, header.Get(field), err)
		}
	}
	if header.Get("Subject") != input.Subject || header.Get("Bcc") != "" || body != input.Body || attachmentHash != sha256.Sum256(original) {
		t.Fatalf("MIME differs from review: subject=%q Bcc-present=%t body=%q attachment=%x",
			header.Get("Subject"), header.Get("Bcc") != "", body, attachmentHash)
	}
	box := imap.snapshot("Sent")
	if len(box.messages) != 1 || box.messages[0].source != delivery.rfc822 {
		t.Fatal("IMAP did not retain the same complete RFC bytes as SMTP")
	}
	exported := filepath.Join(root, "sent-copy.eml")
	run(0, nil, "messages", "raw", sent.SentRef, "--export", exported)
	if source, err := os.ReadFile(exported); err != nil || string(source) != delivery.rfc822 {
		t.Fatalf("sent_ref did not export the exact Sent copy before a synchronization: %d bytes, %v", len(source), err)
	}
	restarted := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
	assertFixtureSentResult(t, restarted, draft.Revision, true, true)
	if data, _ := smtp.snapshot(); data != 1 || len(imap.snapshot("Sent").messages) != 1 {
		t.Fatal("reading the terminal receipt replayed an external effect")
	}
	run(0, nil, "sync", "--account", account)
	accountIdentity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	sentRef, err := mailref.EncodeMailbox(accountIdentity.AccountID, []string{"Sent"})
	if err != nil {
		t.Fatal(err)
	}
	pageData := run(0, nil, "messages", "list", "--offline", "--mailbox", sentRef).Data.Page
	var page mail.MessagePage
	if pageData == nil || json.Unmarshal(encodedPage(t, pageData), &page) != nil || len(page.Messages) != 1 ||
		page.Messages[0].MessageID != header.Get("Message-ID") {
		t.Fatal("offline Sent projection did not observe the exact accepted message")
	}
}

func TestLinuxMirrorSendDefersAcceptedCopyWhileSyncOwnsAccount(t *testing.T) {
	_, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	draft := createLinuxReviewedFixtureDraft(t, run, mail.DraftInput{AccountRef: account, From: "reader@example.invalid",
		Subject: "Accepted before account wait", Body: "Keep the accepted message.", To: []mail.Recipient{{Address: "to@example.invalid"}}})
	pause := &mirrorFixturePause{ready: make(chan struct{}), release: make(chan struct{})}
	imap.mu.Lock()
	inbox := imap.boxes["INBOX"]
	inbox.messages = append(inbox.messages, mirrorFixtureMail("INBOX", 1, 2))
	inbox.next, inbox.modseq = 2, 2
	imap.pause = pause
	imap.mu.Unlock()
	var release sync.Once
	unblock := func() { release.Do(func() { close(pause.release) }) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(0, nil, "sync", "--account", account)
	}()
	defer func() {
		unblock()
		<-done
	}()
	select {
	case <-pause.ready:
	case <-time.After(8 * time.Second):
		t.Fatal("sync did not reach the IMAP inventory barrier")
	}
	blocked := run(1, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
	assertFixtureSendCode(t, blocked, "send_mirror_pending")
	if result := blocked.Data.SendResult; result == nil || !result.SubmissionAccepted || result.SentCopyObserved ||
		!result.DraftRetained || blocked.Error.Guidance == nil || blocked.Error.Guidance.ReplayAllowed {
		t.Fatalf("account contention lost SMTP acceptance or allowed submission to repeat: %+v", blocked)
	}
	if data, deliveries := smtp.snapshot(); data != 1 || len(deliveries) != 1 || len(imap.snapshot("Sent").messages) != 0 {
		t.Fatal("the blocked Sent operation did not preserve the one accepted SMTP delivery")
	}
	unblock()
	<-done
	finished := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
	assertFixtureSentResult(t, finished, draft.Revision, true, true)
	if data, _ := smtp.snapshot(); data != 1 || len(imap.snapshot("Sent").messages) != 1 {
		t.Fatal("reconciliation did not perform exactly the missing Sent copy")
	}
}

func TestLinuxMirrorUsesOwnedAppendUIDAndKeepsBccPrivate(t *testing.T) {
	for _, test := range []struct {
		name      string
		appendUID string
		exit      int
	}{
		{name: "current generation", appendUID: "26 1"},
		{name: "wrong generation", appendUID: "27 1", exit: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
			imap.mu.Lock()
			imap.sending.appendUID = test.appendUID
			imap.mu.Unlock()
			draft := createLinuxReviewedFixtureDraft(t, run, mail.DraftInput{AccountRef: account, From: "reader@example.invalid",
				Subject: "Blind envelope only", Body: "Reviewed text.", BCC: []mail.Recipient{{Address: "private@example.invalid"}}})
			sent := run(test.exit, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
			result := sent.Data.SendResult
			if result == nil || !result.SubmissionAccepted || result.Reconciled {
				t.Fatalf("direct send lost its own phase or SMTP acceptance: %+v", result)
			}
			imap.mu.Lock()
			searches, appends, reads := imap.sending.searches, imap.sending.appends, imap.bodies
			imap.mu.Unlock()
			if searches != 2 || appends != 1 || reads != 0 {
				t.Fatalf("the tagged APPENDUID did not bound mailbox I/O: searches=%d appends=%d raw_reads=%d", searches, appends, reads)
			}
			if test.exit == 0 {
				assertFixtureSentResult(t, result, draft.Revision, true, true)
			} else {
				assertFixtureSendCode(t, sent, transport.CodeIMAPAppendOutcomeUnknown)
				if result.SentCopyObserved || !result.DraftRetained {
					t.Fatalf("wrong-generation evidence incorrectly settled the copy: %+v", result)
				}
			}
			data, deliveries := smtp.snapshot()
			if data != 1 || len(deliveries) != 1 || !slices.Equal(deliveries[0].recipients, []string{"private@example.invalid"}) {
				t.Fatalf("incorrect Bcc-only SMTP envelope: %d messages", data)
			}
			raw := deliveries[0].rfc822
			header, _, _ := parseLinuxFixtureMIME(t, raw)
			if _, found := header["To"]; found || header.Get("Bcc") != "" || strings.Contains(raw, "private@example.invalid") {
				t.Fatal("blind recipient or an empty To header escaped into the message")
			}
			resolved := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
			if resolved == nil || !resolved.Reconciled || !resolved.SentCopyObserved || resolved.AttemptID != result.AttemptID {
				t.Fatalf("reconcile did not report the retained attempt: %+v", resolved)
			}
			if data, _ := smtp.snapshot(); data != 1 || len(imap.snapshot("Sent").messages) != 1 {
				t.Fatal("reconciliation duplicated the Sent copy or the SMTP submission")
			}
			if test.exit != 0 && imap.rawReadCount() != 1 {
				t.Fatal("ambiguous APPEND recovery did not verify the full MIME identity")
			}
		})
	}
}

func TestLinuxMirrorSendRecoveryDoesNotReplaySMTPOrAppend(t *testing.T) {
	root, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	input := mail.DraftInput{AccountRef: account, From: "reader@example.invalid", Subject: "recovery",
		Body: "The immutable reviewed body.", To: []mail.Recipient{{Address: "to@example.invalid"}}}
	draft := createLinuxReviewedFixtureDraft(t, run, input)
	args := []string{"drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm"}
	smtp.setMode("reject")
	rejected := run(1, nil, args...)
	if rejected.Error == nil || rejected.Data.SendResult != nil {
		t.Fatalf("definitive pre-DATA refusal left a send claim: %+v", rejected.Error)
	}
	smtp.setMode("lose-acceptance")
	unknown := run(1, nil, args...)
	assertFixtureSendCode(t, unknown, transport.CodeSMTPSubmissionUnknown)
	if unknown.Data.SendResult == nil || unknown.Data.SendResult.SubmissionAccepted || unknown.Data.SendResult.SentCopyObserved {
		t.Fatalf("lost final reply was reported as accepted: %+v", unknown.Data.SendResult)
	}
	if diagnosis := run(0, nil, "doctor"); !hasLinuxDoctorCheck(diagnosis, "draft_claims", "warn") {
		t.Fatalf("local doctor did not report a pending send claim: %+v", diagnosis.Data.Checks)
	}
	original, err := os.ReadFile(filepath.Join(root, "data", "mailcli", "drafts", draft.Ref+".send-spool"))
	if err != nil {
		t.Fatal("the uncertain accepted bytes were not retained")
	}
	assertFixtureSendCode(t, run(1, nil, args...), "send_outcome_unknown")
	unobserved := run(1, nil, "drafts", "reconcile", draft.Ref)
	if unobserved.Error == nil || unobserved.Data.SendResult == nil || unobserved.Data.SendResult.SentCopyObserved {
		t.Fatal("an empty Sent mailbox was treated as positive evidence")
	}
	data, deliveries := smtp.snapshot()
	if data != 2 || len(deliveries) != 1 || !bytes.Equal(original, []byte(deliveries[0].rfc822)) {
		t.Fatalf("uncertain submission replayed or changed the RFC spool: %d/%d", data, len(deliveries))
	}
	if err := imap.fileSentMessage(deliveries[0].rfc822, false); err != nil {
		t.Fatal(err)
	}
	recovered := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
	assertFixtureSentResult(t, recovered, draft.Revision, false, false)

	attachment := filepath.Join(root, "recover.bin")
	input.Attachments = []string{attachment}
	initialAttachment := []byte("original attachment bytes")
	if err := os.WriteFile(attachment, initialAttachment, 0o600); err != nil {
		t.Fatal(err)
	}
	draft = createLinuxReviewedFixtureDraft(t, run, input)
	smtp.setMode("accept")
	imap.mu.Lock()
	imap.sending.failAppend = true
	imap.mu.Unlock()
	pending := run(1, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
	if pending.Error == nil || pending.Data.SendResult == nil || !pending.Data.SendResult.SubmissionAccepted || pending.Data.SendResult.SentCopyObserved {
		t.Fatalf("APPEND refusal did not retain definitive SMTP acceptance: %+v", pending.Data.SendResult)
	}
	if err := os.WriteFile(attachment, []byte("post-submission edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	imap.mu.Lock()
	imap.boxes["Sent"].validity++
	imap.mu.Unlock()
	assertFixtureSendCode(t, run(1, nil, "drafts", "reconcile", draft.Ref), "send_identity_unverifiable")
	imap.mu.Lock()
	imap.boxes["Sent"].validity--
	imap.sending.loseAppend = true
	imap.mu.Unlock()
	disconnected := run(1, nil, "drafts", "reconcile", draft.Ref)
	assertFixtureSendCode(t, disconnected, transport.CodeIMAPAppendOutcomeUnknown)
	if disconnected.Data.SendResult == nil || disconnected.Data.SendResult.AttemptID != pending.Data.SendResult.AttemptID {
		t.Fatal("lost APPEND reply did not retain the original send attempt")
	}
	reconciled := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
	assertFixtureSentResult(t, reconciled, draft.Revision, true, false)
	data, deliveries = smtp.snapshot()
	box := imap.snapshot("Sent")
	imap.mu.Lock()
	appends := imap.sending.appends
	imap.mu.Unlock()
	if data != 3 || len(deliveries) != 2 || appends != 1 || len(box.messages) != 2 ||
		box.messages[1].source != deliveries[1].rfc822 {
		t.Fatalf("reconciliation repeated an external effect or changed its bytes: DATA=%d delivery=%d APPEND=%d Sent=%d",
			data, len(deliveries), appends, len(box.messages))
	}
	_, _, attachmentHash := parseLinuxFixtureMIME(t, box.messages[1].source)
	if attachmentHash != sha256.Sum256(initialAttachment) {
		t.Fatal("recovery used the edited attachment instead of the persisted RFC spool")
	}
}

func TestLinuxMirrorInitialSentObservationRequiresMIMEProof(t *testing.T) {
	_, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	for _, mode := range []string{"auto-file", "wrong-auto-file"} {
		draft := createLinuxReviewedFixtureDraft(t, run, mail.DraftInput{AccountRef: account,
			From: "reader@example.invalid", Subject: "strict provider Sent evidence", Body: "reviewed body",
			To: []mail.Recipient{{Address: "to@example.invalid"}}})
		smtp.setMode(mode)
		args := []string{"drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm"}
		if mode == "auto-file" {
			assertFixtureSentResult(t, run(0, nil, args...).Data.SendResult, draft.Revision, true, false)
			continue
		}
		wrong := run(1, nil, args...)
		if wrong.Error == nil || wrong.Data.SendResult == nil || wrong.Data.SendResult.SentCopyObserved || !wrong.Data.SendResult.SubmissionAccepted {
			t.Fatalf("a matching ID with a different body was published as verified: %+v", wrong.Data.SendResult)
		}
	}
	data, deliveries := smtp.snapshot()
	imap.mu.Lock()
	appends := imap.sending.appends
	imap.mu.Unlock()
	if data != 2 || len(deliveries) != 2 || appends != 0 {
		t.Fatalf("strict Sent verification appended despite existing provider copies: %d/%d/%d", data, len(deliveries), appends)
	}
}

func TestLinuxMirrorDraftSenderProfilePreflight(t *testing.T) {
	root, _, smtp, account, run := newLinuxReviewedSendFixture(t)
	store := accounts.NewStore(statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")})
	catalog, err := store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(ref.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	input := mail.DraftInput{AccountRef: account, From: profile.PrimarySender, Subject: "sender preflight",
		Body: "Abort before SMTP.", To: []mail.Recipient{{Address: "to@example.invalid"}}}
	first := createLinuxReviewedFixtureDraft(t, run, input)
	profile.Enabled = false
	profile, err = store.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertFixtureSendCode(t, run(1, nil, "drafts", "send", first.Ref, "--expected-revision", first.Revision, "--confirm"), "account_disabled")
	profile.Enabled = true
	profile, err = store.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	secondSMTP := *profile.SMTP
	secondSMTP.CredentialID = secondID
	second := accounts.Account{ID: secondID, Enabled: true, DisplayName: "Conflicting sender", PrimarySender: profile.PrimarySender,
		SenderAliases: []string{profile.PrimarySender}, SMTP: &secondSMTP, CredentialBackend: profile.CredentialBackend, Vault: profile.Vault}
	if _, err := store.UpsertWithRetirement(t.Context(), second, 0, nil); err != nil {
		t.Fatal(err)
	}
	input.AccountRef = ""
	conflict := createLinuxReviewedFixtureDraft(t, run, input)
	assertFixtureSendCode(t, run(1, nil, "drafts", "send", conflict.Ref, "--expected-revision", conflict.Revision, "--confirm"), "account_binding_ambiguous")
	if data, delivered := smtp.snapshot(); data != 0 || len(delivered) != 0 {
		t.Fatal("disabled or ambiguous sender reached SMTP")
	}
}

func TestLinuxMirrorReceiptFailureRetainsCompletedEffects(t *testing.T) {
	root, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	draft := createLinuxReviewedFixtureDraft(t, run, mail.DraftInput{AccountRef: account,
		From: "reader@example.invalid", Subject: "receipt failure", Body: "Verified before receipt publication.",
		To: []mail.Recipient{{Address: "to@example.invalid"}}})
	receipt := filepath.Join(root, "data", "mailcli", "drafts", draft.Ref+".send-receipt")
	imap.mu.Lock()
	imap.sending.beforeAppendAck = func() error { return os.Mkdir(receipt, 0o700) }
	imap.mu.Unlock()
	failed := run(1, nil, "drafts", "send", draft.Ref, "--expected-revision", draft.Revision, "--confirm")
	assertFixtureSendCode(t, failed, "send_receipt_persist_failed")
	if failed.Data.SendResult == nil || !failed.Data.SendResult.SubmissionAccepted || !failed.Data.SendResult.SentCopyObserved ||
		!failed.Data.SendResult.DraftRetained || failed.Data.SendResult.Receipt != nil {
		t.Fatalf("local receipt failure lost independently proved effects: %+v", failed.Data.SendResult)
	}
	info, err := os.Lstat(receipt)
	if err != nil || !info.IsDir() {
		t.Fatal("the fixture receipt obstruction was not present")
	}
	if err := os.Remove(receipt); err != nil {
		t.Fatal(err)
	}
	healed := run(0, nil, "drafts", "reconcile", draft.Ref).Data.SendResult
	assertFixtureSentResult(t, healed, draft.Revision, true, true)
	if healed.AttemptID != failed.Data.SendResult.AttemptID {
		t.Fatal("receipt recovery lost the original attempt identity")
	}
	if data, delivered := smtp.snapshot(); data != 1 || len(delivered) != 1 || len(imap.snapshot("Sent").messages) != 1 {
		t.Fatal("receipt recovery replayed SMTP or APPEND")
	}
}

func TestLinuxMirrorAdoptsDraftsAndSendsThreadedReplies(t *testing.T) {
	root, imap, smtp, account, run := newLinuxReviewedSendFixture(t)
	parentHeader := "From: source@example.invalid\r\nTo: reader@example.invalid\r\nCc: other@example.invalid\r\n" +
		"Subject: Existing thread\r\nMessage-ID: <fixture-parent@example.invalid>\r\nReferences: <fixture-root@example.invalid>\r\n\r\n"
	draftHeader := "From: reader@example.invalid\r\nTo: to@example.invalid\r\nSubject: Remote draft\r\n" +
		"Message-ID: <fixture-draft@example.invalid>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=draft\r\n\r\n"
	attachment := []byte{0x10, 0, 0x42, 0x88, 0xff}
	const originalPlain = "Alternative wording reserved for plain text."
	const originalHTML = "<p>Remote <strong>rich draft</strong>.</p>"
	draftRaw := draftHeader + "--draft\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + originalPlain +
		"\r\n--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + originalHTML + "\r\n--alt--\r\n--draft\r\n" +
		"Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=keep.bin\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(attachment) + "\r\n--draft--\r\n"
	incomplete := strings.Replace(draftHeader, "fixture-draft@", "fixture-incomplete@", 1)
	imap.mu.Lock()
	inbox := imap.boxes["INBOX"]
	inbox.messages, inbox.next = []mirrorFixtureMessage{{uid: 1, modseq: 51, header: parentHeader, source: parentHeader + "A parent.\r\n"}}, 2
	imap.boxes["Drafts"] = &mirrorFixtureBox{validity: 102, next: 3, modseq: 52, messages: []mirrorFixtureMessage{
		{uid: 1, modseq: 51, header: draftHeader, source: draftRaw, flags: []string{`\Draft`}},
		{uid: 2, modseq: 52, header: incomplete, source: incomplete + "--different-boundary\r\n", flags: []string{`\Draft`}},
	}}
	imap.mu.Unlock()
	run(0, nil, "sync", "--account", account)
	identity, err := mailref.DecodeAccount(account)
	if err != nil {
		t.Fatal(err)
	}
	list := func(mailbox string, count int) map[uint32]string {
		t.Helper()
		box, err := mailref.EncodeMailbox(identity.AccountID, []string{mailbox})
		if err != nil {
			t.Fatal(err)
		}
		response := run(0, nil, "messages", "list", "--offline", "--mailbox", box)
		var page mail.MessagePage
		if response.Data.Page == nil || json.Unmarshal(encodedPage(t, response.Data.Page), &page) != nil || len(page.Messages) != count {
			t.Fatalf("fixture did not synchronize %d members of %s", count, mailbox)
		}
		refs := make(map[uint32]string, count)
		for _, row := range page.Messages {
			parsed, err := mailref.DecodeMessage(row.Ref)
			if err != nil {
				t.Fatal(err)
			}
			refs[parsed.ExpectedIMAPUID] = row.Ref
		}
		return refs
	}
	source := list("INBOX", 1)[1]
	drafts := list("Drafts", 2)
	opened := run(0, nil, "drafts", "open", drafts[1], "--offline", "--view", "full").Data.Message
	if opened == nil || !opened.ContentComplete || len(opened.Attachments) != 1 {
		t.Fatalf("offline draft open lost its real source: %+v", opened)
	}
	imap.mu.Lock()
	imap.boxes["AlternateDrafts"] = &mirrorFixtureBox{validity: 103, next: 1, modseq: 51}
	imap.mu.Unlock()
	run(0, nil, "sync", "--account", account)
	ambiguous := run(2, nil, "drafts", "adopt", drafts[1], "--offline", "--view", "full")
	assertFixtureSendCode(t, ambiguous, "invalid_reference")
	if ambiguous.Data.Draft != nil || !strings.Contains(ambiguous.Error.Message, "multiple mailboxes") {
		t.Fatal("an ambiguous Drafts role produced a local draft")
	}
	if got := run(0, nil, "drafts", "list").Data.Drafts; got == nil || len(*got) != 0 {
		t.Fatal("ambiguous adoption changed local drafts")
	}
	profiles := accounts.NewStore(statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")})
	catalog, err := profiles.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	profile, err := catalog.Find(identity.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	profile.MailboxPolicy.Roles.Drafts = "Drafts"
	if _, err := profiles.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	adopted := run(0, nil, "drafts", "adopt", drafts[1], "--offline", "--view", "full").Data.Draft
	if adopted == nil || adopted.AccountRef != account || len(adopted.Attachments) != 1 ||
		adopted.Body != originalPlain || adopted.BodyFormat != mail.DraftBodyHTML ||
		adopted.BodySource != originalHTML || !strings.Contains(adopted.BodyHTML, "<strong>rich draft</strong>") ||
		adopted.Attachments[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256(attachment)) ||
		imap.snapshot("Drafts").messages[0].source != draftRaw {
		t.Fatalf("draft adoption lost its account, attachment hash or remote original: %+v", adopted)
	}
	updated := run(0, []byte(`{"subject":"Updated adopted draft"}`), "drafts", "update", adopted.Ref,
		"--expected-revision", adopted.Revision, "--input", "-", "--view", "full").Data.Draft
	if updated == nil || updated.Revision == adopted.Revision || updated.Body != originalPlain ||
		updated.BodyHTML != adopted.BodyHTML || len(updated.Attachments) != 1 || updated.Attachments[0].SHA256 != adopted.Attachments[0].SHA256 {
		t.Fatalf("a subject-only edit changed independent MIME alternatives or attachment evidence: %+v", updated)
	}
	refused := run(1, nil, "drafts", "adopt", drafts[2], "--offline", "--view", "full")
	if refused.OK || refused.Data.Draft != nil {
		t.Fatal("an incomplete remote draft became a publishable local draft")
	}
	current := run(0, nil, "drafts", "list").Data.Drafts
	if current == nil || len(*current) != 1 {
		t.Fatal("incomplete adoption left a draft behind")
	}
	forward := run(0, nil, "messages", "forward", source, "--offline", "--to", "forward@example.invalid",
		"--body", "A forwarded review.", "--view", "full").Data.Draft
	if forward == nil || forward.Kind != mail.DraftKindForward || forward.AccountRef != account {
		t.Fatalf("offline forward lost its source account: %+v", forward)
	}
	reply := run(0, nil, "messages", "reply", source, "--offline", "--all", "--body", "A reviewed response.", "--view", "full").Data.Draft
	if reply == nil || reply.AccountRef != account || reply.From != "reader@example.invalid" || len(reply.To) != 1 || len(reply.CC) != 1 ||
		reply.To[0].Address != "source@example.invalid" || reply.CC[0].Address != "other@example.invalid" {
		t.Fatalf("reply-all did not use the selected sender and source identities: %+v", reply)
	}
	result := run(0, nil, "drafts", "send", reply.Ref, "--expected-revision", reply.Revision, "--confirm").Data.SendResult
	assertFixtureSentResult(t, result, reply.Revision, true, true)
	count, delivered := smtp.snapshot()
	if count != 1 || len(delivered) != 1 {
		t.Fatal("the reply did not produce exactly one recipient observation")
	}
	message, err := stdmail.ReadMessage(strings.NewReader(delivered[0].rfc822))
	if err != nil || message.Header.Get("In-Reply-To") != "<fixture-parent@example.invalid>" ||
		message.Header.Get("References") != "<fixture-root@example.invalid> <fixture-parent@example.invalid>" {
		t.Fatalf("the SMTP reply lost its RFC ancestry: %v", err)
	}
}

func newLinuxReviewedSendFixture(t *testing.T) (string, *linuxMirrorFixture, *linuxSubmissionFixture, string, func(int, []byte, ...string) envelope) {
	t.Helper()
	root := t.TempDir()
	imap, imapPort, ca := newLinuxMirrorFixture(t, root, false)
	imap.mu.Lock()
	imap.sending = &mirrorFixtureSending{}
	imap.boxes["INBOX"].messages, imap.boxes["INBOX"].next = nil, 1
	imap.boxes["Sent"].messages, imap.boxes["Sent"].next = nil, 1
	imap.mu.Unlock()
	smtp, smtpPort := newLinuxSubmissionFixture(t, imap)
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "reader@example.invalid",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: imapPort, Username: "reader", TLSMode: accounts.TLSImplicit},
		SMTP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: smtpPort, Username: "send-fixture", TLSMode: accounts.TLSImplicit},
	})
	if err != nil {
		t.Fatal(err)
	}
	setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, configuration, []string{mirrorFixturePassword, fixtureSubmissionPassword, private},
		0, time.Minute, nil, "accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service",
		"--vault-recipient", public, "--imap-credential-fd", "3", "--smtp-credential-fd", "4", "--unlock-fd", "5", "--json")
	if setup.Data.AccountChange == nil || setup.Data.AccountChange.Ref == "" {
		t.Fatal("the fixture did not create a split-credential Linux account")
	}
	run := func(exit int, input []byte, args ...string) envelope {
		t.Helper()
		args = append(slices.Clone(args), "--json")
		var descriptors []string
		if args[0] == "sync" || args[0] == "doctor" && slices.Contains(args, "--live") ||
			args[0] == "drafts" && (args[1] == "send" || args[1] == "reconcile") ||
			args[0] == "messages" && args[1] == "raw" && !slices.Contains(args, "--offline") {
			args = append(args, "--unlock-fd", "3")
			descriptors = []string{private}
		}
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, input, descriptors, exit, time.Minute, nil, args...)
	}
	return root, imap, smtp, setup.Data.AccountChange.Ref, run
}

func TestLinuxMirrorDoctorProbesTogetherWithoutSending(t *testing.T) {
	_, _, smtp, account, run := newLinuxReviewedSendFixture(t)
	diagnostic := run(0, nil, "doctor", "--account", account, "--live")
	if !hasLinuxDoctorCheck(diagnostic, "account/"+account+"/imap", "pass") ||
		!hasLinuxDoctorCheck(diagnostic, "account/"+account+"/smtp", "pass") {
		t.Fatalf("live doctor did not prove both independent legs: %+v", diagnostic.Data.Checks)
	}
	if data, delivered := smtp.snapshot(); data != 0 || len(delivered) != 0 {
		t.Fatal("live doctor submitted an SMTP message")
	}
}

func createLinuxReviewedFixtureDraft(t *testing.T, run func(int, []byte, ...string) envelope, input mail.DraftInput) *mail.Draft {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	draft := run(0, raw, "drafts", "create", "--input", "-", "--view", "full").Data.Draft
	if draft == nil || draft.Ref == "" || draft.Revision == "" {
		t.Fatal("the CLI did not persist a reviewable draft")
	}
	return draft
}

func editLinuxReviewedFixtureDraft(t *testing.T, root, ref string, input mail.DraftInput) *mail.Draft {
	t.Helper()
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	document, editor := filepath.Join(root, "editor-input.json"), filepath.Join(root, "review-editor")
	if err := os.WriteFile(document, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(editor, []byte("#!/bin/sh\n[ -t 0 ] || exit 20\ncat \"$1\" > \"$2\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var output, stderr bytes.Buffer
	directory := filepath.Join(root, "data", "mailcli", "drafts")
	if code := runDraftEditWithTestTerminal(t, directory, []string{"drafts", "edit", ref, "--editor", editor, "--editor-arg", document,
		"--view", "full", "--json"}, &output, &stderr); code != 0 {
		t.Fatalf("native PTY edit exited %d: %s", code, stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(output.Bytes(), &response); err != nil || response.Data.Draft == nil {
		t.Fatalf("PTY edit did not return a reviewed draft: %v", err)
	}
	return response.Data.Draft
}

func assertFixtureSendCode(t *testing.T, value envelope, code string) {
	t.Helper()
	if value.OK || value.Error == nil || value.Error.Code != code {
		t.Fatalf("expected %s, got %+v", code, value.Error)
	}
}

func assertFixtureSentResult(t *testing.T, result *mail.SendResult, revision string, submissionAccepted, appended bool) {
	t.Helper()
	if result == nil || result.Receipt == nil || result.Outcome != mail.SendOutcomeSent || !result.SentCopyObserved ||
		result.SubmissionAccepted != submissionAccepted || result.DraftRetained || result.Receipt.DraftRevision != revision ||
		result.Receipt.SentMailbox != "Sent" || result.Receipt.UIDValidity != 26 || result.Receipt.UID == 0 || result.Receipt.SentAppended != appended {
		t.Fatalf("unexpected reviewed send receipt: %+v", result)
	}
	ref, err := mailref.DecodeServer(result.SentRef)
	if err != nil || result.Receipt.SentRef != result.SentRef || ref.Scope == nil || ref.Scope.MailboxName != "Sent" ||
		!slices.Equal(ref.MailboxPath, []string{"Sent"}) || ref.UIDValidity != 26 || ref.UID != result.Receipt.UID {
		t.Fatalf("sent_ref %q (receipt %q) decodes to %+v, %v", result.SentRef, result.Receipt.SentRef, ref, err)
	}
}

func parseLinuxFixtureMIME(t *testing.T, raw string) (stdmail.Header, string, [sha256.Size]byte) {
	t.Helper()
	message, err := stdmail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var attachmentHash [sha256.Size]byte
	var body string
	var readPart func(stdmail.Header, io.Reader)
	readPart = func(header stdmail.Header, source io.Reader) {
		media, params, err := mime.ParseMediaType(header.Get("Content-Type"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(media, "multipart/") {
			reader := multipart.NewReader(source, params["boundary"])
			for {
				part, err := reader.NextRawPart()
				if errors.Is(err, io.EOF) {
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				readPart(stdmail.Header(part.Header), part)
				if err := part.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
		switch header.Get("Content-Transfer-Encoding") {
		case "quoted-printable":
			source = quotedprintable.NewReader(source)
		case "base64":
			source = base64.NewDecoder(base64.StdEncoding, source)
		}
		data, err := io.ReadAll(source)
		if err != nil {
			t.Fatal(err)
		}
		if disposition, _, _ := mime.ParseMediaType(header.Get("Content-Disposition")); disposition == "attachment" {
			attachmentHash = sha256.Sum256(data)
		} else if media == "text/plain" {
			body = strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		}
	}
	readPart(message.Header, message.Body)
	return message.Header, body, attachmentHash
}

func newLinuxSubmissionFixture(t *testing.T, imap *linuxMirrorFixture) (*linuxSubmissionFixture, int) {
	t.Helper()
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(certificate.Close)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certificate.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	fixture := &linuxSubmissionFixture{imap: imap, mode: "accept"}
	var sessions sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			connection, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					t.Error(err)
				}
				return
			}
			sessions.Go(func() {
				if err := fixture.serve(connection); err != nil && !errors.Is(err, io.EOF) {
					t.Error(err)
				}
			})
		}
	}()
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
		<-done
		sessions.Wait()
	})
	return fixture, listener.Addr().(*net.TCPAddr).Port
}

func (fixture *linuxSubmissionFixture) setMode(mode string) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.mode = mode
}

func (fixture *linuxSubmissionFixture) snapshot() (int, []linuxFixtureDelivery) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return fixture.data, slices.Clone(fixture.deliveries)
}

func (fixture *linuxSubmissionFixture) serve(connection net.Conn) (resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, connection.Close()) }()
	if err := connection.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		return err
	}
	if _, err := io.WriteString(connection, "220 fixture ESMTP ready\r\n"); err != nil {
		return err
	}
	reader := bufio.NewReader(connection)
	var delivery linuxFixtureDelivery
	authenticated := false
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimSuffix(line, "\r\n")
		var reply string
		switch {
		case strings.HasPrefix(line, "EHLO "):
			reply = "250-fixture\r\n250-8BITMIME\r\n250 AUTH PLAIN\r\n"
		case strings.HasPrefix(line, "AUTH PLAIN "):
			expected := base64.StdEncoding.EncodeToString([]byte("\x00send-fixture\x00" + fixtureSubmissionPassword))
			authenticated = line == "AUTH PLAIN "+expected
			if !authenticated {
				return errors.New("fixture did not receive the independent SMTP credential")
			}
			reply = "235 2.7.0 authenticated\r\n"
		case strings.HasPrefix(line, "MAIL FROM:<") && authenticated:
			delivery.from, _, _ = strings.Cut(strings.TrimPrefix(line, "MAIL FROM:<"), ">")
			reply = "250 2.1.0 sender accepted\r\n"
		case strings.HasPrefix(line, "RCPT TO:<") && authenticated:
			address, _, _ := strings.Cut(strings.TrimPrefix(line, "RCPT TO:<"), ">")
			delivery.recipients = append(delivery.recipients, address)
			reply = "250 2.1.5 recipient accepted\r\n"
		case line == "DATA" && authenticated && delivery.from != "" && len(delivery.recipients) > 0:
			fixture.mu.Lock()
			mode := fixture.mode
			fixture.data++
			fixture.mu.Unlock()
			if mode == "reject" {
				reply = "554 5.7.1 fixture rejected DATA before content\r\n"
				break
			}
			if _, err := io.WriteString(connection, "354 end with dot\r\n"); err != nil {
				return err
			}
			raw, err := readLinuxFixtureSMTPData(reader)
			if err != nil {
				return err
			}
			delivery.rfc822 = raw
			fixture.mu.Lock()
			fixture.deliveries = append(fixture.deliveries, delivery)
			fixture.mu.Unlock()
			switch mode {
			case "lose-acceptance":
				return io.EOF
			case "auto-file":
				if err := fixture.imap.fileSentMessage(raw, false); err != nil {
					return err
				}
			case "wrong-auto-file":
				if err := fixture.imap.fileSentMessage(strings.Replace(raw, "reviewed body", "different body", 1), false); err != nil {
					return err
				}
			}
			reply = "250 2.0.0 fixture accepted and delivered\r\n"
		case line == "QUIT":
			_, err := io.WriteString(connection, "221 closing\r\n")
			return err
		default:
			verb, _, _ := strings.Cut(line, " ")
			return fmt.Errorf("fixture received an unexpected SMTP verb %q", verb)
		}
		if _, err := io.WriteString(connection, reply); err != nil {
			return err
		}
	}
}

func readLinuxFixtureSMTPData(reader *bufio.Reader) (string, error) {
	var raw strings.Builder
	for raw.Len() <= 4<<20 {
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", err
		}
		if line == ".\r\n" {
			return raw.String(), nil
		}
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		raw.WriteString(line)
	}
	return "", errors.New("the SMTP fixture exceeded its input bound")
}
