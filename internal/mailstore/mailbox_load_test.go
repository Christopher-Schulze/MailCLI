package mailstore

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

// TestTransferSharesMailboxListWithResolveForDistinctLogin covers an account
// whose IMAP login differs from its address: resolving the source and the
// destination of one copy sends LIST once.
func TestTransferSharesMailboxListWithResolveForDistinctLogin(t *testing.T) {
	fixture := newMutationIdentityFixture(t)
	bindings := mail.NewAccountBindingStore(fixture.bindingPath)
	if err := bindings.UpsertAccountBinding(context.Background(), mail.AccountBinding{
		AccountID: testAccountID, SenderAliases: []string{"identity@gmail.com"}, CredentialAccount: "login-name@gmail.com",
	}); err != nil {
		t.Fatalf("bind distinct login: %v", err)
	}
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs, AccountBindings: bindings,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer closeTestResource(t, store, "test store")
	operator := &stubImapOperator{
		boxes:                  []transport.MailboxInfo{{Name: "INBOX"}, {Name: "Archive"}},
		searchMatchesByMailbox: map[string][]int{"Archive": {0, 1}},
	}
	client := &Client{store: store, send: mail.SendTransport{
		Imap:        operator,
		Credentials: strictCredentials{"login-name@gmail.com": "generated-test-password"},
	}}
	refs := mutationTargetReferences(t, store, fixture.searchFixtureData, 1)
	destination, err := mailref.EncodeMailbox(testAccountID, []string{"Archive"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.TransferMessage(context.Background(), mail.TransferMessageRequest{
		Ref: refs[0], DestinationMailbox: destination, Copy: true,
	})
	if err != nil || result.ServerTruth == nil || result.ServerTruth.Command != "COPY" {
		t.Fatalf("TransferMessage() = %+v, error = %v", result, err)
	}
	if operator.listCalls != 1 {
		t.Fatalf("LIST calls = %d, want 1 shared by resolve and copy", operator.listCalls)
	}
}

// blockingListOperator holds LIST until release closes and reports whether
// the load's context ended first.
type blockingListOperator struct {
	*stubImapOperator
	started  chan struct{}
	release  chan struct{}
	calls    atomic.Int64
	canceled atomic.Bool
}

func newBlockingListOperator() *blockingListOperator {
	return &blockingListOperator{
		stubImapOperator: &stubImapOperator{},
		started:          make(chan struct{}),
		release:          make(chan struct{}),
	}
}

func (operator *blockingListOperator) ListMailboxes(ctx context.Context, _ transport.ImapConfig) ([]transport.MailboxInfo, error) {
	if operator.calls.Add(1) == 1 {
		close(operator.started)
	}
	select {
	case <-operator.release:
		return []transport.MailboxInfo{{Name: "INBOX"}}, nil
	case <-ctx.Done():
		operator.canceled.Store(true)
		return nil, ctx.Err()
	}
}

func TestSharedMailboxLoadSurvivesCanceledStarter(t *testing.T) {
	operator := newBlockingListOperator()
	client := &Client{}
	cfg := transport.ImapConfig{Host: "imap.example.com", Port: 993, Username: "login@example.com"}
	starterCtx, cancelStarter := context.WithCancel(context.Background())
	starter := make(chan error, 1)
	go func() {
		_, err := client.getOrLoadMailboxes(starterCtx, operator, cfg)
		starter <- err
	}()
	<-operator.started
	waiter := make(chan []transport.MailboxInfo, 1)
	waiterErr := make(chan error, 1)
	go func() {
		boxes, err := client.getOrLoadMailboxes(context.Background(), operator, cfg)
		waiterErr <- err
		waiter <- boxes
	}()
	cancelStarter()
	if err := <-starter; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled starter error = %v, want context.Canceled", err)
	}
	close(operator.release)
	if err := <-waiterErr; err != nil {
		t.Fatalf("waiter error = %v", err)
	}
	if boxes := <-waiter; len(boxes) != 1 || boxes[0].Name != "INBOX" {
		t.Fatalf("waiter boxes = %+v", boxes)
	}
	if operator.canceled.Load() || operator.calls.Load() != 1 {
		t.Fatalf("load canceled = %v, LIST calls = %d, want one uncanceled load", operator.canceled.Load(), operator.calls.Load())
	}
}

func TestMailboxLoadWaiterReturnsOnOwnContext(t *testing.T) {
	operator := newBlockingListOperator()
	defer close(operator.release)
	client := &Client{}
	cfg := transport.ImapConfig{Host: "imap.example.com", Port: 993, Username: "login@example.com"}
	go func() {
		_, _ = client.getOrLoadMailboxes(context.Background(), operator, cfg)
	}()
	<-operator.started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.getOrLoadMailboxes(ctx, operator, cfg)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiter error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter kept waiting for the shared load after its own deadline")
	}
}
