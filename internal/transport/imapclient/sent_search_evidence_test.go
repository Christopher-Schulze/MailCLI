package imapclient

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestSentAppendRequiresValidSearchEvidence(t *testing.T) {
	messageID := "<search-proof@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	for _, response := range []struct {
		name  string
		lines []string
	}{
		{name: "zero", lines: []string{"* SEARCH 0"}},
		{name: "negative", lines: []string{"* SEARCH -1"}},
		{name: "overflow", lines: []string{"* SEARCH 4294967296"}},
		{name: "text", lines: []string{"* SEARCH garbage"}},
		{name: "duplicate identities", lines: []string{"* SEARCH 1 1"}},
		{name: "repeated empty", lines: []string{"* SEARCH", "* SEARCH"}},
		{name: "contradictory", lines: []string{"* SEARCH", "* SEARCH 1"}},
		{name: "invalid prefix", lines: []string{"* SEARCHING"}},
	} {
		for _, afterAppend := range []bool{false, true} {
			phase := "before APPEND"
			if afterAppend {
				phase = "after APPEND"
			}
			t.Run(response.name+" "+phase, func(t *testing.T) {
				lines := append(append([]string(nil), response.lines...), "<tag> OK SEARCH completed")
				responses := [][]string{lines}
				if afterAppend {
					responses = [][]string{nil, lines}
				}
				srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true, searchResponses: responses})
				client, cfg := newFakeClient(t, srv)
				t.Cleanup(func() {
					if err := client.Close(); err != nil {
						t.Error(err)
					}
				})
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				source := &appendContinuationReader{reader: bytes.NewReader(message)}
				evidence, err := client.AppendToSentReader(ctx, cfg, source, int64(len(message)), messageID)
				wantCode := transport.CodeIMAPResponseMalformed
				if afterAppend {
					wantCode = transport.CodeIMAPAppendOutcomeUnknown
				}
				if err == nil || transport.ErrorCode(err) != wantCode || evidence != (transport.AppendEvidence{}) {
					t.Fatalf("APPEND = %+v, %v; want %s", evidence, err, wantCode)
				}
				if afterAppend && transport.ErrorCode(errors.Unwrap(err)) != transport.CodeIMAPResponseMalformed {
					t.Fatalf("uncertain APPEND lost malformed SEARCH cause: %v", err)
				}
				called, _, _, data := srv.AppendRecord()
				appendCommands := 0
				for _, command := range srv.Commands() {
					if command == "APPEND" {
						appendCommands++
					}
				}
				if afterAppend {
					if !called || appendCommands != 1 || !bytes.Equal(data, message) {
						t.Fatalf("uncertain APPEND dispatched %d times with data %q", appendCommands, data)
					}
				} else if called || appendCommands != 0 || source.reads != 0 {
					t.Fatalf("invalid absence started APPEND: committed=%t, commands=%d, reads=%d", called, appendCommands, source.reads)
				}
			})
		}
	}
}

func TestSentAppendValidSearchEvidence(t *testing.T) {
	messageID := "<search-proof@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	for _, test := range []struct {
		name     string
		lines    []string
		existing bool
		appended bool
		code     string
	}{
		{name: "empty", lines: []string{"* SEARCH"}, appended: true},
		{name: "omitted empty", appended: true},
		{name: "one verified", lines: []string{"* SEARCH 42"}, existing: true},
		{name: "multiple", lines: []string{"* SEARCH 42 43"}, existing: true, code: transport.CodeIMAPAmbiguousMessageID},
	} {
		t.Run(test.name, func(t *testing.T) {
			lines := append(append([]string(nil), test.lines...), "<tag> OK SEARCH completed")
			cfg := fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
				searchResponses: [][]string{lines}}
			if test.existing {
				cfg.searchMatchID = messageID
			}
			srv := newFakeServer(t, cfg)
			client, transportConfig := newFakeClient(t, srv)
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			evidence, err := client.AppendToSent(context.Background(), transportConfig, message, messageID)
			if (err != nil) != (test.code != "") || transport.ErrorCode(err) != test.code {
				t.Fatalf("APPEND = %+v, %v", evidence, err)
			}
			called, _, _, data := srv.AppendRecord()
			if called != test.appended || evidence.Appended != test.appended {
				t.Fatalf("APPEND committed=%t, evidence=%+v", called, evidence)
			}
			if err == nil && (evidence.UID != 42 || evidence.MatchCount != 1 || evidence.UIDValidity != 12345 || (called && !bytes.Equal(data, message))) {
				t.Fatalf("Sent evidence = %+v, data=%q", evidence, data)
			}
		})
	}
}

