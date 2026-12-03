package imapclient

import (
	"context"
	"slices"
	"testing"

	"mailcli/internal/transport"
)

func TestListMatchesResponseKeywordCaseInsensitively(t *testing.T) {
	for _, keyword := range []string{"LIST", "list", "List"} {
		t.Run(keyword, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{
				authOK: true,
				listResponse: []byte("* " + keyword + " () \".\" \"Archive\"\r\n" +
					"* " + keyword + " (\\Sent) \".\" \"Sent\"\r\n"),
			})
			client, cfg := newFakeClient(t, srv)
			mailboxes, err := client.ListMailboxes(context.Background(), cfg)
			if err != nil {
				t.Fatalf("ListMailboxes() error = %v", err)
			}
			names := make([]string, 0, len(mailboxes))
			for _, mailbox := range mailboxes {
				names = append(names, mailbox.Name)
			}
			if !slices.Equal(names, []string{"Archive", "Sent"}) {
				t.Fatalf("mailboxes = %q, want the upper-case baseline [Archive Sent]", names)
			}
		})
	}
}

func TestSearchMatchesResponseKeywordCaseInsensitively(t *testing.T) {
	tests := []struct {
		name, response, wantCode string
	}{
		{name: "upper", response: "* SEARCH 77"},
		{name: "lower", response: "* search 77"},
		{name: "mixed", response: "* Search 77"},
		{name: "glued keyword", response: "* searchx 77", wantCode: transport.CodeIMAPResponseMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{
				authOK: true, otherMboxes: []string{"INBOX"},
				uidSearchResponse: []string{test.response, "<tag> OK SEARCH completed"},
				fetchPayloadByUID: map[uint32][]byte{
					77: []byte("Message-ID: <remote@example.com>\r\nSubject: Report\r\nFrom: Alice <alice@example.com>\r\n\r\nBody\r\n"),
				},
			})
			client, cfg := newFakeClient(t, srv)
			uid, _, matches, err := client.SearchUID(context.Background(), cfg, "INBOX", "<remote@example.com>")
			if test.wantCode != "" {
				if code := transport.ErrorCode(err); code != test.wantCode {
					t.Fatalf("SearchUID() error = %v, want %s", err, test.wantCode)
				}
				return
			}
			if err != nil || uid != 77 || matches != 1 {
				t.Fatalf("SearchUID() = %d/%d, error = %v; want UID 77 with one match", uid, matches, err)
			}
		})
	}
}

func TestStatusMatchesKeywordAndInboxCaseInsensitively(t *testing.T) {
	const counts = " (MESSAGES 42 UNSEEN 3 UIDNEXT 100 UIDVALIDITY 12345)\r\n<tag> OK STATUS completed\r\n"
	tests := []struct {
		name, requested, response, wantCode string
	}{
		{name: "upper", requested: "INBOX", response: "* STATUS INBOX" + counts},
		{name: "lower keyword and inbox", requested: "INBOX", response: "* status inbox" + counts},
		{name: "mixed keyword", requested: "INBOX", response: "* Status Inbox" + counts},
		{name: "requested lower inbox", requested: "inbox", response: "* STATUS INBOX" + counts},
		{name: "other mailbox case differs", requested: "Archive", response: "* STATUS archive" + counts, wantCode: transport.CodeIMAPResponseMalformed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{authOK: true, otherMboxes: []string{"INBOX", "Archive"}, statusResponse: test.response})
			client, cfg := newFakeClient(t, srv)
			status, err := client.CheckStatus(context.Background(), cfg, test.requested)
			if test.wantCode != "" {
				if code := transport.ErrorCode(err); code != test.wantCode {
					t.Fatalf("CheckStatus() error = %v, want %s", err, test.wantCode)
				}
				return
			}
			if err != nil || status.Messages != 42 || status.Unseen != 3 || status.UIDNext != 100 || status.UIDValidity != 12345 {
				t.Fatalf("CheckStatus() = %+v, error = %v; want the upper-case baseline counts", status, err)
			}
		})
	}
}
