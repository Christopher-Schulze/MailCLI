package mail

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

type stubSubmitter struct {
	calls       int
	lastHost    string
	lastPort    int
	lastFrom    string
	lastTo      []string
	lastMessage []byte
	evidence    transport.SubmitEvidence
	err         error
	submitHook  func(context.Context)
}

func (s *stubSubmitter) Submit(
	ctx context.Context,
	cfg transport.SubmitConfig,
	from string,
	rcpts []string,
	message []byte,
) (transport.SubmitEvidence, error) {
	s.calls++
	s.lastHost, s.lastPort, s.lastFrom, s.lastTo = cfg.Host, cfg.Port, from, rcpts
	s.lastMessage = append(s.lastMessage[:0], message...)
	if start := strings.Index(string(message), "Message-ID: "); start >= 0 {
		line := string(message[start+len("Message-ID: "):])
		if before, _, ok := strings.Cut(line, "\r"); ok {
			s.evidence.MessageID = strings.TrimSpace(before)
		}
	}
	if s.submitHook != nil {
		s.submitHook(ctx)
	}
	return s.evidence, s.err
}

type streamingSubmitter struct {
	stubSubmitter
	readerCalls          int
	readerSize           int64
	closeReaderAfterSend bool
}

func (s *streamingSubmitter) SubmitReader(
	_ context.Context, _ transport.SubmitConfig, _ string, _ []string, messageID string, reader io.ReadSeeker, size int64,
) (transport.SubmitEvidence, error) {
	s.readerCalls++
	s.readerSize = size
	payload, err := io.ReadAll(reader)
	if err != nil {
		return transport.SubmitEvidence{}, err
	}
	if int64(len(payload)) != size {
		return transport.SubmitEvidence{}, errors.New("stream size mismatch")
	}
	s.evidence.MessageID = messageID
	if s.closeReaderAfterSend {
		closer, ok := reader.(io.Closer)
		if !ok {
			return transport.SubmitEvidence{}, errors.New("stream reader is not closable")
		}
		if err := closer.Close(); err != nil {
			return transport.SubmitEvidence{}, err
		}
	}
	return s.evidence, s.err
}

type stubMirror struct {
	calls       int
	lastID      string
	lastMessage []byte
	evidence    transport.AppendEvidence
	err         error
	appendHook  func(context.Context)
}

func (s *stubMirror) AppendToSent(
	ctx context.Context,
	_ transport.ImapConfig,
	message []byte,
	messageID string,
) (transport.AppendEvidence, error) {
	s.calls++
	s.lastID = messageID
	s.lastMessage = append(s.lastMessage[:0], message...)
	if s.appendHook != nil {
		s.appendHook(ctx)
	}
	return s.evidence, s.err
}

type streamingMirror struct {
	stubMirror
	readerCalls int
	readerSize  int64
}

func (s *streamingMirror) AppendToSentReader(
	_ context.Context, _ transport.ImapConfig, reader io.Reader, size int64, messageID string,
) (transport.AppendEvidence, error) {
	s.readerCalls++
	s.readerSize = size
	payload, err := io.ReadAll(reader)
	if err != nil {
		return transport.AppendEvidence{}, err
	}
	if int64(len(payload)) != size {
		return transport.AppendEvidence{}, errors.New("stream size mismatch")
	}
	s.lastMessage = append(s.lastMessage[:0], payload...)
	s.lastID = messageID
	return s.evidence, s.err
}

type stubCredentials struct {
	password string
	loadErr  error
	loadHook func()
}

func (c *stubCredentials) Load(string) (string, error) {
	if c.loadErr != nil {
		return "", c.loadErr
	}
	if c.loadHook != nil {
		c.loadHook()
	}
	return c.password, nil
}

func (c *stubCredentials) Store(string, string) error { return nil }

func (c *stubCredentials) Delete(string) error { return nil }

func newTransportService(
	root string,
	submitter *stubSubmitter,
	mirror *stubMirror,
	credentials transport.CredentialStore,
) *Service {
	return NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: credentials,
	})
}

func createTransportDraft(t *testing.T, service *Service) Draft {
	t.Helper()
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Send test", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	return draft
}

func sendTransportStubs() (*stubSubmitter, *stubMirror) {
	return &stubSubmitter{
		evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK", MessageID: "<abc123@icloud.com>"},
	}, &stubMirror{
		evidence: transport.AppendEvidence{Mailbox: "Sent", Appended: true},
	}
}

type bindingSubmitter struct {
	stubSubmitter
	username string
}

func (s *bindingSubmitter) Submit(
	ctx context.Context,
	cfg transport.SubmitConfig,
	from string,
	rcpts []string,
	message []byte,
) (transport.SubmitEvidence, error) {
	s.username = cfg.Username
	return s.stubSubmitter.Submit(ctx, cfg, from, rcpts, message)
}

type bindingMirror struct {
	stubMirror
	username string
}

func (s *bindingMirror) AppendToSent(
	ctx context.Context,
	cfg transport.ImapConfig,
	message []byte,
	messageID string,
) (transport.AppendEvidence, error) {
	s.username = cfg.Username
	return s.stubMirror.AppendToSent(ctx, cfg, message, messageID)
}

type bindingCredentials struct {
	passwords map[string]string
	lookups   []string
}

func (c *bindingCredentials) Load(account string) (string, error) {
	c.lookups = append(c.lookups, account)
	return c.passwords[account], nil
}

func (c *bindingCredentials) Store(account, password string) error {
	if c.passwords == nil {
		c.passwords = make(map[string]string)
	}
	c.passwords[account] = password
	return nil
}

func (c *bindingCredentials) Delete(account string) error {
	delete(c.passwords, account)
	return nil
}

func TestDeliverViaTransportUsesBoundCredentialForAlias(t *testing.T) {
	accountRef, err := mailref.EncodeAccount("ACCOUNT-1")
	if err != nil {
		t.Fatalf("EncodeAccount() error = %v", err)
	}
	submitter := &bindingSubmitter{evidence: transport.SubmitEvidence{MessageID: "<bound@icloud.com>"}}
	mirror := &bindingMirror{evidence: transport.AppendEvidence{Mailbox: "Sent", Appended: true}}
	credentials := &bindingCredentials{passwords: map[string]string{"login@icloud.com": "secret"}}
	bindings := &memoryAccountBindingStore{document: AccountBindingFile{
		Version:  AccountBindingVersion,
		Bindings: []AccountBinding{{AccountID: "ACCOUNT-1", SenderAliases: []string{"alias@icloud.com"}, CredentialAccount: "login@icloud.com"}},
	}}
	_, err = DeliverViaTransport(context.Background(), SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: credentials, AccountBindings: bindings,
	}, Draft{
		AccountRef: accountRef, From: "alias@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Bound", Body: "Body",
	})
	if err != nil {
		t.Fatalf("DeliverViaTransport() error = %v", err)
	}
	if submitter.username != "login@icloud.com" || mirror.username != "login@icloud.com" ||
		len(credentials.lookups) != 1 || credentials.lookups[0] != "login@icloud.com" {
		t.Fatalf("credential identity submit=%q mirror=%q lookups=%v", submitter.username, mirror.username, credentials.lookups)
	}
}

func TestDeliverViaTransportExposesDirectSendBoundary(t *testing.T) {
	submitter, mirror := sendTransportStubs()
	mirror.evidence.UIDValidity = 77
	mirror.evidence.UID = 42
	evidence, err := DeliverViaTransport(context.Background(), SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"},
	}, Draft{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Boundary", Body: "Body",
	})
	if err != nil {
		t.Fatalf("DeliverViaTransport() error = %v", err)
	}
	if submitter.calls != 1 || mirror.calls != 1 ||
		evidence.ServerResponse != "250 2.0.0 OK" ||
		evidence.MessageID == "" || evidence.MirrorMailbox != "Sent" || !evidence.MirrorAppended ||
		evidence.MirrorUIDValidity != 77 || evidence.MirrorUID != 42 {
		t.Fatalf("DeliverViaTransport() evidence = %+v, submitter = %+v, mirror = %+v", evidence, submitter, mirror)
	}
}

func assertNoSendClaim(t *testing.T, root string, ref string) {
	t.Helper()
	path, err := sendClaimPath(root, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("send claim still exists: %v", err)
	}
}

func TestDeliverViaTransportRetainsAcceptanceAfterSubmissionReaderCloseFailure(t *testing.T) {
	submitter := &streamingSubmitter{
		evidence:             transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"},
		closeReaderAfterSend: true,
	}
	mirror := &stubMirror{
		err: &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "Sent unavailable"},
	}
	evidence, err := DeliverViaTransport(context.Background(), SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"},
	}, Draft{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Close failure", Body: "Body",
	})
	if err == nil || !strings.Contains(err.Error(), "file already closed") ||
		!strings.Contains(err.Error(), "Sent unavailable") {
		t.Fatalf("DeliverViaTransport() error = %v, want submission close and mirror diagnostics", err)
	}
	if !evidence.SubmissionAccepted || evidence.MessageID == "" || submitter.readerCalls != 1 || mirror.calls != 1 {
		t.Fatalf("DeliverViaTransport() evidence = %+v, submitter = %+v, mirror calls = %d", evidence, submitter, mirror.calls)
	}
}

func TestSendDraftRetainsAcceptanceAfterSubmissionReaderCloseFailure(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter := &streamingSubmitter{
		evidence:             transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"},
		closeReaderAfterSend: true,
	}
	mirror := &stubMirror{
		err: &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "Sent unavailable"},
	}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"},
	})
	draft := createTransportDraft(t, service)

	result, sendErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(sendErr) != transport.CodeIMAPAppendFailed || result.Outcome != SendOutcomeMirrorPending ||
		!result.Accepted || !result.SubmissionAccepted || !result.DraftRetained || submitter.readerCalls != 1 || mirror.calls != 1 {
		t.Fatalf("SendDraft() = %+v, error = %v, submitter = %+v, mirror calls = %d", result, sendErr, submitter, mirror.calls)
	}
	if sendErr == nil || !strings.Contains(sendErr.Error(), "file already closed") {
		t.Fatalf("SendDraft() error = %v, want submission reader close diagnostic", sendErr)
	}
	retained, getErr := service.GetDraft(context.Background(), draft.Ref)
	if getErr != nil || retained.SendAttempt == nil || !retained.SendAttempt.AcceptedByMail ||
		retained.SendAttempt.Transport == nil || !retained.SendAttempt.Transport.SubmissionAccepted ||
		retained.SendAttempt.Transport.ServerResponse != "250 2.0.0 OK" {
		t.Fatalf("retained send attempt = %+v, error = %v, want accepted evidence", retained.SendAttempt, getErr)
	}

	restartSubmitter := &streamingSubmitter{
		evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"}}
	restartMirror := &stubMirror{}
	restarted := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: restartSubmitter, Mirror: restartMirror, Credentials: &stubCredentials{password: "secret"},
	})
	retry, retryErr := restarted.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(retryErr) != "send_mirror_pending" || !retry.Replayed || !retry.Accepted ||
		!retry.SubmissionAccepted || !retry.DraftRetained || restartSubmitter.readerCalls != 0 ||
		restartSubmitter.calls != 0 || restartMirror.calls != 0 || submitter.readerCalls != 1 || mirror.calls != 1 {
		t.Fatalf("replayed SendDraft() after restart = %+v, error = %v, submitter = %+v, mirror = %+v", retry, retryErr, restartSubmitter, restartMirror)
	}
}

