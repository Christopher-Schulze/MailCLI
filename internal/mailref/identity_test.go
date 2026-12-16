package mailref

import (
	"errors"
	"testing"
)

func TestTokenPayloadRequiresCanonicalBase64(t *testing.T) {
	for _, test := range []struct {
		token string
		valid bool
	}{
		{token: "msg_QQ", valid: true}, {token: "msg_QR"}, {token: "msg_QQ\n"},
	} {
		t.Run(test.token, func(t *testing.T) {
			payload, err := DecodeTokenPayload("msg_", test.token)
			if test.valid {
				if err != nil || string(payload) != "A" {
					t.Fatalf("canonical token rejected: %q, %v", payload, err)
				}
				return
			}
			var coded interface{ ErrorCode() string }
			if !errors.As(err, &coded) || coded.ErrorCode() != "invalid_reference" {
				t.Fatalf("noncanonical token accepted or untyped: %q, %v", payload, err)
			}
		})
	}
}

// A batch rejects two items that name one message, so a macOS server ref needs
// the account, the mailbox, the UIDVALIDITY and the UID in its identity.
func TestServerRefIdentityNamesOneServerMessage(t *testing.T) {
	const account = "11111111-1111-4111-8111-111111111111"
	base := Server{AccountID: account, MailboxPath: []string{"Projekte", "Caf\u00e9"}, UIDValidity: 700, UID: 42}
	identity := func(t *testing.T, change func(*Server)) MessageIdentity {
		t.Helper()
		ref := base
		if change != nil {
			change(&ref)
		}
		token, err := EncodeServer(ref)
		if err != nil {
			t.Fatal(err)
		}
		key, err := MessageIdentityKey(token)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	for _, test := range []struct {
		name   string
		change func(*Server)
		equal  bool
	}{
		{name: "decomposed mailbox name", change: func(ref *Server) { ref.MailboxPath = []string{"Projekte", "Cafe\u0301"} }, equal: true},
		{name: "another UID", change: func(ref *Server) { ref.UID = 43 }},
		{name: "another UIDVALIDITY", change: func(ref *Server) { ref.UIDValidity = 701 }},
		{name: "another mailbox", change: func(ref *Server) { ref.MailboxPath = []string{"Projekte"} }},
		{name: "joined mailbox path", change: func(ref *Server) { ref.MailboxPath = []string{"Projekte/Caf\u00e9"} }},
		{name: "another account", change: func(ref *Server) { ref.AccountID = "22222222-2222-4222-8222-222222222222" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			first, second := identity(t, nil), identity(t, test.change)
			if (first == second) != test.equal {
				t.Fatalf("identities %+v and %+v: equal = %t, want %t", first, second, first == second, test.equal)
			}
		})
	}
}

func TestMailboxIdentityNormalizesWithoutComponentCollisions(t *testing.T) {
	for _, test := range []struct {
		name  string
		first []string
		last  []string
		equal bool
	}{
		{name: "NFC", first: []string{"Caf\u00e9"}, last: []string{"Cafe\u0301"}, equal: true},
		{name: "slash", first: []string{"a/b"}, last: []string{"a", "b"}},
		{name: "NUL", first: []string{"a\x00b"}, last: []string{"a", "b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var identities []MailboxIdentity
			for _, path := range [][]string{test.first, test.last} {
				token, err := EncodeMailbox("account", path)
				if err != nil {
					t.Fatal(err)
				}
				identity, err := MailboxIdentityKey(token)
				if err != nil {
					t.Fatal(err)
				}
				identities = append(identities, identity)
			}
			if (identities[0] == identities[1]) != test.equal {
				t.Fatalf("mailbox identities=%+v", identities)
			}
		})
	}
}
