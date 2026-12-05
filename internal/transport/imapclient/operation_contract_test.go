package imapclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

func TestOperationContracts(t *testing.T) {
	want := []OperationContract{
		{Operation: "LIST", Class: OperationClassRead, Concurrency: OperationConcurrencySharedAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionNone, UIDValidity: UIDValidityNotUsed},
		{Operation: "STATUS", Class: OperationClassStatus, Concurrency: OperationConcurrencySharedAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionNone, UIDValidity: UIDValidityObserved},
		{Operation: "SEARCH", Class: OperationClassRead, Concurrency: OperationConcurrencySharedAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionReuseOrSelect, UIDValidity: UIDValidityObserved},
		{Operation: "FETCH", Class: OperationClassFetch, Concurrency: OperationConcurrencySharedAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatch},
		{Operation: "APPEND", Class: OperationClassMutation, Concurrency: OperationConcurrencyExclusiveAccount, SessionOwnership: SessionOwnershipDedicated, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatchIfMapped},
		{Operation: "IDLE", Class: OperationClassRead, Concurrency: OperationConcurrencySharedAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityObserved},
		{Operation: "STORE", Class: OperationClassMutation, Concurrency: OperationConcurrencyExclusiveAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatch},
		{Operation: "COPY", Class: OperationClassMutation, Concurrency: OperationConcurrencyExclusiveAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatch},
		{Operation: "MOVE", Class: OperationClassMutation, Concurrency: OperationConcurrencyExclusiveAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatch},
		{Operation: "DELETE", Class: OperationClassMutation, Concurrency: OperationConcurrencyExclusiveAccount, SessionOwnership: SessionOwnershipPooled, MailboxSelection: MailboxSelectionFresh, UIDValidity: UIDValidityRequiredMatch},
		{Operation: "CLOSE", Class: OperationClassClose, Concurrency: OperationConcurrencyExclusiveClient, SessionOwnership: SessionOwnershipAllPooled, MailboxSelection: MailboxSelectionNone, UIDValidity: UIDValidityNotUsed},
	}
	got := OperationContracts()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OperationContracts() = %+v, want %+v", got, want)
	}
	got[0].Operation = "changed"
	if OperationContracts()[0].Operation != "LIST" {
		t.Fatal("OperationContracts() exposed mutable package state")
	}
}

func TestMutationProtocolOrderAfterSelectedRead(t *testing.T) {
	searchStarted := make(chan struct{}, 1)
	searchContinue := make(chan struct{})
	srv := newFakeServer(t, fakeServerConfig{
		authOK: true, otherMboxes: []string{"INBOX"}, searchMatchID: "<found@example.com>",
		searchStartedEvents: searchStarted, searchContinue: searchContinue,
	})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() { _ = client.Close() })
	readResult := make(chan error, 1)
	go func() {
		_, _, _, err := client.SearchUID(context.Background(), cfg, "INBOX", "<found@example.com>")
		readResult <- err
	}()
	select {
	case <-searchStarted:
	case <-time.After(time.Second):
		t.Fatal("SEARCH did not reach the server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := client.SetFlags(ctx, cfg, "INBOX", 42, 12345, []string{"\\Seen"}, nil); transport.ErrorCode(err) != transport.CodeIMAPTimeout {
		t.Fatalf("contended STORE error = %v, want %s", err, transport.CodeIMAPTimeout)
	}
	close(searchContinue)
	if err := <-readResult; err != nil {
		t.Fatalf("SearchUID() error = %v", err)
	}
	if _, err := client.SetFlags(context.Background(), cfg, "INBOX", 42, 12345, []string{"\\Seen"}, nil); err != nil {
		t.Fatalf("SetFlags() error = %v", err)
	}
	want := []string{"SELECT", "UID SEARCH", "UID FETCH", "SELECT", "UID STORE"}
	if got := protocolCommands(srv.Commands()); !slices.Equal(got, want) {
		t.Fatalf("protocol commands = %q, want %q", got, want)
	}
}