func TestSendDraftPreservesRejectedAndUnknownSubmissionWithReaderCloseFailure(t *testing.T) {
	for _, test := range []struct {
		name          string
		submitErr     error
		wantCode      string
		wantOutcome   SendOutcome
		wantRetained  bool
		wantRetryCall bool
	}{
		{
			name:          "definitive rejection",
			submitErr:     &transport.TransportError{Code: transport.CodeSMTPRejected, Message: "550 rejected"},
			wantCode:      transport.CodeSMTPRejected,
			wantRetryCall: true,
		},
		{
			name: "unknown final reply",
			submitErr: &transport.SubmissionError{
				Stage: "final_reply", Err: &transport.TransportError{Code: transport.CodeSMTPTimeout, Message: "final reply timed out"},
			},
			wantCode:     transport.CodeSMTPSubmissionUnknown,
			wantOutcome:  SendOutcomeUnknown,
			wantRetained: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			submitter := &streamingSubmitter{
				evidence:             transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"},
				closeReaderAfterSend: true,
			}
			submitter.err = test.submitErr
			service := NewServiceWithTransport(nil, root, SendTransport{
				Submitter: submitter, Mirror: &stubMirror{}, Credentials: &stubCredentials{password: "secret"},
			})
			draft := createTransportDraft(t, service)

			result, sendErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
			if errorCode(sendErr) != test.wantCode || result.Outcome != test.wantOutcome ||
				result.DraftRetained != test.wantRetained || submitter.readerCalls != 1 {
				t.Fatalf("SendDraft() = %+v, error = %v, reader calls = %d", result, sendErr, submitter.readerCalls)
			}
			if sendErr == nil || !strings.Contains(sendErr.Error(), "file already closed") {
				t.Fatalf("SendDraft() error = %v, want reader close diagnostic", sendErr)
			}
			if test.wantRetained {
				retained, getErr := service.GetDraft(context.Background(), draft.Ref)
				if getErr != nil || retained.SendAttempt == nil || retained.SendAttempt.Outcome != SendOutcomeUnknown {
					t.Fatalf("retained send attempt = %+v, error = %v, want unknown outcome", retained.SendAttempt, getErr)
				}
				return
			}
			assertNoSendClaim(t, root, draft.Ref)
			if test.wantRetryCall {
				if _, retryErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(retryErr) != test.wantCode || submitter.readerCalls != 2 {
					t.Fatalf("retry SendDraft() error = %v, reader calls = %d, want definitive retry", retryErr, submitter.readerCalls)
				}
			}
		})
	}
}

func TestSendDraftRejectsInvalidStoredRecipient(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	draft.To[0].Address = "not an address"
	if err := refreshDraftRevision(&draft); err != nil {
		t.Fatal(err)
	}
	if err := writeDraftFile(root, draft); err != nil {
		t.Fatalf("writeDraftFile() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "invalid_argument" {
		t.Fatalf("SendDraft() error = %v, want invalid_argument", err)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("submission calls = %d, mirror calls = %d", submitter.calls, mirror.calls)
	}
}

func TestSendDraftRejectsHistoricalSaveClaimBeforeTransport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	credentialLoads := 0
	service := newTransportService(root, submitter, mirror, &stubCredentials{
		password: "secret",
		loadHook: func() { credentialLoads++ },
	})
	draft := createTransportDraft(t, service)
	baseline := &SendObservationBaseline{
		StoreUUID: "store", MaximumRowID: 1, CapturedUnix: 1, SentMailboxIDs: []int64{1},
	}
	attempt := writeLegacyDraftSaveAttempt(t, root, draft.Ref, baseline)

	draftFile, err := draftPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("draftPath() error = %v", err)
	}
	draftBefore, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatalf("read draft before send error = %v", err)
	}
	saveClaimFile, err := saveClaimPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("saveClaimPath() error = %v", err)
	}
	saveClaimBefore, err := os.ReadFile(saveClaimFile)
	if err != nil {
		t.Fatalf("read save claim before send error = %v", err)
	}

	result, sendErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(sendErr) != "draft_save_retry_blocked" || result != (SendResult{}) {
		t.Fatalf("SendDraft() = %+v, error = %v, want save-claim rejection", result, sendErr)
	}
	if submitter.calls != 0 || mirror.calls != 0 || credentialLoads != 0 {
		t.Fatalf("transport calls submit=%d mirror=%d credential loads=%d", submitter.calls, mirror.calls, credentialLoads)
	}
	if !strings.Contains(sendErr.Error(), attempt.ID) || !strings.Contains(sendErr.Error(), "drafts reconcile") || strings.Contains(sendErr.Error(), "drafts save") {
		t.Fatalf("SendDraft() error = %v, want claim identity and recovery command", sendErr)
	}
	guidance := GuidanceForError("drafts.send", sendErr)
	if guidance.ReplayAllowed || guidance.Recovery.Command != "drafts.reconcile" ||
		len(guidance.Recovery.Args) != 3 || guidance.Recovery.Args[1] != draft.Ref {
		t.Fatalf("historical save recovery guidance = %+v", guidance)
	}
	assertNoSendClaim(t, root, draft.Ref)

	draftAfter, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatalf("read draft after send error = %v", err)
	}
	saveClaimAfter, err := os.ReadFile(saveClaimFile)
	if err != nil {
		t.Fatalf("read save claim after send error = %v", err)
	}
	if !bytes.Equal(draftBefore, draftAfter) || !bytes.Equal(saveClaimBefore, saveClaimAfter) {
		t.Fatal("historical draft or save claim changed after rejected send")
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SaveAttempt == nil || retained.SaveAttempt.ID != attempt.ID {
		t.Fatalf("retained draft = %+v, error = %v, want original save claim", retained, err)
	}
}

