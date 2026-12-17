package mailstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

const serverMutationMessageID = "srv-1@example.com"

var serverRefChanges = []string{"mark", "copy", "move", "delete"}

// serverMutationOperator records the Message-ID of a transfer, answers a MOVE
// with the scripted destination UID, and can refuse the first change the way a
// server does whose mailbox was renumbered after the checks.
type serverMutationOperator struct {
	*stubImapOperator
	messageID      string
	destinationUID uint32
	renumbered     bool
	refused        int
}

func (o *serverMutationOperator) refuse() error {
	if !o.renumbered {
		return nil
	}
	o.refused++
	o.flagState.UIDValidity = 901
	return &transport.TransportError{Code: transport.CodeMailboxUIDValidityChanged, Message: "UIDVALIDITY changed from 900 to 901"}
}

func (o *serverMutationOperator) SetFlags(ctx context.Context, cfg transport.ImapConfig, mailbox string, uid, validity uint32, add, remove []string) (transport.MutationEvidence, error) {
	if err := o.refuse(); err != nil {
		return transport.MutationEvidence{}, err
	}
	return o.stubImapOperator.SetFlags(ctx, cfg, mailbox, uid, validity, add, remove)
}

func (o *serverMutationOperator) CopyMessage(ctx context.Context, cfg transport.ImapConfig, mailbox string, uid, validity uint32, destination string) (transport.MutationEvidence, error) {
	if err := o.refuse(); err != nil {
		return transport.MutationEvidence{}, err
	}
	return o.stubImapOperator.CopyMessage(ctx, cfg, mailbox, uid, validity, destination)
}

func (o *serverMutationOperator) MoveMessage(ctx context.Context, cfg transport.ImapConfig, mailbox string, uid, validity uint32, destination, messageID string) (transport.MutationEvidence, error) {
	if err := o.refuse(); err != nil {
		return transport.MutationEvidence{}, err
	}
	o.messageID = messageID
	evidence, err := o.stubImapOperator.MoveMessage(ctx, cfg, mailbox, uid, validity, destination, messageID)
	if err == nil && o.destinationUID != 0 {
		evidence.DestinationUID, evidence.DestinationUIDValidity = o.destinationUID, 77
	}
	return evidence, err
}

func (o *serverMutationOperator) DeleteMessage(ctx context.Context, cfg transport.ImapConfig, mailbox string, uid, validity uint32, messageID string) (transport.MutationEvidence, error) {
	if err := o.refuse(); err != nil {
		return transport.MutationEvidence{}, err
	}
	o.messageID = messageID
	return o.stubImapOperator.DeleteMessage(ctx, cfg, mailbox, uid, validity, messageID)
}

// serverMutationFixture has INBOX message 5001 in the local index (row 102)
// and INBOX message 5003 on the server only.
func serverMutationFixture(t *testing.T, address string) (*Client, *serverMutationOperator) {
	t.Helper()
	client, stub := serverReadFixture(t, address)
	stub.boxes = append(stub.boxes,
		transport.MailboxInfo{Name: "Trash", Flags: []string{`\Trash`}},
		transport.MailboxInfo{Name: "Archive", Flags: []string{`\Archive`}})
	stub.uidvalidity = 900
	stub.searchMatchesByMailbox = map[string][]int{"Archive": {0, 1}}
	operator := &serverMutationOperator{stubImapOperator: stub, destinationUID: 8001}
	client.send.Imap = operator
	return client, operator
}

