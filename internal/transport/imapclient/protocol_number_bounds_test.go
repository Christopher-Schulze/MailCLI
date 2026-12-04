package imapclient

import "testing"

func TestProtocolNumbersStayWithinUnsigned32Bits(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"0", true},
		{"4294967295", true},
		{"4294967296", false},
		{"18446744073709551615", false},
		{"+1", false},
		{"-1", false},
		{"", false},
	} {
		t.Run(test.value, func(t *testing.T) {
			status, err := parseStatusLine("* STATUS INBOX (MESSAGES "+test.value+" UNSEEN 0 UIDNEXT 1 UIDVALIDITY 1)", nil)
			if (err == nil) != test.valid {
				t.Fatalf("STATUS MESSAGES %q error = %v, want valid %t", test.value, err, test.valid)
			}
			if test.valid && (status.Messages < 0 || status.Messages > 4294967295) {
				t.Fatalf("STATUS MESSAGES %q returned %d", test.value, status.Messages)
			}
			status, err = parseStatusLine("* STATUS INBOX (MESSAGES 4294967295 UNSEEN "+test.value+" UIDNEXT 1 UIDVALIDITY 1)", nil)
			if (err == nil) != test.valid || status.Unseen < 0 {
				t.Fatalf("STATUS UNSEEN %q error = %v (unseen %d), want valid %t", test.value, err, status.Unseen, test.valid)
			}
			if test.value == "" {
				return
			}
			_, size, literal, err := parseLiteralSuffix("* 1 FETCH (BODY[] {" + test.value + "}")
			validLiteral := test.valid
			if test.value == "+1" || test.value == "-1" {
				validLiteral = false
			}
			if (err == nil && literal) != validLiteral || size < 0 {
				t.Fatalf("literal length %q = %d, %t, %v; want valid %t", test.value, size, literal, err, validLiteral)
			}
			var metadata mirrorFetchMetadata
			err = metadata.observe("RFC822.SIZE", fetchValue{kind: fetchValueAtom, text: test.value}, test.value)
			if (err == nil) != test.valid || metadata.size < 0 {
				t.Fatalf("RFC822.SIZE %q error = %v (size %d), want valid %t", test.value, err, metadata.size, test.valid)
			}
		})
	}
}
