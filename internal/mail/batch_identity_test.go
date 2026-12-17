package mail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

func TestBatchConflictsUseDecodedReferenceIdentity(t *testing.T) {
	message := mailref.Message{
		Version: 1, AccountID: "batch-account", MailboxPath: []string{"Inbox"}, LibraryID: "42",
		ExpectedStoreUUID: "batch-store", ExpectedStoreMailboxID: 1, ExpectedStoreMessageID: 7,
	}
	payload, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	legacy := "msg_" + base64.RawURLEncoding.EncodeToString(payload)
	compact, err := mailref.EncodeMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	firstMailbox := batchTestMailboxRef(t, "Caf\u00e9")
	secondMailbox := batchTestMailboxRef(t, "Cafe\u0301")
	for _, operation := range []string{BatchOperationMark, BatchOperationMove, BatchOperationDelete, BatchOperationCopy} {
		t.Run(operation, func(t *testing.T) {
			items := []BatchItem{{ID: "first", Ref: legacy}, {ID: "second", Ref: compact}}
			if operation == BatchOperationMark {
				items[0].Read, items[1].Read = new(true), new(false)
			}
			if operation == BatchOperationMove || operation == BatchOperationCopy {
				items[0].Mailbox, items[1].Mailbox = firstMailbox, secondMailbox
			}
			gateway := &batchGateway{gatewayStub: &gatewayStub{}}
			_, err := NewService(gateway).ExecuteBatch(context.Background(), BatchRequest{Operation: operation, Items: items})
			if errorCode(err) != "invalid_argument" || !strings.Contains(err.Error(), "first") || !strings.Contains(err.Error(), "second") {
				t.Fatalf("decoded conflict was not rejected: %v", err)
			}
			if strings.Contains(err.Error(), legacy) || strings.Contains(err.Error(), compact) ||
				len(gateway.markRequests)+len(gateway.transfers)+len(gateway.deletes) != 0 {
				t.Fatalf("conflict leaked refs or dispatched effects: %v", err)
			}
		})
	}
}

// counterpartGateway finds the local copy of a server ref, like the gateway
// whose local refs and server refs share no identity, and records the lookups.
type counterpartGateway struct {
	*batchGateway
	localRefs map[string]string
	failures  map[string]error
	lookups   []string
	onLookup  func()
}

func (g *counterpartGateway) LocalCounterpartRef(_ context.Context, ref string) (string, error) {
	g.lookups = append(g.lookups, ref)
	if g.onLookup != nil {
		g.onLookup()
	}
	return g.localRefs[ref], g.failures[ref]
}

func (g *counterpartGateway) changes() int {
	return len(g.markRequests) + len(g.transfers) + len(g.deletes)
}

func newCounterpartGateway(localRefs map[string]string) *counterpartGateway {
	return &counterpartGateway{
		batchGateway: &batchGateway{gatewayStub: &gatewayStub{}, markSummary: MessageSummary{Ref: "marked"}},
		localRefs:    localRefs,
	}
}