func serverRefIn(t *testing.T, mailbox string, uid uint32) string {
	t.Helper()
	ref, err := mailref.EncodeServer(mailref.Server{AccountID: testAccountID, MailboxPath: []string{mailbox}, UIDValidity: 900, UID: uid})
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func serverMailboxRef(t *testing.T, name string) string {
	t.Helper()
	ref, err := mailref.EncodeMailbox(testAccountID, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// changeServerRef runs one change; a transfer goes to Archive.
func changeServerRef(t *testing.T, client *Client, operation, ref string, allowDraft bool) (mail.MessageSummary, error) {
	t.Helper()
	ctx := context.Background()
	switch operation {
	case "mark":
		flagged := true
		return client.MarkMessage(ctx, mail.MarkMessageRequest{Ref: ref, Flagged: &flagged, AllowDraftMutation: allowDraft})
	case "delete":
		result, err := client.DeleteMessage(ctx, mail.DeleteMessageRequest{Ref: ref, AllowDraftMutation: allowDraft})
		return mail.MessageSummary{Ref: result.MessageRef, Deleted: result.Deleted, ServerTruth: result.ServerTruth}, err
	default:
		return client.TransferMessage(ctx, mail.TransferMessageRequest{
			Ref: ref, DestinationMailbox: serverMailboxRef(t, "Archive"), Copy: operation == "copy", AllowDraftMutation: allowDraft,
		})
	}
}

func TestServerRefChangesTheNamedMessage(t *testing.T) {
	for _, test := range []struct{ operation, command, messageID string }{
		{operation: "mark", command: "STORE"},
		{operation: "copy", command: "COPY"},
		{operation: "move", command: "MOVE", messageID: serverMutationMessageID},
		{operation: "delete", command: "DELETE", messageID: serverMutationMessageID},
	} {
		for _, uid := range []uint32{5001, 5003} {
			t.Run(fmt.Sprintf("%s/%d", test.operation, uid), func(t *testing.T) {
				client, operator := serverMutationFixture(t, "srv-change@gmail.com")
				summary, err := changeServerRef(t, client, test.operation, serverRefFor(t, uid), false)
				truth := summary.ServerTruth
				if err != nil || truth == nil || truth.Command != test.command || truth.Mailbox != "INBOX" || truth.UID != uid ||
					truth.UIDValidity != 900 || truth.ExpectedUIDValidity != 900 {
					t.Fatalf("%s = %+v, %v", test.operation, truth, err)
				}
				if operator.mutationCalls != 1 || operator.messageID != test.messageID {
					t.Fatalf("calls=%d Message-ID=%q; want 1 and %q", operator.mutationCalls, operator.messageID, test.messageID)
				}
			})
		}
	}
}

func TestServerRefMarkReportsTheServerMessage(t *testing.T) {
	for _, test := range []struct {
		uid       uint32
		wantLocal bool
	}{{uid: 5001, wantLocal: true}, {uid: 5003}} {
		t.Run(fmt.Sprint(test.uid), func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-mark@gmail.com")
			operator.flags = []string{"$Junk"}
			ref := serverRefFor(t, test.uid)
			summary, err := changeServerRef(t, client, "mark", ref, false)
			if err != nil || summary.Ref != ref || summary.MailboxRef != serverMailboxRef(t, "INBOX") ||
				summary.Subject != "Überraschung" || summary.MessageID != serverMutationMessageID ||
				(summary.LocalRef != "") != test.wantLocal {
				t.Fatalf("summary = %+v, %v", summary, err)
			}
			if summary.FlagsState != mail.MessageServerStateObserved || !summary.Flagged || !summary.Junk || summary.Read {
				t.Fatalf("flags were not taken from the change: %+v", summary)
			}
		})
	}
}

// MOVE ends the source UID, so the result must name the message at its
// destination as soon as the server proved that UID.
func TestServerRefMoveReturnsTheDestinationRef(t *testing.T) {
	client, operator := serverMutationFixture(t, "srv-moved@gmail.com")
	want, err := mailref.EncodeServer(mailref.Server{
		AccountID: testAccountID, MailboxPath: []string{"Archive"}, UIDValidity: 77, UID: 8001,
	})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := changeServerRef(t, client, "move", serverRefFor(t, 5001), false)
	if err != nil || moved.Ref != want || moved.LocalRef != "" || moved.MailboxRef != serverMailboxRef(t, "Archive") {
		t.Fatalf("moved = %+v, %v; want ref %s", moved, err, want)
	}
	operator.destinationUID = 0
	operator.searchMatchesByMailbox["Archive"] = []int{0}
	source := serverRefFor(t, 5003)
	if moved, err = changeServerRef(t, client, "move", source, false); err != nil || moved.Ref != source {
		t.Fatalf("a MOVE without a destination UID returned %q, %v; want the source ref", moved.Ref, err)
	}
}

// addCatalogDraftsMailbox adds a mailbox that only Mail's own mailbox catalog
// marks as Drafts.
func addCatalogDraftsMailbox(t *testing.T, store *Store, name string) {
	t.Helper()
	updateFixtureMessage(t, store, `INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source)
		VALUES (5,'imap://`+testAccountID+`/`+name+`',0,0,0,1)`)
	path := filepath.Join(store.versionRoot, testAccountID, ".mboxCache.plist")
	cache, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const start = `<key>mboxes</key><dict>`
	entry := fmt.Sprintf(`<key>%[1]s</key><dict><key>MailboxPathComponent</key><string>%[1]s</string><key>IMAPMailboxAttributes</key><integer>%[2]d</integer><key>IMAPMailboxChildren</key><dict/></dict>`,
		name, mailboxAttributeDrafts)
	if !strings.Contains(string(cache), start) {
		t.Fatalf("mailbox cache has no mailbox list: %s", cache)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(cache), start, start+entry, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServerRefDraftChangesNeedConfirmation(t *testing.T) {
	for _, test := range []struct {
		name    string
		mailbox transport.MailboxInfo
		catalog bool
		flags   []string
	}{
		{name: "mailbox flag", mailbox: transport.MailboxInfo{Name: "Work in progress", Flags: []string{`\Drafts`}}},
		{name: "mailbox name", mailbox: transport.MailboxInfo{Name: "Entwürfe"}},
		{name: "mailbox catalog of Mail", mailbox: transport.MailboxInfo{Name: "Notizen"}, catalog: true},
		{name: "message flag", mailbox: transport.MailboxInfo{Name: "Projects"}, flags: []string{`\dRAFT`}},
	} {
		for _, operation := range serverRefChanges {
			t.Run(test.name+"/"+operation, func(t *testing.T) {
				client, operator := serverMutationFixture(t, "srv-draft@gmail.com")
				operator.boxes = append(operator.boxes, test.mailbox)
				operator.flagState.Flags = test.flags
				if test.catalog {
					addCatalogDraftsMailbox(t, client.store, test.mailbox.Name)
				}
				ref := serverRefIn(t, test.mailbox.Name, 5003)
				_, err := changeServerRef(t, client, operation, ref, false)
				if operation == "copy" {
					// COPY leaves the draft as it is.
					if err != nil || operator.mutationCalls != 1 {
						t.Fatalf("copy of a draft = %v, calls=%d", err, operator.mutationCalls)
					}
					return
				}
				if errorCodeForTest(err) != "draft_mutation_confirmation_required" || operator.mutationCalls != 0 {
					t.Fatalf("unconfirmed %s = %v, calls=%d", operation, err, operator.mutationCalls)
				}
				if _, err := changeServerRef(t, client, operation, ref, true); err != nil || operator.mutationCalls != 1 {
					t.Fatalf("confirmed %s = %v, calls=%d", operation, err, operator.mutationCalls)
				}
			})
		}
	}
}

func TestOutdatedServerRefChangesNothing(t *testing.T) {
	for _, test := range []struct {
		name    string
		mailbox string
		expire  func(*serverMutationOperator)
	}{
		{name: "message gone", expire: func(o *serverMutationOperator) {
			o.flagState = transport.FlagState{UIDValidity: 900, Missing: true}
		}},
		{name: "mailbox renumbered", expire: func(o *serverMutationOperator) {
			o.flagStateErr = &transport.TransportError{Code: transport.CodeMailboxUIDValidityChanged, Message: "UIDVALIDITY changed"}
		}},
		{name: "flags of another generation", expire: func(o *serverMutationOperator) {
			o.flagState.UIDValidity = 901
		}},
		{name: "mailbox gone", mailbox: "Finished project"},
		{name: "message gone before its headers were read", expire: func(o *serverMutationOperator) {
			o.fetchErr = &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "no such UID"}
		}},
	} {
		for _, operation := range serverRefChanges {
			t.Run(test.name+"/"+operation, func(t *testing.T) {
				client, operator := serverMutationFixture(t, "srv-outdated@gmail.com")
				if test.expire != nil {
					test.expire(operator)
				}
				ref := serverRefFor(t, 5003)
				if test.mailbox != "" {
					ref = serverRefIn(t, test.mailbox, 5003)
				}
				_, err := changeServerRef(t, client, operation, ref, false)
				if errorCodeForTest(err) != "stale_reference" || operator.mutationCalls != 0 {
					t.Fatalf("error = %v, calls=%d; want stale_reference and no change", err, operator.mutationCalls)
				}
				if guidance := mail.GuidanceForError("messages."+operation, err); guidance.EffectCertainty != mail.EffectNone {
					t.Fatalf("guidance leaves the effect open: %+v", guidance)
				}
			})
		}
	}
}

// After a renumbering the old UID can name another message, so a server ref
// must never be repeated with it.
func TestServerRefIsNotRepeatedAfterTheMailboxWasRenumbered(t *testing.T) {
	for _, operation := range serverRefChanges {
		t.Run(operation, func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-renumbered@gmail.com")
			operator.renumbered = true
			_, err := changeServerRef(t, client, operation, serverRefFor(t, 5003), false)
			if errorCodeForTest(err) != "stale_reference" || operator.refused != 1 || operator.mutationCalls != 0 {
				t.Fatalf("error = %v, attempts=%d, changes=%d; want stale_reference after one refused attempt",
					err, operator.refused, operator.mutationCalls)
			}
		})
	}
}

func TestServerRefChangeNeedsTheServerFlags(t *testing.T) {
	for _, operation := range serverRefChanges {
		t.Run(operation, func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-flags-needed@gmail.com")
			operator.flagStateErr = &transport.TransportError{Code: transport.CodeIMAPTimeout, Message: "deadline"}
			if _, err := changeServerRef(t, client, operation, serverRefFor(t, 5003), false); transport.ErrorCode(err) != transport.CodeIMAPTimeout {
				t.Fatalf("failed flag read = %v, want %s", err, transport.CodeIMAPTimeout)
			}
			client.send.Imap = &noFlagReaderOperator{ImapOperator: operator}
			if _, err := changeServerRef(t, client, operation, serverRefFor(t, 5003), false); errorCodeForTest(err) != "imap_flag_read_unsupported" {
				t.Fatalf("change without a flag reader = %v", err)
			}
			if operator.mutationCalls != 0 {
				t.Fatalf("%d changes without a proven message", operator.mutationCalls)
			}
		})
	}
}

func TestServerRefDeleteRefusesATrashedMessage(t *testing.T) {
	client, operator := serverMutationFixture(t, "srv-trashed@gmail.com")
	_, err := changeServerRef(t, client, "delete", serverRefIn(t, "Trash", 5003), false)
	if transport.ErrorCode(err) != transport.CodeMessageAlreadyTrashed || operator.mutationCalls != 0 {
		t.Fatalf("delete in Trash = %v, calls=%d", err, operator.mutationCalls)
	}
}

func TestMessageStateOfAServerRef(t *testing.T) {
	for _, test := range []struct {
		name      string
		uid       uint32
		server    transport.FlagState
		wantState string
		wantLocal mail.LocalIndexFlags
		wantAgree bool
		wantNote  string
	}{
		{
			name: "local copy agrees", uid: 5001, server: transport.FlagState{UIDValidity: 900, Flags: []string{`\Seen`}},
			wantState: mail.MessageServerStateObserved, wantLocal: mail.LocalIndexFlags{Read: true}, wantAgree: true, wantNote: messageStateStalenessNote,
		},
		{
			name: "local copy differs", uid: 5001, server: transport.FlagState{UIDValidity: 900, Flags: []string{`\Flagged`}},
			wantState: mail.MessageServerStateObserved, wantLocal: mail.LocalIndexFlags{Read: true}, wantNote: messageStateStalenessNote,
		},
		{
			name: "unflagged message without a local copy", uid: 5003, server: transport.FlagState{UIDValidity: 900},
			wantState: mail.MessageServerStateObserved, wantNote: serverOnlyStateNote,
		},
		{
			name: "message gone", uid: 5001, server: transport.FlagState{UIDValidity: 900, Missing: true},
			wantState: mail.MessageServerStateMissing, wantNote: serverOnlyStateNote,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-state@gmail.com")
			operator.flagState = test.server
			ref := serverRefFor(t, test.uid)
			state, err := client.MessageState(context.Background(), ref)
			if err != nil || state.Ref != ref || state.ServerState != test.wantState || state.ServerUID != test.uid || state.ServerUIDValidity != 900 {
				t.Fatalf("state = %+v, %v", state, err)
			}
			if len(state.ServerFlags) != len(test.server.Flags) || (len(test.server.Flags) > 0 && !reflect.DeepEqual(state.ServerFlags, test.server.Flags)) {
				t.Fatalf("server flags = %v, want %v", state.ServerFlags, test.server.Flags)
			}
			if state.LocalIndexFlags != test.wantLocal || state.FlagsAgree != test.wantAgree || state.StalenessNote != test.wantNote {
				t.Fatalf("local side = %+v agree=%t note=%q", state.LocalIndexFlags, state.FlagsAgree, state.StalenessNote)
			}
		})
	}
	if _, err := (&Client{}).MessageState(context.Background(), serverRefFor(t, 5003)); errorCodeForTest(err) != "mail_store_unavailable" {
		t.Fatalf("state without a store = %v, want mail_store_unavailable", err)
	}
}

