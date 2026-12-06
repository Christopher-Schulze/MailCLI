package imapclient

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"testing"

	"mailcli/internal/transport"
)

// Only the Trash mailbox itself counts as Trash: IMAP mailbox names are
// case-sensitive except INBOX.
func TestDeleteComparesTheTrashMailboxByExactName(t *testing.T) {
	for _, test := range []struct {
		source  string
		trashed bool
	}{
		{source: "trash"},
		{source: "Trash", trashed: true},
	} {
		t.Run(test.source, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{
				authOK: true, trashMboxes: []string{"Trash"}, otherMboxes: []string{"INBOX", "trash"}, moveSupported: true,
			})
			host, rawPort, err := net.SplitHostPort(srv.Addr())
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(rawPort)
			if err != nil {
				t.Fatal(err)
			}
			client := New()
			client.TLSConfig = &tls.Config{InsecureSkipVerify: true}
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			cfg := transport.ImapConfig{Host: host, Port: port, Username: "user", Password: "pass"}
			evidence, err := client.DeleteMessage(context.Background(), cfg, test.source, 42, 12345, "<transfer@example.com>")
			if test.trashed {
				if transport.ErrorCode(err) != transport.CodeMessageAlreadyTrashed {
					t.Fatalf("delete from Trash = %+v, %v; want %s", evidence, err, transport.CodeMessageAlreadyTrashed)
				}
				return
			}
			if err != nil || evidence.Command != "DELETE" || evidence.TargetMailbox != "Trash" {
				t.Fatalf("delete from %q = %+v, %v; want a move to Trash", test.source, evidence, err)
			}
		})
	}
	if !sameMailboxName("inbox", "INBOX") || sameMailboxName("trash", "Trash") {
		t.Fatal("mailbox names lost INBOX case-insensitivity or exact comparison")
	}
}
