package smtpclient

import (
	"testing"
)

// FuzzParseSMTPResponseLine feeds server-controlled reply lines to the parser
// and checks every accepted reply code and continuation marker.
func FuzzParseSMTPResponseLine(f *testing.F) {
	for _, seed := range []string{"250 OK", "250-PIPELINING", "354", "220 smtp.example.com ESMTP", "999 x", "+25 x", "25", "2500 x", "550-5.7.1 rejected"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		code, continued, text, err := parseSMTPResponseLine(line)
		if err != nil {
			return
		}
		if code < 100 || code > 599 {
			t.Fatalf("parseSMTPResponseLine(%q) accepted reply code %d", line, code)
		}
		for index := range 3 {
			if line[index] < '0' || line[index] > '9' {
				t.Fatalf("parseSMTPResponseLine(%q) accepted a non-digit reply code", line)
			}
		}
		if len(line) == 3 {
			if continued || text != "" {
				t.Fatalf("bare code %q returned continuation %v, text %q", line, continued, text)
			}
			return
		}
		if continued != (line[3] == '-') || text != line[4:] {
			t.Fatalf("parseSMTPResponseLine(%q) = continuation %v, text %q", line, continued, text)
		}
	})
}
