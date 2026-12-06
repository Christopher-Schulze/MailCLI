package mail

import (
	"encoding/base64"
	"testing"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
)

func encodedHeaderWord(t *testing.T, charsetName string, codec encoding.Encoding, value string) string {
	t.Helper()
	encoded, err := codec.NewEncoder().String(value)
	if err != nil {
		t.Fatal(err)
	}
	return "=?" + charsetName + "?B?" + base64.StdEncoding.EncodeToString([]byte(encoded)) + "?="
}

// Encoded words in every linked charset decode in the Sent identity subject
// and in the forwarded quote's sender line.
func TestHeaderDecodingSupportsLinkedCharsets(t *testing.T) {
	for _, test := range []struct {
		charset string
		codec   encoding.Encoding
		value   string
	}{
		{charset: "ISO-2022-JP", codec: japanese.ISO2022JP, value: "会議の資料"},
		{charset: "KOI8-R", codec: charmap.KOI8R, value: "Привет мир"},
		{charset: "windows-1252", codec: charmap.Windows1252, value: "Café “quoted”"},
	} {
		t.Run(test.charset, func(t *testing.T) {
			word := encodedHeaderWord(t, test.charset, test.codec, test.value)
			if got := decodeMessageHeader(word); got != test.value {
				t.Fatalf("decodeMessageHeader(%q) = %q, want %q", word, got, test.value)
			}
			if got := formatForwardQuoteFrom(ThreadSource{From: word}, Message{}); got != test.value {
				t.Fatalf("formatForwardQuoteFrom(%q) = %q, want %q", word, got, test.value)
			}
		})
	}
	if got := decodeMessageHeader("  =?x-unknown?B?AAAA?=  "); got != "=?x-unknown?B?AAAA?=" {
		t.Fatalf("undecodable header = %q, want the trimmed raw value", got)
	}
}