func TestSendDraftRejectsDuplicateStoredRecipient(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	draft.CC = []Recipient{{Address: draft.To[0].Address}}
	if err := refreshDraftRevision(&draft); err != nil {
		t.Fatal(err)
	}
	if err := writeDraftFile(root, draft); err != nil {
		t.Fatalf("writeDraftFile() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "invalid_argument" {
		t.Fatalf("SendDraft() error = %v, want invalid_argument", err)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("submission calls = %d, mirror calls = %d", submitter.calls, mirror.calls)
	}
}

func TestSendDraftRetainsUnknownSMTPOutcome(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	submitter.err = &transport.SubmissionError{
		Stage: "final_reply",
		Err:   &transport.TransportError{Code: transport.CodeSMTPTimeout, Message: "SMTP final reply timed out"},
	}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != transport.CodeSMTPSubmissionUnknown || result.Outcome != SendOutcomeUnknown ||
		!result.DraftRetained || submitter.calls != 1 || mirror.calls != 0 {
		t.Fatalf("SendDraft() = %+v, error = %v, submitter calls = %d, mirror calls = %d", result, err, submitter.calls, mirror.calls)
	}
	retained, getErr := service.GetDraft(context.Background(), draft.Ref)
	if getErr != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil ||
		retained.SendAttempt.Transport.SubmissionStage != "final_reply" {
		t.Fatalf("retained attempt = %+v, error = %v", retained.SendAttempt, getErr)
	}
}

func TestSendDraftRetainsClaimWhenContextIsCanceledDuringUnknownSubmission(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	ctx, cancel := context.WithCancel(context.Background())
	submitter.submitHook = func(context.Context) {
		cancel()
	}
	submitter.err = &transport.SubmissionError{
		Stage: "final_reply",
		Err:   &transport.TransportError{Code: transport.CodeSMTPTimeout, Message: "SMTP final reply timed out"},
	}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(ctx, SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != transport.CodeSMTPSubmissionUnknown ||
		result.Outcome != SendOutcomeUnknown || !result.DraftRetained {
		t.Fatalf("SendDraft() = %+v, error = %v, want retained unknown outcome", result, err)
	}
	retained, getErr := service.GetDraft(context.Background(), draft.Ref)
	if getErr != nil || retained.SendAttempt == nil {
		t.Fatalf("retained draft = %+v, error = %v", retained, getErr)
	}
}

func TestReconcileDoesNotReplayUnknownSentAppend(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{
		Code:    transport.CodeIMAPAppendOutcomeUnknown,
		Message: "IMAP APPEND final response timed out",
	}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != transport.CodeIMAPAppendOutcomeUnknown ||
		result.Outcome != SendOutcomeMirrorPending || mirror.calls != 1 {
		t.Fatalf("SendDraft() = %+v, error = %v, mirror calls = %d", result, err, mirror.calls)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil ||
		!retained.SendAttempt.Transport.MirrorOutcomeUnknown {
		t.Fatalf("retained attempt = %+v, error = %v", retained.SendAttempt, err)
	}

	reconciled, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "send_mirror_outcome_unknown" ||
		reconciled.Outcome != SendOutcomeMirrorPending || mirror.calls != 1 {
		t.Fatalf("ReconcileDraft() = %+v, error = %v, mirror calls = %d", reconciled, err, mirror.calls)
	}
	reconciled, err = service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "send_mirror_outcome_unknown" ||
		reconciled.Outcome != SendOutcomeMirrorPending || mirror.calls != 1 {
		t.Fatalf("second ReconcileDraft() = %+v, error = %v, mirror calls = %d", reconciled, err, mirror.calls)
	}
}

func TestReconcileDoesNotReplayJoinedUnknownSentAppend(t *testing.T) {
	for _, test := range []struct {
		name       string
		joinErrors func(error, error) error
	}{
		{name: "unknown first", joinErrors: func(unknown, cleanup error) error {
			return errors.Join(unknown, cleanup)
		}},
		{name: "cleanup first", joinErrors: func(unknown, cleanup error) error {
			return errors.Join(cleanup, unknown)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			submitter, mirror := sendTransportStubs()
			unknown := &transport.TransportError{
				Code:    transport.CodeIMAPAppendOutcomeUnknown,
				Message: "APPEND final response lost",
			}
			cleanup := errors.New("close mirror reader")
			mirror.err = fmt.Errorf("mirror cleanup: %w", test.joinErrors(unknown, cleanup))
			service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
			draft := createTransportDraft(t, service)

			result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
			if errorCode(err) != transport.CodeIMAPAppendOutcomeUnknown ||
				result.Outcome != SendOutcomeMirrorPending || !result.DraftRetained || mirror.calls != 1 {
				t.Fatalf("SendDraft() = %+v, error = %v, mirror calls = %d", result, err, mirror.calls)
			}
			if !strings.Contains(err.Error(), "APPEND final response lost") || !strings.Contains(err.Error(), "close mirror reader") {
				t.Fatalf("joined mirror diagnostics = %v", err)
			}
			retained, getErr := service.GetDraft(context.Background(), draft.Ref)
			if getErr != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil ||
				!retained.SendAttempt.Transport.MirrorOutcomeUnknown {
				t.Fatalf("retained attempt = %+v, error = %v, want unknown mirror outcome", retained.SendAttempt, getErr)
			}

			reconciled, reconcileErr := service.ReconcileDraft(context.Background(), draft.Ref)
			if errorCode(reconcileErr) != "send_mirror_outcome_unknown" ||
				reconciled.Outcome != SendOutcomeMirrorPending || mirror.calls != 1 {
				t.Fatalf("ReconcileDraft() = %+v, error = %v, mirror calls = %d, want replay block", reconciled, reconcileErr, mirror.calls)
			}
		})
	}
}

func TestSendDraftDeliversViaTransportAndMirrors(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if result.Outcome != SendOutcomeSent || !result.Accepted || result.DraftRetained || result.AttemptID == "" {
		t.Fatalf("SendDraft() = %+v", result)
	}
	if submitter.calls != 1 || submitter.lastHost != "smtp.mail.me.com" || submitter.lastPort != 587 ||
		submitter.lastFrom != "sender@icloud.com" ||
		len(submitter.lastTo) != 1 || submitter.lastTo[0] != "recipient@example.com" {
		t.Fatalf("submitter = %+v", submitter)
	}
	if mirror.calls != 1 || mirror.lastID != submitter.evidence.MessageID {
		t.Fatalf("mirror = %+v", mirror)
	}
	if _, err := service.GetDraft(context.Background(), draft.Ref); err == nil {
		t.Fatal("sent draft still exists")
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func TestSendDraftRecoversSpoolAfterCrashBeforeClaim(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	marker := filepath.Join(filepath.Dir(root), "smtp-contacted")

	helper := exec.Command(os.Args[0], "-test.run=^TestSendDraftCrashAfterSpoolPublicationHelper$")
	helper.Env = append(os.Environ(),
		"MAILCLI_SEND_SPOOL_CRASH_HELPER=1",
		"MAILCLI_SEND_SPOOL_CRASH_ROOT="+root,
		"MAILCLI_SEND_SPOOL_CRASH_REF="+draft.Ref,
		"MAILCLI_SEND_SPOOL_CRASH_REVISION="+draft.Revision,
		"MAILCLI_SEND_SPOOL_CRASH_MARKER="+marker,
	)
	output, err := helper.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 86 {
		t.Fatalf("crash helper exit = %v, output = %s; want exit 86 after spool publication", err, output)
	}
	spoolPath := filepath.Join(root, draft.Ref+".send-spool")
	spoolInfo, err := os.Lstat(spoolPath)
	if err != nil || !spoolInfo.Mode().IsRegular() || spoolInfo.Mode().Perm() != 0o600 || spoolInfo.Size() <= 0 {
		t.Fatalf("crash recovery spool info = %v, error = %v", spoolInfo, err)
	}
	if _, err := os.Lstat(filepath.Join(root, draft.Ref+".send-claim")); !os.IsNotExist(err) {
		t.Fatalf("send claim exists after pre-claim crash: %v", err)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("SMTP was contacted before claim creation: %v", err)
	}

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || result.Outcome != SendOutcomeSent || submitter.calls != 1 || mirror.calls != 1 {
		t.Fatalf("restart SendDraft() = %+v, error = %v, submitter/mirror = %d/%d", result, err, submitter.calls, mirror.calls)
	}
	for _, suffix := range []string{".json", ".send-claim", ".send-spool"} {
		if _, err := os.Lstat(filepath.Join(root, draft.Ref+suffix)); !os.IsNotExist(err) {
			t.Fatalf("completed send left %s after recovery: %v", suffix, err)
		}
	}
}

func TestSendDraftCrashAfterSpoolPublicationHelper(t *testing.T) {
	if os.Getenv("MAILCLI_SEND_SPOOL_CRASH_HELPER") != "1" {
		return
	}
	root := os.Getenv("MAILCLI_SEND_SPOOL_CRASH_ROOT")
	ref := os.Getenv("MAILCLI_SEND_SPOOL_CRASH_REF")
	revision := os.Getenv("MAILCLI_SEND_SPOOL_CRASH_REVISION")
	marker := os.Getenv("MAILCLI_SEND_SPOOL_CRASH_MARKER")
	submitter, mirror := sendTransportStubs()
	submitter.submitHook = func(context.Context) {
		if err := os.WriteFile(marker, []byte("contacted"), 0o600); err != nil {
			os.Exit(88)
		}
	}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	service.afterSendRecoverySpoolPublished = func(message *ComposedMessage) {
		if err := message.Remove(); err != nil {
			os.Exit(87)
		}
		os.Exit(86)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: ref, ExpectedRevision: revision}); err != nil {
		os.Exit(89)
	}
	os.Exit(90)
}

func TestSendDraftReplaysImmutableReceiptWithoutTransport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.evidence.UIDValidity = 77
	mirror.evidence.UID = 42
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	first, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || first.Receipt == nil {
		t.Fatalf("first SendDraft() = %+v, error = %v", first, err)
	}
	receiptPath, err := sendReceiptPath(root, draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatalf("ReadFile(receipt) error = %v", err)
	}
	if strings.Contains(string(payload), "Body") || strings.Contains(string(payload), "recipient@example.com") {
		t.Fatalf("receipt contains draft content: %s", payload)
	}

	second, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || !second.Replayed || second.Receipt == nil || submitter.calls != 1 || mirror.calls != 1 {
		t.Fatalf("replayed SendDraft() = %+v, error = %v, submitter = %d, mirror = %d", second, err, submitter.calls, mirror.calls)
	}
	if !sendReceiptsEqual(*first.Receipt, *second.Receipt) || second.Receipt.UIDValidity != 77 || second.Receipt.UID != 42 {
		t.Fatalf("receipt changed across replay: first = %+v, second = %+v", first.Receipt, second.Receipt)
	}
	inspected, err := service.GetSendReceipt(context.Background(), draft.Ref)
	if err != nil || !sendReceiptsEqual(inspected, *first.Receipt) {
		t.Fatalf("GetSendReceipt() = %+v, error = %v", inspected, err)
	}
}

func TestSendDraftRecoversReceiptPersistedBeforeDraftCleanup(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	attempt, err := beginSendAttempt(sendAttemptOptions{
		Root: root, Ref: draft.Ref,
		MessageID:           "<recovered@example.com>",
		EnvelopeFingerprint: envelopeFingerprint(draft, "<recovered@example.com>"),
	})
	if err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	attempt.DraftRevision = draft.Revision
	attempt.InvocationStarted = true
	attempt.AcceptedByMail = true
	attempt.SentStoreObserved = true
	attempt.Outcome = SendOutcomeSent
	attempt.Transport = &TransportEvidence{
		MessageID: "<recovered@example.com>", ServerResponse: "250 2.0.0 OK",
		MirrorMailbox: "Sent", MirrorUIDValidity: 77, MirrorUID: 42,
	}
	attempt.UpdatedAt = time.Now().UTC()
	if err := replaceSendAttempt(context.Background(), root, draft.Ref, attempt); err != nil {
		t.Fatalf("replaceSendAttempt() error = %v", err)
	}
	written, err := ensureSendReceipt(context.Background(), root, draft.Ref, attempt, "")
	if err != nil {
		t.Fatalf("ensureSendReceipt() error = %v", err)
	}
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("Remove(draft) error = %v", err)
	}

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || !result.Replayed || result.Receipt == nil || !sendReceiptsEqual(*result.Receipt, *written) {
		t.Fatalf("recovery SendDraft() = %+v, error = %v", result, err)
	}
	if _, err := service.GetDraft(context.Background(), draft.Ref); errorCode(err) != "not_found" {
		t.Fatalf("recovered draft error = %v, want not_found", err)
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func TestSendDraftRejectsMalformedReceiptWithoutSubmission(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	path, err := sendReceiptPath(root, draft.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"draft_ref":"broken"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(receipt) error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "send_receipt_invalid" {
		t.Fatalf("SendDraft() error = %v, want send_receipt_invalid", err)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("submission calls = %d, mirror calls = %d", submitter.calls, mirror.calls)
	}
}

func TestExpiredSendReceiptIsBlockedAndPruned(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}}, Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	completed := time.Now().UTC().Add(-SendReceiptRetention - time.Hour)
	receipt := SendReceipt{
		DraftRef: draft.Ref, AttemptID: "send_expired", StartedAt: completed.Add(-time.Minute),
		CompletedAt: completed, ExpiresAt: completed.Add(SendReceiptRetention), Outcome: SendOutcomeSent,
		Accepted: true, MessageID: "<expired@example.com>",
	}
	if err := os.Remove(filepath.Join(root, draft.Ref+".json")); err != nil {
		t.Fatalf("Remove(draft) error = %v", err)
	}
	if err := persistSendReceipt(context.Background(), root, draft.Ref, receipt); err != nil {
		t.Fatalf("persistSendReceipt() error = %v", err)
	}
	if _, err := service.GetSendReceipt(context.Background(), draft.Ref); errorCode(err) != "not_found" {
		t.Fatalf("GetSendReceipt() error = %v, want not_found", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "send_receipt_expired" {
		t.Fatalf("SendDraft() error = %v, want send_receipt_expired", err)
	}
	result, err := service.PruneDrafts(context.Background(), PruneDraftsRequest{OlderThan: 24 * time.Hour, Confirm: true})
	if err != nil || len(result.ExpiredReceipts) != 1 || result.ExpiredReceipts[0] != draft.Ref {
		t.Fatalf("PruneDrafts() = %+v, error = %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, draft.Ref+".send-receipt")); !os.IsNotExist(err) {
		t.Fatalf("expired receipt still exists: %v", err)
	}
}

func TestSendDraftRetainsClaimWhenContextIsCanceledDuringMirror(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	ctx, cancel := context.WithCancel(context.Background())
	mirror.appendHook = func(context.Context) {
		cancel()
	}
	mirror.err = errors.New("mirror canceled")
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(ctx, SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "send_mirror_pending" ||
		result.Outcome != SendOutcomeMirrorPending || !result.DraftRetained {
		t.Fatalf("SendDraft() = %+v, error = %v, want retained mirror-pending outcome", result, err)
	}
	retained, getErr := service.GetDraft(context.Background(), draft.Ref)
	if getErr != nil || retained.SendAttempt == nil ||
		retained.SendAttempt.Outcome != SendOutcomeMirrorPending {
		t.Fatalf("retained draft = %+v, error = %v", retained, getErr)
	}
}

func TestSendDraftWithoutTransportIsRejected(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := NewServiceWithDraftRoot(nil, root)
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "send_transport_unavailable" || result.AttemptID != "" {
		t.Fatalf("SendDraft() = %+v, error = %v", result, err)
	}
	inspected, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || inspected.SendAttempt != nil {
		t.Fatalf("GetDraft() = %+v, error = %v", inspected, err)
	}
}

func TestSendDraftMissingCredentialsBlocksSubmission(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{
		loadErr: &OperationError{Code: "keychain_item_not_found", Message: "missing"},
	})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "smtp_credentials_missing" || result.AttemptID != "" {
		t.Fatalf("SendDraft() = %+v, error = %v", result, err)
	}
	if !strings.Contains(err.Error(), "mailcli send setup --from sender@icloud.com") {
		t.Fatalf("SendDraft() error lacks setup remediation: %v", err)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("submitter calls = %d, mirror calls = %d", submitter.calls, mirror.calls)
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func TestSendDraftRejectedSubmissionClearsClaimAndAllowsRetry(t *testing.T) {
	cases := []struct {
		name     string
		message  string
		guidance string
	}{
		{name: "transient", message: "final reply rejected: 451 4.3.0 Greylisted; transient final rejection", guidance: "transient final rejection"},
		{name: "permanent", message: "final reply rejected: 550 5.7.1 Policy rejection; permanent final rejection", guidance: "permanent final rejection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			submitter, mirror := sendTransportStubs()
			submitter.err = &transport.TransportError{Code: transport.CodeSMTPRejected, Message: tc.message}
			service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
			draft := createTransportDraft(t, service)

			result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
			if errorCode(err) != transport.CodeSMTPRejected || result.AttemptID != "" || !strings.Contains(err.Error(), tc.guidance) {
				t.Fatalf("SendDraft() = %+v, error = %v", result, err)
			}
			assertNoSendClaim(t, root, draft.Ref)

			submitter.err = nil
			retry, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
			if err != nil || retry.Outcome != SendOutcomeSent || submitter.calls != 2 {
				t.Fatalf("retry SendDraft() = %+v, error = %v, submits = %d", retry, err, submitter.calls)
			}
		})
	}
}

func TestSendDraftSMTPConnectFailureClearsClaimAndAllowsRetry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	submitter.err = &transport.TransportError{Code: transport.CodeSMTPConnectFailed, Message: "SMTP connection failed before any SMTP command"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != transport.CodeSMTPConnectFailed || result.AttemptID != "" || submitter.calls != 1 {
		t.Fatalf("SendDraft() = %+v, error = %v, submits = %d", result, err, submitter.calls)
	}
	guidance := GuidanceForError("drafts.send", err)
	if guidance.EffectCertainty != EffectNone || guidance.Retryability != RetrySafe || !guidance.ReplayAllowed {
		t.Fatalf("connect failure guidance = %+v, want no effect and a safe replay", guidance)
	}
	assertNoSendClaim(t, root, draft.Ref)

	submitter.err = nil
	retry, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || retry.Outcome != SendOutcomeSent || submitter.calls != 2 {
		t.Fatalf("retry SendDraft() = %+v, error = %v, submits = %d", retry, err, submitter.calls)
	}
}

func TestSendDraftIncompleteSMTPDataClearsClaimAndAllowsRetry(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	submitter.err = &transport.TransportError{Code: transport.CodeSMTPDataIncomplete, Message: "DATA ended before the terminator was attempted"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != transport.CodeSMTPDataIncomplete || result.AttemptID != "" || submitter.calls != 1 {
		t.Fatalf("SendDraft() = %+v, error = %v, submits = %d", result, err, submitter.calls)
	}
	assertNoSendClaim(t, root, draft.Ref)

	submitter.err = nil
	retry, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if err != nil || retry.Outcome != SendOutcomeSent || submitter.calls != 2 {
		t.Fatalf("retry SendDraft() = %+v, error = %v, submits = %d", retry, err, submitter.calls)
	}
}

func TestSendDraftAppendIncompleteReconcilesWithoutResubmitting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendIncomplete, Message: "APPEND ended before the terminating CRLF was attempted"}
	imap := &reconcileImapStub{
		mailboxes:     []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		searchResults: []int{0, 0, 1},
	}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"}, Imap: imap,
	})
	draft := createTransportDraft(t, service)

	result, sendErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(sendErr) != transport.CodeIMAPAppendIncomplete || result.Outcome != SendOutcomeMirrorPending || !result.DraftRetained {
		t.Fatalf("SendDraft() = %+v, error = %v", result, sendErr)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil ||
		retained.SendAttempt.Transport.MirrorOutcomeUnknown {
		t.Fatalf("retained attempt = %+v, error = %v, want known incomplete APPEND", retained.SendAttempt, err)
	}
	imap.uid = 42
	imap.fetchRaw = []byte("From: sender@icloud.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Message-ID: " + retained.SendAttempt.MessageID + "\r\n" +
		"Subject: Send test\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
	if guidance := GuidanceForError("drafts.send", sendErr); guidance.EffectCertainty != EffectPartial || guidance.ReplayAllowed || guidance.Recovery.Action != RecoveryReconcile {
		t.Fatalf("send guidance = %+v, want partial mirror and reconcile", guidance)
	}
	if submitter.calls != 1 || mirror.calls != 1 {
		t.Fatalf("initial calls = submitter:%d mirror:%d", submitter.calls, mirror.calls)
	}

	result, err = service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != transport.CodeIMAPAppendIncomplete || result.Outcome != SendOutcomeMirrorPending || imap.searchCalls != 1 {
		t.Fatalf("first ReconcileDraft() = %+v, error = %v, searches = %d", result, err, imap.searchCalls)
	}
	if guidance := GuidanceForError("drafts.reconcile", err); guidance.Phase != OperationPhaseMirror ||
		guidance.EffectCertainty != EffectNone || guidance.Retryability != RetrySafe ||
		!guidance.ReplayAllowed || guidance.Recovery.Action != RecoveryRetry {
		t.Fatalf("reconcile guidance = %+v, want safe mirror retry", guidance)
	}
	if submitter.calls != 1 || mirror.calls != 2 {
		t.Fatalf("calls after incomplete reconcile = submitter:%d mirror:%d", submitter.calls, mirror.calls)
	}

	mirror.err = nil
	result, err = service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || result.DraftRetained || imap.searchCalls != 3 {
		t.Fatalf("retry ReconcileDraft() = %+v, error = %v, searches = %d", result, err, imap.searchCalls)
	}
	if submitter.calls != 1 || mirror.calls != 3 {
		t.Fatalf("final calls = submitter:%d mirror:%d", submitter.calls, mirror.calls)
	}
}

func TestSendDraftUnsupportedProviderIsRejected(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@unknown.example", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Send test", Body: "Body",
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}

	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "transport_unsupported_provider" {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if submitter.calls != 0 {
		t.Fatalf("submitter calls = %d", submitter.calls)
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func TestSendDraftUsesReplayableStreamingTransport(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attachment := filepath.Join(t.TempDir(), "invoice.txt")
	if err := os.WriteFile(attachment, []byte("attachment bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	submitter := &streamingSubmitter{
		evidence: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK"}}
	mirror := &streamingMirror{
		evidence: transport.AppendEvidence{Mailbox: "Sent", Appended: true}}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"},
	})
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Stream", Body: "Body", Attachments: []string{attachment},
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if submitter.readerCalls != 1 || mirror.readerCalls != 1 || submitter.readerSize <= 0 || submitter.readerSize != mirror.readerSize {
		t.Fatalf("stream calls = submitter:%d mirror:%d sizes:%d/%d", submitter.readerCalls, mirror.readerCalls, submitter.readerSize, mirror.readerSize)
	}
	if submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("legacy calls = submitter:%d mirror:%d", submitter.calls, mirror.calls)
	}
}

func TestSendDraftMirrorPendingKeepsClaimReconcilable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "imap_append_failed" || result.Outcome != SendOutcomeMirrorPending ||
		!result.DraftRetained || result.AttemptID == "" {
		t.Fatalf("SendDraft() = %+v, error = %v", result, err)
	}
	if submitter.calls != 1 {
		t.Fatalf("submitter calls = %d", submitter.calls)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil ||
		retained.SendAttempt.Outcome != SendOutcomeMirrorPending ||
		retained.SendAttempt.Transport == nil ||
		retained.SendAttempt.Transport.MessageID != submitter.evidence.MessageID ||
		retained.SendAttempt.Transport.ServerResponse != submitter.evidence.ServerResponse {
		t.Fatalf("GetDraft() = %+v, error = %v", retained, err)
	}

	replayed, replayErr := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(replayErr) != "send_mirror_pending" || !replayed.Replayed ||
		replayed.AttemptID != result.AttemptID || submitter.calls != 1 {
		t.Fatalf("replay SendDraft() = %+v, error = %v, submits = %d", replayed, replayErr, submitter.calls)
	}

	mirror.err = nil
	reconciled, reconcileErr := service.ReconcileDraft(context.Background(), draft.Ref)
	if reconcileErr != nil || reconciled.Outcome != SendOutcomeSent || !reconciled.Reconciled ||
		reconciled.DraftRetained || reconciled.ObservedMessageRef != "" {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", reconciled, reconcileErr)
	}
	if submitter.calls != 1 {
		t.Fatalf("reconcile resent the submission %d times", submitter.calls-1)
	}
	if mirror.calls != 2 || mirror.lastID != submitter.evidence.MessageID {
		t.Fatalf("mirror = %+v", mirror)
	}
	if _, err := service.GetDraft(context.Background(), draft.Ref); err == nil {
		t.Fatal("reconciled draft still exists")
	}
	assertNoSendClaim(t, root, draft.Ref)
}

func TestReconcileMirrorPendingAdoptsSentAfterAttachmentRemoval(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attachment := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(attachment, []byte("accepted attachment"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	imap := &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		uid:       42,
	}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: submitter, Mirror: mirror, Credentials: &stubCredentials{password: "secret"}, Imap: imap,
	})
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Attachment recovery", Body: "Body", Attachments: []string{attachment},
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != transport.CodeIMAPAppendFailed {
		t.Fatalf("SendDraft() error = %v, want known APPEND failure", err)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil {
		t.Fatalf("GetDraft() = %+v, error = %v", retained, err)
	}
	raw, err := BuildMessage(draft, retained.SendAttempt.MessageID)
	if err != nil {
		t.Fatalf("BuildMessage() error = %v", err)
	}
	imap.fetchRaw = raw
	if err := os.Remove(attachment); err != nil {
		t.Fatalf("Remove(attachment) error = %v", err)
	}
	mirrorCalls := mirror.calls

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || result.DraftRetained || mirror.calls != mirrorCalls {
		t.Fatalf("ReconcileDraft() = %+v, error = %v, mirror calls = %d want %d", result, err, mirror.calls, mirrorCalls)
	}
	if submitter.calls != 1 || imap.searchCalls != 1 || imap.fetchCalls != 1 {
		t.Fatalf("reconciliation calls = submitter:%d search:%d fetch:%d", submitter.calls, imap.searchCalls, imap.fetchCalls)
	}
	spoolPath, err := acceptedMessageSpoolPath(root, draft.Ref)
	if err != nil {
		t.Fatalf("acceptedMessageSpoolPath() error = %v", err)
	}
	if _, err := os.Lstat(spoolPath); !os.IsNotExist(err) {
		t.Fatalf("accepted message spool stat error = %v, want removed spool", err)
	}
}

func TestReconcileMirrorPendingReplaysDurableSpoolAfterRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	attachment := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(attachment, []byte("original attachment"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
		From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Restart recovery", Body: "Body", Attachments: []string{attachment},
	}})
	if err != nil {
		t.Fatalf("CreateDraft() error = %v", err)
	}
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != transport.CodeIMAPAppendFailed {
		t.Fatalf("SendDraft() error = %v, want known APPEND failure", err)
	}
	acceptedBytes := append([]byte(nil), submitter.lastMessage...)
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.RecoverySpool == nil {
		t.Fatalf("retained attempt = %+v, error = %v, want recovery spool", retained.SendAttempt, err)
	}
	digest := sha256.Sum256(acceptedBytes)
	if retained.SendAttempt.RecoverySpool.Size != int64(len(acceptedBytes)) ||
		!strings.EqualFold(retained.SendAttempt.RecoverySpool.SHA256, hex.EncodeToString(digest[:])) {
		t.Fatalf("recovery spool metadata = %+v, want accepted bytes size/hash", retained.SendAttempt.RecoverySpool)
	}
	if err := os.WriteFile(attachment, []byte("changed attachment"), 0o600); err != nil {
		t.Fatalf("WriteFile(changed) error = %v", err)
	}

	restartSubmitter, restartMirror := sendTransportStubs()
	restarted := newTransportService(root, restartSubmitter, restartMirror, &stubCredentials{password: "secret"})
	result, err := restarted.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || result.DraftRetained {
		t.Fatalf("ReconcileDraft() after restart = %+v, error = %v", result, err)
	}
	if restartSubmitter.calls != 0 || restartMirror.calls != 1 || !bytes.Equal(acceptedBytes, restartMirror.lastMessage) {
		t.Fatalf("restart transport = submitter:%d mirror:%d bytes_equal:%t", restartSubmitter.calls, restartMirror.calls, bytes.Equal(acceptedBytes, restartMirror.lastMessage))
	}
}

func TestReconcileMirrorPendingBlocksMissingOrCorruptSpool(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*testing.T, string) string
		wantCode string
	}{
		{
			name: "missing",
			mutate: func(t *testing.T, path string) string {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatalf("Remove(spool) error = %v", err)
				}
				return ""
			},
			wantCode: "send_recovery_spool_missing",
		},
		{
			name: "corrupt",
			mutate: func(t *testing.T, path string) string {
				t.Helper()
				if err := os.WriteFile(path, []byte("corrupt spool"), 0o600); err != nil {
					t.Fatalf("WriteFile(spool) error = %v", err)
				}
				return ""
			},
			wantCode: "send_recovery_spool_changed",
		},
		{
			name: "foreign symlink",
			mutate: func(t *testing.T, path string) string {
				t.Helper()
				target := path + ".foreign"
				if err := os.WriteFile(target, []byte("foreign accepted bytes"), 0o600); err != nil {
					t.Fatalf("WriteFile(foreign target) error = %v", err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatalf("Remove(spool) error = %v", err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("Symlink(spool) error = %v", err)
				}
				return target
			},
			wantCode: "send_recovery_spool_changed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "drafts")
			attachment := filepath.Join(t.TempDir(), "report.txt")
			if err := os.WriteFile(attachment, []byte("spool evidence"), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			submitter, mirror := sendTransportStubs()
			mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
			service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
			draft, err := service.CreateDraft(context.Background(), CreateDraftRequest{Input: DraftInput{
				From: "sender@icloud.com", To: []Recipient{{Address: "recipient@example.com"}},
				Subject: "Spool evidence", Body: "Body", Attachments: []string{attachment},
			}})
			if err != nil {
				t.Fatalf("CreateDraft() error = %v", err)
			}
			if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != transport.CodeIMAPAppendFailed {
				t.Fatalf("SendDraft() error = %v, want known APPEND failure", err)
			}
			spoolPath, err := acceptedMessageSpoolPath(root, draft.Ref)
			if err != nil {
				t.Fatalf("acceptedMessageSpoolPath() error = %v", err)
			}
			foreignPath := test.mutate(t, spoolPath)
			var foreignBytes []byte
			if foreignPath != "" {
				foreignBytes, err = os.ReadFile(foreignPath)
				if err != nil {
					t.Fatalf("ReadFile(foreign target) error = %v", err)
				}
			}
			mirrorCalls := mirror.calls

			result, err := service.ReconcileDraft(context.Background(), draft.Ref)
			if errorCode(err) != test.wantCode || result.Outcome != SendOutcomeMirrorPending || !result.DraftRetained {
				t.Fatalf("ReconcileDraft() = %+v, error = %v, want %s", result, err, test.wantCode)
			}
			var operation *OperationError
			if !errors.As(err, &operation) || operation.UnclaimedSpool != nil {
				t.Fatalf("accepted-spool failure exposed unclaimed evidence: %+v, error = %v", operation, err)
			}
			if mirror.calls != mirrorCalls {
				t.Fatalf("mirror calls = %d, want %d after blocked recovery", mirror.calls, mirrorCalls)
			}
			if foreignPath != "" {
				linkTarget, readErr := os.Readlink(spoolPath)
				if readErr != nil || linkTarget != foreignPath {
					t.Fatalf("accepted spool symlink = %q, error = %v", linkTarget, readErr)
				}
				after, readErr := os.ReadFile(foreignPath)
				if readErr != nil || !bytes.Equal(foreignBytes, after) {
					t.Fatalf("accepted foreign target changed: read error = %v", readErr)
				}
			}
			retained, getErr := service.GetDraft(context.Background(), draft.Ref)
			if getErr != nil || retained.SendAttempt == nil || retained.SendAttempt.Outcome != SendOutcomeMirrorPending {
				t.Fatalf("retained draft = %+v, error = %v", retained, getErr)
			}
		})
	}
}

func TestReconcileMirrorRetryArmsUnknownOutcomeBeforeAppend(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)

	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != transport.CodeIMAPAppendFailed {
		t.Fatalf("SendDraft() error = %v, want known APPEND failure", err)
	}
	first, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || first.SendAttempt == nil || first.SendAttempt.Transport == nil {
		t.Fatalf("GetDraft() = %+v, error = %v", first, err)
	}
	firstMirrorID := first.SendAttempt.Transport.MirrorAttemptID
	if firstMirrorID == "" || first.SendAttempt.Transport.MirrorOutcomeUnknown {
		t.Fatalf("initial mirror evidence = %+v, want armed ID and known failure", first.SendAttempt.Transport)
	}

	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendOutcomeUnknown, Message: "final response lost"}
	if _, err := service.ReconcileDraft(context.Background(), draft.Ref); errorCode(err) != transport.CodeIMAPAppendOutcomeUnknown {
		t.Fatalf("ReconcileDraft() error = %v, want unknown APPEND outcome", err)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil {
		t.Fatalf("retained draft = %+v, error = %v", retained, err)
	}
	if retained.SendAttempt.Transport.MirrorAttemptID == "" ||
		retained.SendAttempt.Transport.MirrorAttemptID == firstMirrorID ||
		!retained.SendAttempt.Transport.MirrorOutcomeUnknown {
		t.Fatalf("retry mirror evidence = %+v, want a new durable unknown attempt", retained.SendAttempt.Transport)
	}
	if mirror.calls != 2 {
		t.Fatalf("mirror calls = %d, want initial plus one retry", mirror.calls)
	}

	if _, err := service.ReconcileDraft(context.Background(), draft.Ref); errorCode(err) != "send_mirror_outcome_unknown" {
		t.Fatalf("second ReconcileDraft() error = %v, want replay block", err)
	}
	if mirror.calls != 2 || submitter.calls != 1 {
		t.Fatalf("after replay block: SMTP=%d, APPEND=%d", submitter.calls, mirror.calls)
	}
	freshSMTP, freshMirror := sendTransportStubs()
	restarted := newTransportService(root, freshSMTP, freshMirror, &stubCredentials{password: "secret"})
	if _, err := restarted.ReconcileDraft(t.Context(), draft.Ref); errorCode(err) != "send_mirror_outcome_unknown" {
		t.Fatalf("restart lost uncertain APPEND: %v", err)
	}
	saved, err := restarted.GetDraft(context.Background(), draft.Ref)
	if err != nil || saved.SendAttempt == nil || saved.SendAttempt.Transport == nil || saved.SendAttempt.MessageID != retained.SendAttempt.MessageID || !saved.SendAttempt.Transport.SubmissionAccepted || !saved.SendAttempt.Transport.MirrorOutcomeUnknown || freshSMTP.calls != 0 || freshMirror.calls != 0 {
		t.Fatalf("restart replayed or lost durable submission: smtp=%d append=%d error=%v", freshSMTP.calls, freshMirror.calls, err)
	}

}

func TestReconcileMirrorPendingVerifiesExistingSentIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	imap := &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
	}
	service.send.Imap = imap
	draft := createTransportDraft(t, service)
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != "imap_append_failed" {
		t.Fatalf("SendDraft() error = %v", err)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.Transport == nil {
		t.Fatalf("GetDraft() = %+v, error = %v", retained, err)
	}
	messageID := retained.SendAttempt.MessageID
	imap.uid = 42
	imap.fetchRaw = []byte("From: sender@icloud.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Message-ID: " + messageID + "\r\n" +
		"Subject: Send test\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
	mirror.err = nil
	calls := mirror.calls
	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || result.DraftRetained || mirror.calls != calls {
		t.Fatalf("ReconcileDraft() = %+v, error = %v, mirror calls = %d want %d", result, err, mirror.calls, calls)
	}
	if imap.fetchCalls != 1 {
		t.Fatalf("FetchMessage() calls = %d, want 1", imap.fetchCalls)
	}
}

func TestReconcileMirrorRetryUsesResolvedSentMailbox(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	imap := &reconcileImapStub{
		mailboxes:     []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:           42,
		searchResults: []int{0, 1},
	}
	service.send.Imap = imap
	draft := createTransportDraft(t, service)
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); errorCode(err) != transport.CodeIMAPAppendFailed {
		t.Fatalf("SendDraft() error = %v", err)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil {
		t.Fatalf("GetDraft() = %+v, error = %v", retained, err)
	}
	messageID := retained.SendAttempt.MessageID
	imap.fetchRaw = []byte("From: sender@icloud.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Message-ID: " + messageID + "\r\n" +
		"Subject: Send test\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
	mirror.err = nil

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || result.DraftRetained {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	if imap.searchCalls != 2 || imap.searchBox != "Sent Messages" || imap.fetchBox != "Sent Messages" {
		t.Fatalf("IMAP mailbox flow = searches:%d search:%q fetch:%q", imap.searchCalls, imap.searchBox, imap.fetchBox)
	}
	if mirror.calls != 2 {
		t.Fatalf("mirror calls = %d, want initial failure plus one retry", mirror.calls)
	}
}

type sentCopyReferencerStub struct {
	ReadGateway
	err error
}

func (s sentCopyReferencerStub) SentCopyRef(_ context.Context, accountID string, mailbox transport.MailboxInfo, uidValidity, uid uint32) (string, error) {
	return fmt.Sprintf("%s/%s/%d/%d", accountID, mailbox.WireName, uidValidity, uid), s.err
}

// The server ref of the Sent copy must reach every result that proves the
// copy: the send, its replay, each reconciliation path and an observation.
func TestSendResultsNameTheSentCopyByServerRef(t *testing.T) {
	const accountID = "4DAECC64-B1EC-4509-B039-96C16587102F"
	unbound, err := mailref.EncodeServer(mailref.Server{
		AccountID: accountID, MailboxPath: []string{"Sent Mail"}, UIDValidity: 77, UID: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := transport.MailboxInfo{
		WireName: "[Gmail]/Sent Mail", DisplayName: "[Gmail]/Sent Mail", DisplayPath: []string{"[Gmail]", "Sent Mail"},
		Delimiter: "/", Flags: []string{"\\Sent"},
	}
	unknownSubmission := &transport.SubmissionError{
		Stage: "final_reply", Err: &transport.TransportError{Code: transport.CodeSMTPTimeout, Message: "SMTP final reply timed out"},
	}
	failedAppend := &transport.TransportError{Code: transport.CodeIMAPAppendFailed, Message: "NO mailbox"}
	for _, test := range []struct {
		name            string
		withoutAccount  bool
		submitErr       error
		mirrorErr       error
		searches        []int
		observe         bool
		reads           ReadGateway
		want            string
		wantMirrorCalls int
	}{
		{name: "append evidence", want: unbound, wantMirrorCalls: 1},
		{name: "copy found after a failed append", mirrorErr: failedAppend, searches: []int{1}, want: unbound, wantMirrorCalls: 1},
		{name: "copy found after a repeated append", mirrorErr: failedAppend, searches: []int{0, 1}, want: unbound, wantMirrorCalls: 2},
		{name: "unknown submission", submitErr: unknownSubmission, want: unbound},
		{name: "observation only", submitErr: unknownSubmission, observe: true, want: unbound},
		{name: "ref of the read gateway", reads: sentCopyReferencerStub{}, want: accountID + "/[Gmail]/Sent Mail/77/42", wantMirrorCalls: 1},
		{name: "read gateway cannot name the copy", reads: sentCopyReferencerStub{err: errors.New("no store")}, wantMirrorCalls: 1},
		{name: "sender without an account", withoutAccount: true, wantMirrorCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			submitter, mirror := sendTransportStubs()
			submitter.err, mirror.err = test.submitErr, test.mirrorErr
			mirror.evidence = transport.AppendEvidence{
				Mailbox: sent.WireName, UID: 42, UIDValidity: 77, Appended: true, Listed: &sent,
			}
			service := newTransportService(filepath.Join(t.TempDir(), "drafts"), submitter, mirror, &stubCredentials{password: "secret"})
			service.reads = test.reads
			if !test.withoutAccount {
				service.send.AccountBindings = &memoryAccountBindingStore{document: AccountBindingFile{
					Version: AccountBindingVersion,
					Bindings: []AccountBinding{{
						AccountID: accountID, SenderAliases: []string{"sender@icloud.com"}, CredentialAccount: "sender@icloud.com",
					}},
				}}
			}
			imap := &reconcileImapStub{mailboxes: []transport.MailboxInfo{sent}, uid: 42, searchResults: test.searches}
			service.send.Imap = imap
			draft := createTransportDraft(t, service)
			request := SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}
			result, err := service.SendDraft(context.Background(), request)
			if test.submitErr != nil || test.mirrorErr != nil {
				retained, getErr := service.GetDraft(context.Background(), draft.Ref)
				if err == nil || getErr != nil || retained.SendAttempt == nil || result.SentRef != "" {
					t.Fatalf("SendDraft() = %+v, error = %v; GetDraft() error = %v", result, err, getErr)
				}
				imap.fetchRaw = []byte("From: sender@icloud.com\r\nTo: recipient@example.com\r\nMessage-ID: " +
					retained.SendAttempt.MessageID + "\r\nSubject: Send test\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
				mirror.err = nil
				settle := service.ReconcileDraft
				if test.observe {
					settle = service.ObserveDraftSend
				}
				result, err = settle(context.Background(), draft.Ref)
			}
			if err != nil || !result.SentCopyObserved || result.SentRef != test.want || mirror.calls != test.wantMirrorCalls {
				t.Fatalf("result = %+v, error = %v, mirror calls = %d; want ref %q after %d", result, err, mirror.calls, test.want, test.wantMirrorCalls)
			}
			if test.observe {
				return
			}
			replayed, err := service.SendDraft(context.Background(), request)
			if err != nil || !replayed.Replayed || replayed.SentRef != test.want || replayed.Receipt == nil || replayed.Receipt.SentRef != test.want {
				t.Fatalf("replayed SendDraft() = %+v, error = %v, want ref %q", replayed, err, test.want)
			}
		})
	}
}

func TestReconcileDraftMirrorFailureKeepsClaim(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	mirror.err = &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "AUTH failed"}
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); err == nil {
		t.Fatal("SendDraft() error = nil, want mirror pending")
	}

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "imap_auth_failed" || !result.Reconciled ||
		result.Outcome != SendOutcomeMirrorPending || !result.DraftRetained {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	retained, err := service.GetDraft(context.Background(), draft.Ref)
	if err != nil || retained.SendAttempt == nil || retained.SendAttempt.Outcome != SendOutcomeMirrorPending {
		t.Fatalf("GetDraft() = %+v, error = %v", retained, err)
	}
}

func TestReconcileDraftObservesGatewaySentStoreWithoutSendingAgain(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	gateway := &reconcileOnlyGateway{
		reconcileEvidence: SendEvidence{
			InvocationStarted: true, AcceptedByMail: true, SentStoreObserved: true,
			ObservedMessageRef: "msg_reconciled",
		},
	}
	service := NewServiceWithDraftRoot(gateway, root)
	draft := createTransportDraft(t, service)
	baseline := SendObservationBaseline{
		StoreUUID: "test-store", MaximumRowID: 10, CapturedUnix: 1, SentMailboxIDs: []int64{20},
	}
	attempt, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref, Baseline: &baseline})
	if err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	attempt.InvocationStarted = true
	attempt.AcceptedByMail = true
	attempt.Outcome = SendOutcomeAccepted
	if err := replaceSendAttempt(context.Background(), root, draft.Ref, attempt); err != nil {
		t.Fatalf("replaceSendAttempt() error = %v", err)
	}

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeObserved || !result.Reconciled ||
		result.ObservedMessageRef != "msg_reconciled" || result.DraftRetained {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	if gateway.reconcileCalls != 1 {
		t.Fatalf("reconcile calls = %d", gateway.reconcileCalls)
	}
	if _, err := service.GetDraft(context.Background(), draft.Ref); err == nil {
		t.Fatal("reconciled draft still exists")
	}
}

func TestOrphanedSendClaimReplaysWithoutSubmitting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	attempt, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref})
	if err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	attempt.DraftRevision = draft.Revision
	if err := replaceSendAttempt(context.Background(), root, draft.Ref, attempt); err != nil {
		t.Fatal(err)
	}

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "send_outcome_unknown" || result.Outcome != SendOutcomeUnknown ||
		!result.Replayed || submitter.calls != 0 {
		t.Fatalf("SendDraft() = %+v, error = %v, submits = %d", result, err, submitter.calls)
	}
}

func TestSendDraftPreservesClaimedRecoverySpool(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	lockContext, cancel := draftLockContext(context.Background())
	defer cancel()
	lease, err := acquireDraftLease(lockContext, root, draft.Ref)
	if err != nil {
		t.Fatalf("acquireDraftLease() error = %v", err)
	}
	defer func() {
		if err := lease.release(); err != nil {
			t.Errorf("release draft lease: %v", err)
		}
	}()
	messageID := "<claimed@icloud.com>"
	message, err := composeDraftSpool(context.Background(), draft, messageID, nil)
	if err != nil {
		t.Fatalf("composeDraftSpool() error = %v", err)
	}
	defer func() {
		if err := message.Remove(); err != nil {
			t.Errorf("remove composed test message: %v", err)
		}
	}()
	spool, err := persistAcceptedMessageSpool(context.Background(), root, draft.Ref, message, lease.storage)
	if err != nil {
		t.Fatalf("persistAcceptedMessageSpool() error = %v", err)
	}
	mimeFingerprint, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint() error = %v", err)
	}
	if _, err := beginSendAttempt(sendAttemptOptions{
		Root: root, Ref: draft.Ref, Storage: lease.storage, DraftRevision: draft.Revision,
		MessageID: messageID, EnvelopeFingerprint: envelopeFingerprint(draft, messageID),
		MIMEFingerprint: mimeFingerprint, RecoverySpool: spool,
	}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	spoolPath := filepath.Join(root, draft.Ref+".send-spool")
	claimPath := filepath.Join(root, draft.Ref+".send-claim")
	if err := os.Chmod(spoolPath, 0o640); err != nil {
		t.Fatalf("Chmod(spool before direct recovery) error = %v", err)
	}
	spoolBefore, err := os.ReadFile(spoolPath)
	if err != nil {
		t.Fatalf("ReadFile(spool before direct recovery) error = %v", err)
	}
	claimBefore, err := os.ReadFile(claimPath)
	if err != nil {
		t.Fatalf("ReadFile(claim before direct recovery) error = %v", err)
	}
	spoolInfoBefore, err := os.Lstat(spoolPath)
	if err != nil {
		t.Fatalf("Lstat(spool before direct recovery) error = %v", err)
	}
	claimInfoBefore, err := os.Lstat(claimPath)
	if err != nil {
		t.Fatalf("Lstat(claim before direct recovery) error = %v", err)
	}
	if !spoolInfoBefore.Mode().IsRegular() || spoolInfoBefore.Mode().Perm() != 0o640 ||
		!claimInfoBefore.Mode().IsRegular() || claimInfoBefore.Mode().Perm() != 0o600 {
		t.Fatalf("claimed spool/claim modes = %v/%v, want regular mode-0640 spool and mode-0600 claim", spoolInfoBefore.Mode(), claimInfoBefore.Mode())
	}
	if err := recoverUnclaimedAcceptedMessageSpool(context.Background(), root, draft.Ref, lease.storage); errorCode(err) != "send_retry_blocked" ||
		submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("recoverUnclaimedAcceptedMessageSpool() error = %v, submitter/mirror = %d/%d; want send_retry_blocked without transport", err, submitter.calls, mirror.calls)
	}
	spoolAfter, err := os.ReadFile(spoolPath)
	if err != nil || !bytes.Equal(spoolBefore, spoolAfter) {
		t.Fatalf("claimed spool changed during direct recovery: read error = %v", err)
	}
	claimAfter, err := os.ReadFile(claimPath)
	if err != nil || !bytes.Equal(claimBefore, claimAfter) {
		t.Fatalf("send claim changed during direct recovery: read error = %v", err)
	}
	spoolInfoAfter, err := os.Lstat(spoolPath)
	if err != nil || !os.SameFile(spoolInfoBefore, spoolInfoAfter) || spoolInfoAfter.Mode() != spoolInfoBefore.Mode() {
		t.Fatalf("claimed spool identity/mode changed during direct recovery: before = %v, after = %v, error = %v", spoolInfoBefore, spoolInfoAfter, err)
	}
	claimInfoAfter, err := os.Lstat(claimPath)
	if err != nil || !os.SameFile(claimInfoBefore, claimInfoAfter) || claimInfoAfter.Mode() != claimInfoBefore.Mode() {
		t.Fatalf("send claim identity/mode changed during direct recovery: before = %v, after = %v, error = %v", claimInfoBefore, claimInfoAfter, err)
	}
	if err := os.Chmod(spoolPath, 0o600); err != nil {
		t.Fatalf("Chmod(spool before SendDraft retry) error = %v", err)
	}
	if err := lease.release(); err != nil {
		t.Fatalf("release draft lease before retry: %v", err)
	}

	result, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "send_outcome_unknown" || !result.Replayed || submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("SendDraft() = %+v, error = %v, submitter/mirror = %d/%d", result, err, submitter.calls, mirror.calls)
	}
	after, err := os.ReadFile(spoolPath)
	if err != nil || !bytes.Equal(spoolBefore, after) {
		t.Fatalf("claimed spool changed during blocked retry: read error = %v", err)
	}
	claim, err := readSendAttempt(context.Background(), root, draft.Ref)
	if err != nil || claim == nil || claim.RecoverySpool == nil ||
		claim.RecoverySpool.Size != spool.Size || claim.RecoverySpool.SHA256 != spool.SHA256 {
		t.Fatalf("send claim lost its recovery spool evidence: claim = %+v, error = %v", claim, err)
	}
}

