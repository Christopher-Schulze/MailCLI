package imapclient

import (
	"bytes"
	"context"
	"errors"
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
	srv := newFakeServer(t, fakeServerConfig{authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
		searchResponses: [][]string{nil, {"<tag> OK SEARCH completed"}}})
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