func TestSentAppendVerifiesEverySearchCandidateExactly(t *testing.T) {
	messageID := "<Case-Proof@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	header := func(id string) []byte { return []byte("Message-ID: " + id + "\r\n\r\nBody\r\n") }
	for _, test := range []struct {
		name     string
		search   string
		payloads map[uint32][]byte
		appended bool
		uid      uint32
		searches int
	}{
		{name: "case-different candidate beside the exact one", search: "* SEARCH 41 42",
			payloads: map[uint32][]byte{41: header(messageID), 42: header("<case-proof@example.com>")}, uid: 41, searches: 1},
		{name: "only an inexact candidate", search: "* SEARCH 41",
			payloads: map[uint32][]byte{41: header("<case-proof@example.com>")}, appended: true, uid: 42, searches: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
				searchResponses: [][]string{{test.search, "<tag> OK SEARCH completed"}}, fetchPayloadByUID: test.payloads})
			client, cfg := newFakeClient(t, srv)
			t.Cleanup(func() {
				if err := client.Close(); err != nil {
					t.Error(err)
				}
			})
			evidence, err := client.AppendToSent(context.Background(), cfg, message, messageID)
			if err != nil || evidence.Appended != test.appended || evidence.UID != test.uid || evidence.MatchCount != 1 {
				t.Fatalf("APPEND = %+v, %v; want appended %t with UID %d", evidence, err, test.appended, test.uid)
			}
			if called, _, _, _ := srv.AppendRecord(); called != test.appended {
				t.Fatalf("APPEND committed = %t, want %t", called, test.appended)
			}
			searches := 0
			for _, command := range srv.Commands() {
				if command == "SEARCH" {
					t.Fatal("the Sent check sent a plain SEARCH")
				}
				if command == "UID SEARCH" {
					searches++
				}
			}
			if searches != test.searches || srv.SearchCalls() != test.searches {
				t.Fatalf("UID SEARCH commands = %d (%d Message-ID searches), want one per check (%d)", searches, srv.SearchCalls(), test.searches)
			}
		})
	}
}

func TestSentAppendOmittedSearchAfterAppendStaysUnknown(t *testing.T) {
	messageID := "<search-proof@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	// The first search runs before APPEND; the copy stays invisible in the
	// search after it and in every repeated one.
	omitted := []string{"<tag> OK SEARCH completed"}
	srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
		searchResponses: [][]string{nil, omitted, omitted, omitted, omitted}})
	client, cfg := newFakeClient(t, srv)
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	evidence, err := client.AppendToSent(context.Background(), cfg, message, messageID)
	if transport.ErrorCode(err) != transport.CodeIMAPAppendOutcomeUnknown || evidence != (transport.AppendEvidence{}) {
		t.Fatalf("APPEND = %+v, %v; want %s", evidence, err, transport.CodeIMAPAppendOutcomeUnknown)
	}
	if calls := srv.SearchCalls(); calls != 5 {
		t.Fatalf("SEARCH calls = %d, want one before and four after APPEND", calls)
	}
	appendCommands := 0
	for _, command := range srv.Commands() {
		if command == "APPEND" {
			appendCommands++
		}
	}
	if called, _, _, data := srv.AppendRecord(); !called || appendCommands != 1 || !bytes.Equal(data, message) {
		t.Fatalf("APPEND committed=%t dispatched %d times", called, appendCommands)
	}
}