func TestSendDraftPreservesAmbiguousSpoolAndPruneSkipsIt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	submitter, mirror := sendTransportStubs()
	service := newTransportService(root, submitter, mirror, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	foreignPath := filepath.Join(filepath.Dir(root), "foreign-spool")
	if err := os.WriteFile(foreignPath, []byte("unverified"), 0o600); err != nil {
		t.Fatalf("WriteFile(foreign spool) error = %v", err)
	}
	spoolPath := filepath.Join(root, draft.Ref+".send-spool")
	if err := os.Symlink(foreignPath, spoolPath); err != nil {
		t.Fatalf("Symlink(spool) error = %v", err)
	}
	linkInfo, err := os.Lstat(spoolPath)
	if err != nil {
		t.Fatalf("Lstat(spool before send) error = %v", err)
	}

	_, err = service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision})
	if errorCode(err) != "send_recovery_spool_changed" || submitter.calls != 0 || mirror.calls != 0 {
		t.Fatalf("SendDraft() error = %v, submitter/mirror = %d/%d", err, submitter.calls, mirror.calls)
	}
	var operation *OperationError
	if !errors.As(err, &operation) || operation.DraftRef != draft.Ref || operation.UnclaimedSpool == nil {
		t.Fatalf("SendDraft() operation = %+v, want unclaimed spool observation", operation)
	}
	observation := operation.UnclaimedSpool
	if observation.Path != spoolPath || !filepath.IsAbs(observation.Path) ||
		observation.ObjectType != "symlink" || observation.OwnerUID != uint32(os.Geteuid()) ||
		observation.Mode != fmt.Sprintf("%04o", linkInfo.Mode().Perm()) {
		t.Fatalf("unclaimed spool observation = %+v", observation)
	}
	if attempt, readErr := readSendAttempt(context.Background(), root, draft.Ref); readErr != nil || attempt != nil {
		t.Fatalf("send claim after pre-submit refusal = %+v, error = %v", attempt, readErr)
	}
	linkTarget, err := os.Readlink(spoolPath)
	if err != nil || linkTarget != foreignPath {
		t.Fatalf("ambiguous spool link = %q, error = %v", linkTarget, err)
	}
	beforeTarget, err := os.ReadFile(foreignPath)
	if err != nil || !bytes.Equal(beforeTarget, []byte("unverified")) {
		t.Fatalf("foreign target changed by send refusal: bytes = %q, error = %v", beforeTarget, err)
	}
	pruned, err := service.PruneDrafts(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true})
	if err != nil || len(pruned.SweptArtifacts) != 0 {
		t.Fatalf("PruneDrafts() = %+v, error = %v; want no artifact sweep", pruned, err)
	}
	linkTarget, err = os.Readlink(spoolPath)
	if err != nil || linkTarget != foreignPath {
		t.Fatalf("prune changed ambiguous spool link = %q, error = %v", linkTarget, err)
	}
	afterTarget, err := os.ReadFile(foreignPath)
	if err != nil || !bytes.Equal(afterTarget, []byte("unverified")) {
		t.Fatalf("foreign target changed by prune: bytes = %q, error = %v", afterTarget, err)
	}
}

