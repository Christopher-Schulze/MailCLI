package imapclient

import (
	"context"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"mailcli/internal/transport"
)

// serverTextFixture is 10 KiB of server text with control characters and
// multi-byte runes.
func serverTextFixture() string {
	return strings.Repeat("zu groß\x07\tÜber ✓ ", 512)[:10<<10]
}

func requireBoundedServerText(t *testing.T, message, prefix string) {
	t.Helper()
	text, found := strings.CutPrefix(message, prefix)
	if !found {
		t.Fatalf("message %q lost its prefix %q", message, prefix)
	}
	if len(text) > transport.MaxServerTextBytes || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
		t.Fatalf("server text is %d bytes, valid UTF-8 %t, with controls %t", len(text), utf8.ValidString(text), strings.ContainsFunc(text, unicode.IsControl))
	}
}

func TestIMAPMutationRejectionBoundsServerText(t *testing.T) {
	sess, peer, closePeer := newWireCommandFailureSession(t)
	peerDone := serveOneWireCommand(peer, closePeer, "A001 NO "+serverTextFixture()+"\r\n")
	_, _, err := New().doCommandResponse(context.Background(), sess, "A001 UID EXPUNGE 5")
	requireFakePeerComplete(t, peerDone)
	failure, ok := err.(*transport.TransportError)
	if !ok || failure.Code != transport.CodeIMAPMutationFailed {
		t.Fatalf("error = %v, want %s", err, transport.CodeIMAPMutationFailed)
	}
	requireBoundedServerText(t, failure.Message, "IMAP command failed: NO ")
}