// A server may show the appended message a moment later. The repeated search
// completes the send; every other answer keeps its outcome, and no case sends
// a second APPEND.
func TestSentAppendRepeatsTheSearchUntilTheCopyIsVisible(t *testing.T) {
	messageID := "<late-copy@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	hidden := []string{"* SEARCH", "<tag> OK SEARCH completed"}
	for _, test := range []struct {
		name       string
		searches   [][]string
		validities uint32 // UIDVALIDITY of every SELECT after the first; zero keeps it
		code       string
		cause      string
		after      []string
	}{
		{name: "visible on the second repetition", searches: [][]string{nil, hidden, hidden},
			after: []string{"UID SEARCH", "SELECT", "UID SEARCH", "SELECT", "UID SEARCH", "UID FETCH"}},
		{name: "two copies on the repetition", searches: [][]string{nil, hidden, {"* SEARCH 42 43", "<tag> OK SEARCH completed"}},
			code: transport.CodeIMAPAmbiguousMessageID, after: []string{"UID SEARCH", "SELECT", "UID SEARCH", "UID FETCH"}},
		{name: "rebuilt mailbox", searches: [][]string{nil, hidden}, validities: 999,
			code: transport.CodeIMAPAppendOutcomeUnknown, cause: transport.CodeMailboxUIDValidityChanged,
			after: []string{"UID SEARCH", "SELECT"}},
		{name: "malformed repetition", searches: [][]string{nil, hidden, {"* SEARCH garbage", "<tag> OK SEARCH completed"}},
			code: transport.CodeIMAPAppendOutcomeUnknown, cause: transport.CodeIMAPResponseMalformed,
			after: []string{"UID SEARCH", "SELECT", "UID SEARCH"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true, searchResponses: test.searches}
			if test.validities != 0 {
				config.changedUIDValidityAfter, config.changedUIDValidityValue = 1, test.validities
			}
			srv := newFakeServer(t, config)
			client, cfg := newFakeClient(t, srv)
			evidence, err := client.AppendToSent(context.Background(), cfg, message, messageID)
			if closeErr := client.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if transport.ErrorCode(err) != test.code || test.cause != "" && transport.ErrorCode(errors.Unwrap(err)) != test.cause {
				t.Fatalf("APPEND = %+v, %v; want code %q with cause %q", evidence, err, test.code, test.cause)
			}
			if test.code == "" && (!evidence.Appended || evidence.UID != 42 || evidence.UIDValidity != 12345 || evidence.MatchCount != 1) {
				t.Fatalf("evidence of the late copy = %+v", evidence)
			}
			if test.code != "" && evidence != (transport.AppendEvidence{}) {
				t.Fatalf("a failed check returned evidence %+v", evidence)
			}
			// The client does not wait for the server to process LOGOUT.
			commands := slices.DeleteFunc(srv.Commands(), func(command string) bool { return command == "LOGOUT" })
			position := slices.Index(commands, "APPEND")
			if position < 0 || !slices.Equal(commands[position+1:], test.after) {
				t.Fatalf("commands = %v, want one APPEND followed by %v", commands, test.after)
			}
		})
	}
}

func TestSentAppendRepetitionStopsWithTheContext(t *testing.T) {
	messageID := "<late-copy@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nBody\r\n")
	srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
		searchResponses: [][]string{nil, {"* SEARCH", "<tag> OK SEARCH completed"}}})
	client, cfg := newFakeClient(t, srv)
	client.sentRecheckDelays = []time.Duration{10 * time.Second}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for srv.SearchCalls() < 2 {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	started := time.Now()
	evidence, err := client.AppendToSent(ctx, cfg, message, messageID)
	if transport.ErrorCode(err) != transport.CodeIMAPAppendOutcomeUnknown || !errors.Is(err, context.Canceled) || evidence != (transport.AppendEvidence{}) {
		t.Fatalf("canceled repetition = %+v, %v; want %s", evidence, err, transport.CodeIMAPAppendOutcomeUnknown)
	}
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the canceled repetition still waited %s", waited)
	}
	if calls := srv.SearchCalls(); calls != 2 {
		t.Fatalf("SEARCH calls = %d, want none after the cancellation", calls)
	}
}