type reconcileOnlyGateway struct {
	gatewayStub
	reconcileCalls    int
	reconcileEvidence SendEvidence
}

func (g *reconcileOnlyGateway) ReconcileSend(
	_ context.Context,
	_ Draft,
	attempt SendAttempt,
) (SendEvidence, error) {
	g.reconcileCalls++
	if attempt.ObservationBaseline == nil {
		return SendEvidence{}, errors.New("missing observation baseline")
	}
	return g.reconcileEvidence, nil
}

type reconcileImapStub struct {
	transport.ImapOperator
	mailboxes     []transport.MailboxInfo
	uid           uint32
	searchErr     error
	searchID      string
	searchBox     string
	searchCalls   int
	searchResults []int
	searchIndex   int
	matchCount    int
	fetchRaw      []byte
	fetchErr      error
	fetchBox      string
	fetchCalls    int
}

func (s *reconcileImapStub) ListMailboxes(context.Context, transport.ImapConfig) ([]transport.MailboxInfo, error) {
	return s.mailboxes, nil
}

func (s *reconcileImapStub) SearchUID(
	_ context.Context, _ transport.ImapConfig, mailbox string, messageID string,
) (uint32, uint32, int, error) {
	s.searchCalls++
	s.searchBox, s.searchID = mailbox, messageID
	matchCount := s.matchCount
	if s.searchIndex < len(s.searchResults) {
		matchCount = s.searchResults[s.searchIndex]
		s.searchIndex++
	} else if matchCount == 0 {
		matchCount = 1
	}
	return s.uid, 77, matchCount, s.searchErr
}

