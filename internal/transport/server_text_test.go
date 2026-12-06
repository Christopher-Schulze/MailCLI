package transport

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestBoundedServerTextStripsControlsAndTruncatesOnUTF8Boundary(t *testing.T) {
	if got := BoundedServerText("a\x00b\tc\r\n\u0085d"); got != "abcd" {
		t.Fatalf("BoundedServerText() = %q, want control-free text %q", got, "abcd")
	}
	got := BoundedServerText(strings.Repeat("é", MaxServerTextBytes/2) + "x")
	if len(got) != MaxServerTextBytes || !strings.HasSuffix(got, "é") || !utf8.ValidString(got) {
		t.Fatalf("BoundedServerText() length=%d valid=%t suffix=%q", len(got), utf8.ValidString(got), got[len(got)-3:])
	}
	if got := BoundedServerLines("4.3.0 Greylisted\n4.3.0 Try later"); got != "4.3.0 Greylisted 4.3.0 Try later" {
		t.Fatalf("BoundedServerLines() = %q, want the lines joined by a space", got)
	}
}
