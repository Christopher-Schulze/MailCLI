package imapclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
)

func TestFetchMessageReaderWithFlagsReadsBothInOneCommand(t *testing.T) {
	body := "Message-ID: <flags@example.com>\r\n\r\nBody\r\n"
	for _, test := range []struct {
		name     string
		response string
		flags    []string
		observed bool
	}{
		{
			name:     "flags before body",
			response: fmt.Sprintf("* 1 FETCH (UID 42 FLAGS (\\Seen \\Flagged) BODY[] {%d}\r\n%s)\r\n<tag> OK done\r\n", len(body), body),
			flags:    []string{`\Seen`, `\Flagged`}, observed: true,
		},
		{
			name:     "flags after body",
			response: fmt.Sprintf("* 1 FETCH (UID 42 BODY[] {%d}\r\n%s FLAGS ())\r\n<tag> OK done\r\n", len(body), body),
			flags:    []string{}, observed: true,
		},
		{
			name:     "later flag update wins",
			response: fmt.Sprintf("* 1 FETCH (UID 42 FLAGS () BODY[] {%d}\r\n%s)\r\n* 1 FETCH (UID 42 FLAGS (\\Deleted))\r\n<tag> OK done\r\n", len(body), body),
			flags:    []string{`\Deleted`}, observed: true,
		},
		{
			name:     "other UID flags are ignored",
			response: fmt.Sprintf("* 2 FETCH (UID 43 FLAGS (\\Seen))\r\n* 1 FETCH (UID 42 BODY[] {%d}\r\n%s)\r\n<tag> OK done\r\n", len(body), body),
		},
		{
			name:     "no flags returned",
			response: fmt.Sprintf("* 1 FETCH (UID 42 BODY[] {%d}\r\n%s)\r\n<tag> OK done\r\n", len(body), body),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newFakeServer(t, fakeServerConfig{authOK: true, otherMboxes: []string{"INBOX"}, fetchResponse: []byte(test.response)})
			client, cfg := newFakeClient(t, server)
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			result, err := client.FetchMessageReaderWithFlags(context.Background(), cfg, "INBOX", 42, 12345, 1024)
			if err != nil {
				t.Fatal(err)
			}
			payload, readErr := io.ReadAll(result.Source)
			if err := errors.Join(readErr, result.Source.Close()); err != nil {
				t.Fatal(err)
			}
			if string(payload) != body || result.Size != int64(len(body)) {
				t.Fatalf("source = %q (%d bytes)", payload, result.Size)
			}
			if result.FlagsObserved != test.observed || (test.observed && !slices.Equal(result.Flags, test.flags)) || (!test.observed && result.Flags != nil) {
				t.Fatalf("flags = %q observed=%v, want %q observed=%v", result.Flags, result.FlagsObserved, test.flags, test.observed)
			}
			if fetches := server.UIDFetchArguments(); !slices.Equal(fetches, []string{"42 (FLAGS BODY.PEEK[])"}) {
				t.Fatalf("UID FETCH arguments = %q, want one FLAGS and BODY.PEEK[] request", fetches)
			}
		})
	}
}