func (s *reconcileImapStub) FetchMessage(
	_ context.Context, _ transport.ImapConfig, mailbox string, _ uint32, _ uint32, _ int64,
) ([]byte, error) {
	s.fetchCalls++
	s.fetchBox = mailbox
	return s.fetchRaw, s.fetchErr
}

func beginUnknownClaim(t *testing.T, root string, draft Draft) (string, string) {
	t.Helper()
	fingerprint := envelopeFingerprint(draft, "<claim@example.com>")
	mimeFingerprint, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint() error = %v", err)
	}
	if _, err := beginSendAttempt(sendAttemptOptions{
		Root: root, Ref: draft.Ref,
		MessageID:           "<claim@example.com>",
		EnvelopeFingerprint: fingerprint,
		MIMEFingerprint:     mimeFingerprint,
		RecoveryIdentity:    &SendRecoveryIdentity{Host: "imap.mail.me.com", Port: 993, Username: "sender@icloud.com"},
	}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	return "<claim@example.com>", fingerprint
}

func TestReconcileUnknownClaimFindsSentMessage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	beginUnknownClaim(t, root, draft)
	imap := &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:       42,
		fetchRaw: []byte("From: sender@icloud.com\r\n" +
			"To: recipient@example.com\r\n" +
			"Message-ID: <claim@example.com>\r\n" +
			"Subject: Send test\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n"),
	}
	service.send.Imap = imap

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || result.Outcome != SendOutcomeSent || !result.Reconciled || result.DraftRetained || result.Receipt == nil {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	if imap.searchCalls != 1 || imap.searchBox != "Sent Messages" || imap.searchID != "<claim@example.com>" {
		t.Fatalf("IMAP search = %q in %q after %d calls", imap.searchID, imap.searchBox, imap.searchCalls)
	}
	if _, err := service.GetDraft(context.Background(), draft.Ref); errorCode(err) != "not_found" {
		t.Fatalf("reconciled draft error = %v, want not_found", err)
	}
	receipt, err := service.GetSendReceipt(context.Background(), draft.Ref)
	if err != nil || receipt.MessageID != "<claim@example.com>" || receipt.SentMailbox != "Sent Messages" {
		t.Fatalf("receipt after reconcile = %+v, error = %v", receipt, err)
	}
}