func TestServerRefWorksInBatchChanges(t *testing.T) {
	flagged := true
	archive := serverMailboxRef(t, "Archive")
	for _, test := range []struct {
		operation mail.BatchOperation
		item      mail.BatchItem
	}{
		{operation: mail.BatchOperationMark, item: mail.BatchItem{Flagged: &flagged}},
		{operation: mail.BatchOperationCopy, item: mail.BatchItem{Mailbox: archive}},
		{operation: mail.BatchOperationMove, item: mail.BatchItem{Mailbox: archive}},
		{operation: mail.BatchOperationDelete},
	} {
		t.Run(test.operation, func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-batch-change@gmail.com")
			operator.searchMatchesByMailbox["Archive"] = []int{0, 1, 0, 1}
			if test.operation == mail.BatchOperationMove {
				operator.searchMatchesByMailbox["Archive"] = []int{0}
			}
			service := mail.NewService(client)
			first, second := test.item, test.item
			first.ID, first.Ref = "indexed", serverRefFor(t, 5001)
			second.ID, second.Ref = "server-only", serverRefFor(t, 5003)
			result, err := service.ExecuteBatch(context.Background(), mail.BatchRequest{Operation: test.operation, Concurrency: 1, Items: []mail.BatchItem{first, second}})
			if err != nil || result.Completed != 2 || operator.mutationCalls != 2 {
				t.Fatalf("batch = %+v, %v, calls=%d", result, err, operator.mutationCalls)
			}
			second.Ref = first.Ref
			_, err = service.ExecuteBatch(context.Background(), mail.BatchRequest{Operation: test.operation, Items: []mail.BatchItem{first, second}})
			if errorCodeForTest(err) != "invalid_argument" || operator.mutationCalls != 2 {
				t.Fatalf("a repeated server ref = %v, calls=%d; want invalid_argument before any change", err, operator.mutationCalls)
			}
		})
	}
}