func TestCloseProtocolOrderAfterStatus(t *testing.T) {
	statusStarted := make(chan struct{}, 1)
	statusContinue := make(chan struct{})
	srv := newFakeServer(t, fakeServerConfig{
		authOK: true, otherMboxes: []string{"INBOX"},
		statusStartedEvents: statusStarted, statusContinue: statusContinue,
	})
	client, cfg := newFakeClient(t, srv)
	statusResult := make(chan error, 1)
	go func() {
		_, err := client.CheckStatus(context.Background(), cfg, "INBOX")
		statusResult <- err
	}()
	select {
	case <-statusStarted:
	case <-time.After(time.Second):
		t.Fatal("STATUS did not reach the server")
	}
	closeResult := make(chan error, 1)
	go func() { closeResult <- client.Close() }()
	select {
	case err := <-closeResult:
		t.Fatalf("Close() returned before STATUS completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(statusContinue)
	if err := <-statusResult; err != nil {
		t.Fatalf("CheckStatus() error = %v", err)
	}
	if err := <-closeResult; err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	commands := protocolCommands(srv.Commands())
	if len(commands) == 0 || commands[0] != "STATUS" {
		t.Fatalf("protocol commands = %q, want STATUS first", commands)
	}
	if stats := client.PoolStats(); stats.AccountPools != 0 || stats.PooledSessions != 0 {
		t.Fatalf("pool stats after Close = %+v", stats)
	}
}

func TestCloseReleasesDisconnectedTLSSession(t *testing.T) {
	srv := newFakeServer(t, fakeServerConfig{authOK: true, otherMboxes: []string{"INBOX"}})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.CheckStatus(t.Context(), cfg, "INBOX"); err != nil {
		t.Fatalf("CheckStatus() error = %v", err)
	}
	pooled, release, err := client.acquireIndependent(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tlsConn := pooled.sess.conn.(*tls.Conn)
	tcpConn := tlsConn.NetConn().(*net.TCPConn)
	// A half-closed socket rejects the TLS alert while still allowing Close
	// to release the underlying descriptor.
	err = tcpConn.CloseWrite()
	release()
	if err != nil {
		t.Fatalf("TCP CloseWrite() error = %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if stats := client.PoolStats(); stats.AccountPools != 0 || stats.PooledSessions != 0 {
		t.Fatalf("pool stats after Close = %+v", stats)
	}
}

func protocolCommands(commands []string) []string {
	var filtered []string
	for _, command := range commands {
		if command != "LOGIN" {
			filtered = append(filtered, command)
		}
	}
	return filtered
}

func BenchmarkFetchConcurrency(b *testing.B) {
	for _, test := range []struct {
		name  string
		limit int
	}{{name: "serialized", limit: 1}, {name: "two sessions", limit: 2}} {
		b.Run(test.name, func(b *testing.B) {
			srv := newFakeServer(b, fakeServerConfig{authOK: true, otherMboxes: []string{"INBOX"}, fetchDelay: 2 * time.Millisecond})
			host, portValue, err := net.SplitHostPort(srv.Addr())
			if err != nil {
				b.Fatalf("split host port: %v", err)
			}
			port, err := atoiPositive(portValue)
			if err != nil {
				b.Fatalf("parse port: %v", err)
			}
			client, err := NewWithOptions(ClientOptions{MaxConnectionsPerAccount: test.limit})
			if err != nil {
				b.Fatalf("NewWithOptions() error = %v", err)
			}
			client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
			cfg := sessionTestConfig(host, port)
			b.Cleanup(func() { _ = client.Close() })
			b.ResetTimer()
			for b.Loop() {
				results := make(chan error, 2)
				for range 2 {
					go func() {
						_, err := client.FetchMessage(context.Background(), cfg, "INBOX", 42, 12345, mail.MaximumRawSourceBytes)
						results <- err
					}()
				}
				for range 2 {
					if err := <-results; err != nil {
						b.Fatalf("FetchMessage() error = %v", err)
					}
				}
			}
			b.StopTimer()
			if got := srv.MaxActiveConnections(); got > test.limit {
				b.Fatalf("maximum active connections = %d, limit = %d", got, test.limit)
			}
		})
	}
}

// APPEND requires the mapped Sent UIDVALIDITY before dispatch and in the
// APPENDUID completion; an unmapped APPEND only records the observed value.
func TestAppendUIDValidityRequiredOnlyWhenMapped(t *testing.T) {
	messageID := "<mapped@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	run := func(t *testing.T, mapped uint32) (*fakeServer, transport.AppendEvidence, error) {
		t.Helper()
		srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
			searchResponses: [][]string{nil, {"* SEARCH 100", "<tag> OK SEARCH completed"}}})
		client, cfg := newFakeClient(t, srv)
		t.Cleanup(func() { _ = client.Close() })
		if mapped != 0 {
			cfg.SentMailbox, cfg.SentUIDValidity = "Sent", mapped
		}
		evidence, err := client.AppendToSent(context.Background(), cfg, message, messageID)
		return srv, evidence, err
	}
	srv, _, err := run(t, 999)
	if transport.ErrorCode(err) != "mailbox_uidvalidity_changed" {
		t.Fatalf("mapped mismatch before APPEND = %v", err)
	}
	if called, _, _, _ := srv.AppendRecord(); called {
		t.Fatal("a mapped UIDVALIDITY mismatch still dispatched APPEND")
	}
	// The fake reports SELECT UIDVALIDITY 12345 but APPENDUID 1.
	srv, _, err = run(t, 12345)
	if transport.ErrorCode(err) != transport.CodeIMAPAppendOutcomeUnknown {
		t.Fatalf("mapped APPENDUID mismatch = %v, want %s", err, transport.CodeIMAPAppendOutcomeUnknown)
	}
	if called, _, _, _ := srv.AppendRecord(); !called {
		t.Fatal("the matching mapped SELECT did not dispatch APPEND")
	}
	_, evidence, err := run(t, 0)
	if err != nil || !evidence.Appended || evidence.UIDValidity != 12345 {
		t.Fatalf("unmapped APPEND = %+v, %v; want the observed UIDVALIDITY", evidence, err)
	}
}

// A quiet IDLE period ends with DONE and the tagged OK, so the next wait
// reuses the same authenticated connection instead of reconnecting.
func TestQuietIdlePeriodKeepsTheSession(t *testing.T) {
	srv := newFakeServer(t, fakeServerConfig{authOK: true, capabilities: []string{"IMAP4rev1", "IDLE"}, otherMboxes: []string{"INBOX"},
		selectResponse: "* 0 EXISTS\r\n* OK [UIDVALIDITY 7] valid\r\n* OK [UIDNEXT 1] next\r\n<tag> OK [READ-ONLY] EXAMINE completed\r\n"})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() { _ = client.Close() })
	for wait := range 3 {
		supported, changed, err := client.WaitForMirrorIdle(t.Context(), cfg, "INBOX", 30*time.Millisecond, nil)
		if err != nil || !supported || changed {
			t.Fatalf("quiet wait %d: supported=%t changed=%t err=%v", wait, supported, changed, err)
		}
	}
	if connections := srv.ConnectionCount(); connections != 1 {
		t.Fatalf("three quiet IDLE periods opened %d connections", connections)
	}
}

