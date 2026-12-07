package imapclient

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"mailcli/internal/transport"
)

// The targets below feed server-controlled bytes to each IMAP response parser
// and check properties of every accepted result, not only absence of panics.

func FuzzParseListMailbox(f *testing.F) {
	for _, seed := range []struct {
		line    string
		literal string
	}{
		{`* LIST (\HasNoChildren) "/" "INBOX"`, ""},
		{`* LIST (\HasNoChildren \Sent) "/" "[Gmail]/Gesendet"`, ""},
		{`* LIST (\Noselect) "." "Entw&APw-rfe"`, ""},
		{`* LIST () NIL Archive`, ""},
		{`* LIST (\HasChildren) "/" {11}`, "Ordner/Neu"},
		{`* LIST ((\Weird)) "/" "x"`, ""},
	} {
		f.Add(seed.line, []byte(seed.literal), false)
		f.Add(seed.line, []byte(seed.literal), true)
	}
	f.Fuzz(func(t *testing.T, line string, literal []byte, utf8Encoding bool) {
		encoding := transport.MailboxEncodingModifiedUTF7
		if utf8Encoding {
			encoding = transport.MailboxEncodingUTF8
		}
		parsed, err := parseListMailbox(line, encoding, literal)
		if err != nil {
			return
		}
		if !utf8.ValidString(parsed.displayName) {
			t.Fatalf("accepted %q with invalid UTF-8 display name %q", line, parsed.displayName)
		}
		for _, component := range parsed.displayPath {
			if !utf8.ValidString(component) {
				t.Fatalf("accepted %q with invalid UTF-8 path component %q", line, component)
			}
		}
		if len(parsed.wireName) > len(line)+len(literal) {
			t.Fatalf("wire name of %d bytes exceeds its %d input bytes", len(parsed.wireName), len(line)+len(literal))
		}
	})
}

func FuzzParseStatusLine(f *testing.F) {
	for _, seed := range []string{
		"* STATUS INBOX (MESSAGES 231 UIDNEXT 44292 UIDVALIDITY 1 UNSEEN 3)",
		"* STATUS NIL (MESSAGES 1 UNSEEN 0 UIDNEXT 2 UIDVALIDITY 3)",
		`* STATUS "Entw&APw-rfe" (MESSAGES 4294967295 UNSEEN 0 UIDNEXT 1 UIDVALIDITY 1)`,
		"* STATUS {5} (MESSAGES 1)",
		"* STATUS INBOX (MESSAGES -1)",
	} {
		f.Add(seed, []byte("INBOX"))
	}
	f.Fuzz(func(t *testing.T, line string, literal []byte) {
		status, err := parseStatusLine(line, [][]byte{literal})
		if err != nil {
			return
		}
		if status.Messages < 0 || status.Unseen < 0 {
			t.Fatalf("accepted %q with negative counts %+v", line, status)
		}
	})
}

func FuzzDecodeModifiedUTF7(f *testing.F) {
	for _, seed := range []string{"INBOX", "Entw&APw-rfe", "&-", "&Jjo-!", "&U,BTFw-&ZeVnLIqe-", "&AGE-", "&", "&ZeVnLIqe"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, wire string) {
		decoded, err := decodeModifiedUTF7(wire)
		if err != nil {
			return
		}
		if !utf8.ValidString(decoded) {
			t.Fatalf("decodeModifiedUTF7(%q) = invalid UTF-8 %q", wire, decoded)
		}
		// Every accepted name survives the canonical encoding.
		encoded, err := encodeModifiedUTF7(decoded)
		if err != nil {
			t.Fatalf("encode %q: %v", decoded, err)
		}
		again, err := decodeModifiedUTF7(encoded)
		if err != nil || again != decoded {
			t.Fatalf("round trip of %q through %q = %q, %v", decoded, encoded, again, err)
		}
	})
}

func FuzzParseCopyUIDResponse(f *testing.F) {
	for _, seed := range []string{"COPYUID 38505 304 3956", "copyuid 1 7 9", "COPYUID 0 7 9", "COPYUID 1 7 4294967296", "COPYUID 1 7"} {
		f.Add(seed, uint32(7))
	}
	f.Fuzz(func(t *testing.T, code string, sourceUID uint32) {
		validity, destination, err := parseCopyUIDResponse(code, sourceUID)
		if err != nil {
			if validity != 0 || destination != 0 {
				t.Fatalf("rejected %q returned %d, %d", code, validity, destination)
			}
			return
		}
		fields := strings.Fields(code)
		returned, parseErr := strconv.ParseUint(fields[2], 10, 32)
		if validity == 0 || destination == 0 || sourceUID == 0 || parseErr != nil || uint32(returned) != sourceUID {
			t.Fatalf("accepted %q for source %d as validity %d destination %d", code, sourceUID, validity, destination)
		}
	})
}

func FuzzParseFlagListValue(f *testing.F) {
	for _, seed := range []string{`(\Seen \Answered $Label)`, `()`, `(\*)`, `(\Seen (\Nested))`, `(\Se"en)`, `( \Seen )`} {
		f.Add(seed, false)
		f.Add(seed, true)
	}
	f.Fuzz(func(t *testing.T, value string, allowWildcard bool) {
		flags, err := parseFlagListValue(value, allowWildcard)
		if err != nil {
			return
		}
		for _, flag := range flags {
			if flag == "" || strings.ContainsAny(flag, " ()\"\r\n") {
				t.Fatalf("accepted %q with invalid flag %q", value, flag)
			}
			if !allowWildcard && flag == `\*` {
				t.Fatalf("accepted the wildcard in %q without permission", value)
			}
		}
	})
}

func FuzzParseLiteralSuffix(f *testing.F) {
	for _, seed := range []string{
		"* 1 FETCH (BODY[] {42}", "* LIST () \"/\" {4294967295}", "{4294967296}", "x {}", "x {12a}", `"q {3}"`, "x{3}", "{007}",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		prefix, size, hasLiteral, err := parseLiteralSuffix(line)
		if err != nil || !hasLiteral {
			if hasLiteral || size != 0 {
				t.Fatalf("%q without a literal returned size %d, literal %v", line, size, hasLiteral)
			}
			return
		}
		if size < 0 || uint64(size) > 1<<32-1 {
			t.Fatalf("%q returned out-of-range literal size %d", line, size)
		}
		digits, found := strings.CutPrefix(line, prefix+"{")
		digits, closed := strings.CutSuffix(digits, "}")
		parsed, parseErr := strconv.ParseUint(digits, 10, 64)
		if !found || !closed || parseErr != nil || parsed != uint64(size) {
			t.Fatalf("%q split into prefix %q and size %d, which does not rebuild the line", line, prefix, size)
		}
	})
}

func FuzzParseTaggedCompletionStatus(f *testing.F) {
	for _, seed := range []string{"A1 OK done", "A1 no [TRYCREATE] missing", "A1 BAD", "A1", "A1 PREAUTH x", "A2 OK", "* OK"} {
		f.Add(seed, "A1")
	}
	f.Fuzz(func(t *testing.T, line string, tag string) {
		status, err := parseTaggedCompletionStatus(line, tag)
		if err != nil {
			return
		}
		if status != "OK" && status != "NO" && status != "BAD" {
			t.Fatalf("parseTaggedCompletionStatus(%q, %q) = unknown status %q", line, tag, status)
		}
		if fields := strings.Fields(line); fields[0] != tag {
			t.Fatalf("accepted %q for another tag %q", line, tag)
		}
	})
}