func TestObserveUnknownClaimKeepsClaimUnreconciled(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	beginUnknownClaim(t, root, draft)
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent Messages", Flags: []string{"\\Sent"}}},
		uid:       42,
		fetchRaw: []byte("From: sender@icloud.com\r\n" +
			"To: recipient@example.com\r\n" +
			"Message-ID: <claim@example.com>\r\n" +
			"Subject: Send test\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n"),
	}

	result, err := service.ObserveDraftSend(context.Background(), draft.Ref)
	if err != nil || result.Reconciled || !result.SentCopyObserved || !result.SentStoreObserved || result.Outcome != SendOutcomeUnknown || result.Receipt != nil {
		t.Fatalf("ObserveDraftSend() = %+v, error = %v", result, err)
	}
	if retained, err := service.GetDraft(context.Background(), draft.Ref); err != nil || retained.SendAttempt == nil || retained.SendAttempt.Outcome != SendOutcomeUnknown {
		t.Fatalf("observation changed the retained claim: %+v, error = %v", retained.SendAttempt, err)
	}
	finalized, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err != nil || !finalized.Reconciled || finalized.Outcome != SendOutcomeSent {
		t.Fatalf("ReconcileDraft() after observation = %+v, error = %v", finalized, err)
	}
}

func TestReconcileUnknownClaimRejectsDuplicateMessageID(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	beginUnknownClaim(t, root, draft)
	imap := &reconcileImapStub{
		mailboxes:  []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		uid:        42,
		matchCount: 2,
	}
	service.send.Imap = imap

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "send_outcome_unverifiable" || result.Outcome != SendOutcomeUnknown {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	if imap.fetchCalls != 0 {
		t.Fatalf("FetchMessage() calls = %d, want 0 for duplicate candidates", imap.fetchCalls)
	}
}

func TestReconcileUnknownClaimRejectsIdentityMismatch(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	beginUnknownClaim(t, root, draft)
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		uid:       42,
		fetchRaw: []byte("From: sender@icloud.com\r\n" +
			"To: recipient@example.com\r\n" +
			"Message-ID: <claim@example.com>\r\n" +
			"Subject: Changed\r\n" +
			"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n"),
	}

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if errorCode(err) != "send_identity_mismatch" || result.Outcome != SendOutcomeUnknown {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
}

func TestReconcileUnknownClaimNotFoundStaysUnknown(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	beginUnknownClaim(t, root, draft)
	service.send.Imap = &reconcileImapStub{
		mailboxes: []transport.MailboxInfo{{Name: "Sent", Flags: []string{"\\Sent"}}},
		searchErr: &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "not found"},
	}

	result, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err == nil || errorCode(err) != "send_outcome_unverifiable" || result.Outcome != SendOutcomeUnknown {
		t.Fatalf("ReconcileDraft() = %+v, error = %v", result, err)
	}
	if !strings.Contains(err.Error(), "<claim@example.com>") ||
		!strings.Contains(err.Error(), "discard the draft") {
		t.Fatalf("unverifiable error lacks actionable context: %v", err)
	}
	retained, getErr := service.GetDraft(context.Background(), draft.Ref)
	if getErr != nil || retained.SendAttempt == nil || retained.SendAttempt.Outcome != SendOutcomeUnknown {
		t.Fatalf("claim after not-found = %+v, error = %v", retained.SendAttempt, getErr)
	}
}