func batchTestServerRef(t *testing.T, account string, uid uint32) string {
	t.Helper()
	token, err := mailref.EncodeServer(mailref.Server{AccountID: account, MailboxPath: []string{"Inbox"}, UIDValidity: 9, UID: uid})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestBatchRejectsOneMessageNamedByBothRefs(t *testing.T) {
	localRef, serverRef := batchTestMessageRef(t, "42"), batchTestServerRef(t, "batch-account", 7)
	archive, other := batchTestMailboxRef(t, "Archive"), batchTestMailboxRef(t, "Other")
	for _, test := range []struct {
		operation     BatchOperation
		local, server BatchItem
		shared        string
	}{
		{operation: BatchOperationMark, local: BatchItem{Read: new(true)}, server: BatchItem{Read: new(false)}, shared: "message"},
		{operation: BatchOperationMove, local: BatchItem{Mailbox: archive}, server: BatchItem{Mailbox: other}, shared: "message"},
		{operation: BatchOperationDelete, shared: "message"},
		{operation: BatchOperationCopy, local: BatchItem{Mailbox: archive}, server: BatchItem{Mailbox: archive}, shared: "message and destination"},
	} {
		test.local.ID, test.local.Ref = "indexed", localRef
		test.server.ID, test.server.Ref = "fresh", serverRef
		for name, items := range map[string][]BatchItem{
			"local first": {test.local, test.server}, "server first": {test.server, test.local},
		} {
			t.Run(test.operation+"/"+name, func(t *testing.T) {
				gateway := newCounterpartGateway(map[string]string{serverRef: localRef})
				_, err := NewService(gateway).ExecuteBatch(context.Background(), BatchRequest{Operation: test.operation, Items: items})
				want := `batch items "indexed" (local ref) and "fresh" (server ref) name the same ` + test.shared
				if errorCode(err) != "invalid_argument" || err.Error() != want || gateway.changes() != 0 {
					t.Fatalf("error = %v, changes = %d; want %q before any change", err, gateway.changes(), want)
				}
			})
		}
	}
}

func TestBatchLooksForLocalCopiesOnlyWhereBothRefsMeet(t *testing.T) {
	localRef, secondLocal := batchTestMessageRef(t, "42"), batchTestMessageRef(t, "43")
	serverRef, newRef := batchTestServerRef(t, "batch-account", 7), batchTestServerRef(t, "batch-account", 8)
	archive, other := batchTestMailboxRef(t, "Archive"), batchTestMailboxRef(t, "Other")
	output := t.TempDir()
	for _, test := range []struct {
		name      string
		operation BatchOperation
		items     []BatchItem
		lookups   []string
	}{
		{name: "copy to another destination", operation: BatchOperationCopy, lookups: []string{serverRef},
			items: []BatchItem{{Ref: localRef, Mailbox: archive}, {Ref: serverRef, Mailbox: other}}},
		{name: "other message", operation: BatchOperationDelete, lookups: []string{serverRef},
			items: []BatchItem{{Ref: secondLocal}, {Ref: serverRef}}},
		{name: "no local copy", operation: BatchOperationDelete, lookups: []string{newRef},
			items: []BatchItem{{Ref: localRef}, {Ref: newRef}}},
		{name: "local ref in another account", operation: BatchOperationDelete,
			items: []BatchItem{{Ref: localRef}, {Ref: batchTestServerRef(t, "other-account", 7)}}},
		{name: "local refs only", operation: BatchOperationDelete, items: []BatchItem{{Ref: localRef}, {Ref: secondLocal}}},
		{name: "server refs only", operation: BatchOperationDelete, items: []BatchItem{{Ref: serverRef}, {Ref: newRef}}},
		{name: "read", operation: BatchOperationRead, items: []BatchItem{{Ref: localRef}, {Ref: serverRef}}},
		{name: "attachment_save", operation: BatchOperationAttachmentSave, items: []BatchItem{
			{Ref: localRef, AttachmentID: "1", OutputPath: filepath.Join(output, "local.bin")},
			{Ref: serverRef, AttachmentID: "1", OutputPath: filepath.Join(output, "server.bin")},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.items[0].ID, test.items[1].ID = "first", "second"
			gateway := newCounterpartGateway(map[string]string{serverRef: localRef})
			result, err := NewService(gateway).ExecuteBatch(context.Background(), BatchRequest{Operation: test.operation, Items: test.items})
			if err != nil || !result.Complete() {
				t.Fatalf("batch = %+v, %v; want both items completed", result, err)
			}
			if !slices.Equal(gateway.lookups, test.lookups) {
				t.Fatalf("%d lookups %v, want %d", len(gateway.lookups), gateway.lookups, len(test.lookups))
			}
		})
	}
}

// An unreadable message is its item's own failure. Only a failed connection or
// login ends the check, because it would fail again for every other message.
func TestBatchCheckContinuesAfterAnUnreadableMessage(t *testing.T) {
	localRef := batchTestMessageRef(t, "42")
	unreadable, duplicate := batchTestServerRef(t, "batch-account", 7), batchTestServerRef(t, "batch-account", 8)
	for _, test := range []struct {
		name     string
		failure  error
		rejected bool
	}{
		{name: "message gone", failure: &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "no such UID"}, rejected: true},
		{name: "malformed headers", failure: &OperationError{Code: "invalid_message_source", Message: "parse RFC headers"}, rejected: true},
		{name: "timeout", failure: &transport.TransportError{Code: transport.CodeIMAPTimeout, Message: "deadline"}},
		{name: "login refused", failure: &transport.TransportError{Code: transport.CodeIMAPAuthFailed, Message: "invalid credentials"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			gateway := newCounterpartGateway(map[string]string{duplicate: localRef})
			gateway.failures = map[string]error{unreadable: test.failure}
			_, err := NewService(gateway).ExecuteBatch(context.Background(), BatchRequest{Operation: BatchOperationDelete, Items: []BatchItem{
				{ID: "indexed", Ref: localRef}, {ID: "unreadable", Ref: unreadable}, {ID: "fresh", Ref: duplicate},
			}})
			if test.rejected {
				if errorCode(err) != "invalid_argument" || len(gateway.lookups) != 2 || gateway.changes() != 0 {
					t.Fatalf("error = %v, lookups = %d, changes = %d; want the duplicate rejected", err, len(gateway.lookups), gateway.changes())
				}
				return
			}
			if err != nil || len(gateway.lookups) != 1 || gateway.changes() != 3 {
				t.Fatalf("error = %v, lookups = %d, changes = %d; want one lookup and every item started", err, len(gateway.lookups), gateway.changes())
			}
		})
	}
}

func TestBatchCanceledDuringTheCheckStartsNoItem(t *testing.T) {
	localRef, serverRef := batchTestMessageRef(t, "42"), batchTestServerRef(t, "batch-account", 7)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateway := newCounterpartGateway(map[string]string{serverRef: localRef})
	gateway.onLookup = cancel
	result, err := NewService(gateway).ExecuteBatch(ctx, BatchRequest{Operation: BatchOperationDelete, Items: []BatchItem{
		{ID: "indexed", Ref: localRef}, {ID: "fresh", Ref: serverRef},
	}})
	if err != nil || result.Skipped != 2 || gateway.changes() != 0 {
		t.Fatalf("batch = %+v, %v, changes = %d; want two skipped items", result, err, gateway.changes())
	}
}

func TestBatchRejectsInvalidReferencesBeforeDispatch(t *testing.T) {
	for _, test := range []struct {
		name    string
		ref     string
		mailbox string
	}{
		{name: "invalid message", ref: "msg_QR", mailbox: "Archive"},
		{name: "invalid mailbox", ref: batchTestMessageRef(t, "42"), mailbox: "mbx_QR"},
	} {
		t.Run(test.name, func(t *testing.T) {
			gateway := &batchGateway{gatewayStub: &gatewayStub{}}
			_, err := NewService(gateway).ExecuteBatch(context.Background(), BatchRequest{
				Operation: BatchOperationCopy, Items: []BatchItem{{ID: "item", Ref: test.ref, Mailbox: test.mailbox}},
			})
			if errorCode(err) != "invalid_reference" || len(gateway.transfers) != 0 {
				t.Fatalf("invalid ref accepted: %v, effects=%+v", err, gateway.transfers)
			}
		})
	}
}