// A quiet IDLE period whose connection died fails only the DONE exchange: the
// wait ends without an error, and the next wait reconnects.
func TestQuietIdlePeriodOnADeadConnectionReconnects(t *testing.T) {
	srv := newFakeServer(t, fakeServerConfig{authOK: true, capabilities: []string{"IMAP4rev1", "IDLE"}, otherMboxes: []string{"INBOX"}, dropIdleDone: true,
		selectResponse: "* 0 EXISTS\r\n* OK [UIDVALIDITY 7] valid\r\n* OK [UIDNEXT 1] next\r\n<tag> OK [READ-ONLY] EXAMINE completed\r\n"})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() { _ = client.Close() })
	for wait := range 2 {
		supported, changed, err := client.WaitForMirrorIdle(t.Context(), cfg, "INBOX", 30*time.Millisecond, nil)
		if err != nil || !supported || changed {
			t.Fatalf("quiet wait %d on a dead connection: supported=%t changed=%t err=%v", wait, supported, changed, err)
		}
	}
	if connections := srv.ConnectionCount(); connections != 2 {
		t.Fatalf("two IDLE periods on dying connections opened %d connections, want a reconnect", connections)
	}
}

// An IDLE wait borrows a shared read session: it runs beside another read and
// waits behind a held mutation, which excludes reads.
func TestIdleWaitUsesTheSharedReadGate(t *testing.T) {
	srv := newFakeServer(t, fakeServerConfig{authOK: true, otherMboxes: []string{"INBOX"}})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() { _ = client.Close() })
	_, releaseRead, err := client.acquire(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// A failing assertion must not leave the borrow open for Close.
	t.Cleanup(releaseRead)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	beside := make(chan error, 1)
	go func() {
		supported, _, err := client.WaitForMirrorIdle(ctx, cfg, "INBOX", time.Millisecond, nil)
		if err == nil && supported {
			err = errors.New("the fake server does not advertise IDLE")
		}
		beside <- err
	}()
	select {
	case err := <-beside:
		if err != nil {
			t.Fatalf("IDLE beside a read = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("IDLE waited behind a shared read")
	}
	releaseRead()
	_, releaseMutation, err := client.acquireMutation(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMutation()
	blocked, cancelBlocked := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancelBlocked()
	if _, _, err := client.WaitForMirrorIdle(blocked, cfg, "INBOX", time.Millisecond, nil); transport.ErrorCode(err) != transport.CodeIMAPTimeout {
		t.Fatalf("IDLE behind a mutation = %v, want %s", err, transport.CodeIMAPTimeout)
	}
}