// The local ref comes from a listing, as a caller gets it. In a label mailbox
// its UID belongs to All Mail, so only the headers connect it to the server ref.
func TestBatchRecognizesAListedMessageByItsServerRef(t *testing.T) {
	flagged := true
	archive := serverMailboxRef(t, "Archive")
	for _, label := range []bool{false, true} {
		t.Run(fmt.Sprintf("label=%t", label), func(t *testing.T) {
			client, operator := serverMutationFixture(t, "srv-batch-both@gmail.com")
			if label {
				header := labelHeader("Antw.: Status Update", "a")
				replaceInboxByLabels(t, client.store, labelMessage{102, "Status Update", header},
					labelMessage{103, "Another Subject", labelHeader("Another Subject", "b")})
				operator.raw = []byte(header + "Body\r\n")
			}
			page, err := client.ListMessages(context.Background(), mail.ListMessagesRequest{MailboxRef: serverMailboxRef(t, "INBOX"), Limit: 5})
			if err != nil || len(page.Messages) != 2 {
				t.Fatalf("ListMessages() = %+v, %v", page, err)
			}
			listed := map[string]string{}
			for _, message := range page.Messages {
				ref, err := mailref.DecodeMessage(message.Ref)
				if err != nil {
					t.Fatal(err)
				}
				listed[ref.LibraryID] = message.Ref
			}
			service := mail.NewService(client)
			change := func(operation, localRef string) (mail.BatchResult, error) {
				items := []mail.BatchItem{{ID: "listed", Ref: localRef}, {ID: "fresh", Ref: serverRefFor(t, 5001)}}
				for index := range items {
					switch operation {
					case mail.BatchOperationMark:
						items[index].Flagged = &flagged
					case mail.BatchOperationCopy, mail.BatchOperationMove:
						items[index].Mailbox = archive
					}
				}
				return service.ExecuteBatch(context.Background(), mail.BatchRequest{Operation: operation, Items: items})
			}
			for _, operation := range serverRefChanges {
				if _, err := change(operation, listed["102"]); errorCodeForTest(err) != "invalid_argument" ||
					!strings.Contains(err.Error(), `"listed" (local ref) and "fresh" (server ref)`) || operator.mutationCalls != 0 {
					t.Fatalf("%s of one message by both refs = %v, calls=%d; want invalid_argument before any change", operation, err, operator.mutationCalls)
				}
			}
			if result, err := change(mail.BatchOperationMark, listed["103"]); err != nil || result.Completed != 2 || operator.mutationCalls != 2 {
				t.Fatalf("mark of two messages = %+v, %v, calls=%d", result, err, operator.mutationCalls)
			}
		})
	}
}