func TestUnverifiableSendErrorPreservesInvalidRecipientEvidence(t *testing.T) {
	attempt := SendAttempt{
		MessageID: "<claim@example.com>",
		StartedAt: time.Date(2026, time.September, 7, 10, 30, 0, 0, time.UTC),
	}
	draft := Draft{
		To:  []Recipient{{Address: "not an address"}},
		CC:  []Recipient{{Address: "cc@example.com"}},
		BCC: []Recipient{{Address: "hidden@example.com"}},
	}

	err := unverifiableSendError(attempt, draft, "no matching Sent message")
	if errorCode(err) != "send_outcome_unverifiable" {
		t.Fatalf("unverifiableSendError() code = %q, want send_outcome_unverifiable", errorCode(err))
	}
	for _, value := range []string{
		"<claim@example.com>",
		"2026-09-07T10:30:00Z",
		"not an address, cc@example.com, hidden@example.com",
		"discard the draft",
	} {
		if !strings.Contains(err.Error(), value) {
			t.Fatalf("unverifiableSendError() = %q, want %q", err, value)
		}
	}
}

func TestReconcileUnknownClaimRejectsFingerprintMismatch(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{
		Root: root, Ref: draft.Ref,
		MessageID:           "<claim@example.com>",
		EnvelopeFingerprint: "stale-fingerprint",
	}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}
	service.send.Imap = &reconcileImapStub{}

	if _, err := service.ReconcileDraft(context.Background(), draft.Ref); err == nil ||
		errorCode(err) != "send_fingerprint_mismatch" {
		t.Fatalf("fingerprint mismatch error = %v", err)
	}
}

func TestReconcileLegacyUnknownClaimStaysBlocked(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	service := newTransportService(root, nil, nil, &stubCredentials{password: "secret"})
	draft := createTransportDraft(t, service)
	if _, err := beginSendAttempt(sendAttemptOptions{Root: root, Ref: draft.Ref}); err != nil {
		t.Fatalf("beginSendAttempt() error = %v", err)
	}

	_, err := service.ReconcileDraft(context.Background(), draft.Ref)
	if err == nil || errorCode(err) != "send_reconcile_unavailable" {
		t.Fatalf("legacy claim error = %v", err)
	}
	if !strings.Contains(err.Error(), "no Message-ID") {
		t.Fatalf("blocked message lacks claim context: %v", err)
	}
}

type submitClaimSpec struct {
	ref           string
	messageID     string
	fingerprint   string
	policy        string
	outcome       SendOutcome
	recoverySpool *AcceptedMessageSpool
}

// claimReadingSubmitter wraps a successful submission and records the send
// claim exactly as it exists when the submission starts (the crash window
// that TASK 046 closes).
type claimReadingSubmitter struct {
	t      *testing.T
	root   string
	spec   *submitClaimSpec
	result transport.SubmitEvidence
}

func (s *claimReadingSubmitter) Submit(
	_ context.Context, _ transport.SubmitConfig, _ string, _ []string, _ []byte,
) (transport.SubmitEvidence, error) {
	claim, err := readSendAttempt(context.Background(), s.root, s.spec.ref)
	if err != nil {
		s.t.Fatalf("read claim during submit: %v", err)
	}
	s.spec.messageID, s.spec.fingerprint, s.spec.policy, s.spec.outcome =
		claim.MessageID, claim.EnvelopeFingerprint, claim.envelopePolicy, claim.Outcome
	s.spec.recoverySpool = cloneAcceptedMessageSpool(claim.RecoverySpool)
	return s.result, nil
}

func TestSendDraftClaimCarriesMessageIDBeforeSubmit(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drafts")
	spec := &submitClaimSpec{}
	service := NewServiceWithTransport(nil, root, SendTransport{
		Submitter: &claimReadingSubmitter{
			t: t, root: root, spec: spec,
			result: transport.SubmitEvidence{ServerResponse: "250 2.0.0 OK", MessageID: "<abc123@icloud.com>"},
		},
		Mirror:      &stubMirror{evidence: transport.AppendEvidence{Mailbox: "Sent", Appended: true}},
		Credentials: &stubCredentials{password: "secret"},
	})
	draft := createTransportDraft(t, service)
	spec.ref = draft.Ref

	if _, err := service.SendDraft(context.Background(), SendDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision}); err != nil {
		t.Fatalf("SendDraft() error = %v", err)
	}
	if spec.messageID == "" || spec.fingerprint == "" || spec.outcome != SendOutcomeUnknown || spec.recoverySpool == nil {
		t.Fatalf("claim at submit time = %+v", spec)
	}
	if spec.policy != envelopeFingerprintVersionV2 || spec.fingerprint != framedEnvelopeFingerprint(draft, spec.messageID) {
		t.Fatalf("claim fingerprint %q (policy %q) does not match the framed draft envelope", spec.fingerprint, spec.policy)
	}
}

func TestVerifySentMessageIdentityRequiresMIMEProof(t *testing.T) {
	draft := Draft{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Subject", Body: "Body",
	}
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: Subject\r\n" +
		"Message-ID: <identity@example.com>\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nBody\r\n")
	if err := verifySentMessageIdentity(bytes.NewReader(raw), draft, "<identity@example.com>"); errorCode(err) != "send_identity_unverifiable" {
		t.Fatalf("verifySentMessageIdentity() error = %v, want send_identity_unverifiable", err)
	}
}

func TestVerifySentMessageIdentityChecksHTMLAttachmentsAndOrder(t *testing.T) {
	directory := t.TempDir()
	firstPath := filepath.Join(directory, "first.txt")
	secondPath := filepath.Join(directory, "second.bin")
	if err := os.WriteFile(firstPath, []byte("first"), 0o600); err != nil {
		t.Fatalf("WriteFile(first) error = %v", err)
	}
	if err := os.WriteFile(secondPath, []byte{0, 1, 2, 3}, 0o600); err != nil {
		t.Fatalf("WriteFile(second) error = %v", err)
	}
	firstDigest := sha256.Sum256([]byte("first"))
	secondDigest := sha256.Sum256([]byte{0, 1, 2, 3})
	draft := Draft{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Subject", Body: "Body", BodyHTML: "<p>HTML</p>",
		Attachments: []DraftAttachment{
			{Path: firstPath, Size: 5, SHA256: hex.EncodeToString(firstDigest[:])},
			{Path: secondPath, Size: 4, SHA256: hex.EncodeToString(secondDigest[:])},
		},
	}
	messageID := "<identity@example.com>"
	expected, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint() error = %v", err)
	}
	raw, err := BuildMessage(draft, messageID)
	if err != nil {
		t.Fatalf("BuildMessage() error = %v", err)
	}
	if err := verifySentMessageIdentity(bytes.NewReader(raw), draft, messageID, expected); err != nil {
		t.Fatalf("verifySentMessageIdentity(equal) error = %v", err)
	}

	withoutHTML := draft
	withoutHTML.BodyHTML = ""
	missingHTML, err := BuildMessage(withoutHTML, messageID)
	if err != nil {
		t.Fatalf("BuildMessage(withoutHTML) error = %v", err)
	}
	if err := verifySentMessageIdentity(bytes.NewReader(missingHTML), draft, messageID, expected); errorCode(err) != "send_identity_mismatch" {
		t.Fatalf("verifySentMessageIdentity(missing HTML) error = %v, want send_identity_mismatch", err)
	}

	changedAttachment := strings.Replace(string(raw), base64.StdEncoding.EncodeToString([]byte("first")), base64.StdEncoding.EncodeToString([]byte("other")), 1)
	if err := verifySentMessageIdentity(strings.NewReader(changedAttachment), draft, messageID, expected); errorCode(err) != "send_identity_mismatch" {
		t.Fatalf("verifySentMessageIdentity(changed attachment) error = %v, want send_identity_mismatch", err)
	}

	reordered := draft
	reordered.Attachments = []DraftAttachment{draft.Attachments[1], draft.Attachments[0]}
	reorderedRaw, err := BuildMessage(reordered, messageID)
	if err != nil {
		t.Fatalf("BuildMessage(reordered) error = %v", err)
	}
	if err := verifySentMessageIdentity(bytes.NewReader(reorderedRaw), draft, messageID, expected); errorCode(err) != "send_identity_mismatch" {
		t.Fatalf("verifySentMessageIdentity(reordered) error = %v, want send_identity_mismatch", err)
	}
}

func TestVerifySentMessageIdentityAllowsBoundaryAndTransferReencoding(t *testing.T) {
	draft := Draft{
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Subject: "Subject", Body: "Body", BodyHTML: "<p>HTML</p>",
	}
	messageID := "<identity@example.com>"
	expected, err := draftMIMEFingerprint(draft)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint() error = %v", err)
	}
	raw, err := BuildMessage(draft, messageID)
	if err != nil {
		t.Fatalf("BuildMessage() error = %v", err)
	}
	boundaryPattern := regexp.MustCompile(`=_[0-9a-f]{32}`)
	seen := make(map[string]string)
	mutated := boundaryPattern.ReplaceAllStringFunc(string(raw), func(value string) string {
		if replacement, ok := seen[value]; ok {
			return replacement
		}
		replacement := "=_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		if len(seen) > 0 {
			replacement = "=_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		}
		seen[value] = replacement
		return replacement
	})
	mutated = strings.Replace(mutated,
		"Content-Transfer-Encoding: quoted-printable\r\n\r\nBody",
		"Content-Transfer-Encoding: 8bit\r\n\r\nBody", 1)
	if err := verifySentMessageIdentity(strings.NewReader(mutated), draft, messageID, expected); err != nil {
		t.Fatalf("verifySentMessageIdentity(reencoded) error = %v", err)
	}
}
