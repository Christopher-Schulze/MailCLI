package imapclient

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/transport"
)

func TestMirrorIMAPReadsSparseInventoryAndExactSourceChunks(t *testing.T) {
	const header = "Subject: A mirrored original\r\n\r\n"
	raw := header + strings.Repeat("a", int(mirrorSourceChunkBytes))
	uids := []int{4, 8, 19, 25, 300}
	requests := make(chan [2]int, 3)
	client, config := mirrorProtocolServer(t, "IMAP4rev1 OBJECTID", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		switch verb {
		case "EXAMINE":
			if !slices.Equal(args, []string{"INBOX"}) {
				return fmt.Errorf("unexpected baseline selection %v", args)
			}
			_, err := fmt.Fprintf(w, "* 5 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 301]\r\n* OK [MAILBOXID (box_A)]\r\n%s OK [READ-ONLY] selected\r\n", tag)
			return err
		case "FETCH":
			var first, last int
			if len(args) != 2 {
				return fmt.Errorf("unexpected inventory arguments %v", args)
			}
			if _, err := fmt.Sscanf(args[0], "%d:%d", &first, &last); err != nil || first < 1 || last < first || last > len(uids) {
				return fmt.Errorf("unexpected inventory range %q", args[0])
			}
			for sequence := last; sequence >= first; sequence-- {
				uid := uids[sequence-1]
				if args[1] == "(UID)" {
					if _, err := fmt.Fprintf(w, "* %d FETCH (UID %d)\r\n", sequence, uid); err != nil {
						return err
					}
					continue
				}
				if args[1] != "(UID FLAGS RFC822.SIZE INTERNALDATE BODY.PEEK[HEADER]<0.65536> EMAILID)" {
					return fmt.Errorf("unbounded or unexpected header request %s", args[1])
				}
				if _, err := fmt.Fprintf(w, "* %d FETCH (UID %d FLAGS (\\Seen) RFC822.SIZE %d INTERNALDATE \" 7-Oct-2026 12:34:56 +0200\" EMAILID (object-%d) BODY[HEADER]<0> {%d}\r\n%s)\r\n",
					sequence, uid, len(raw), uid, len(header), header); err != nil {
					return err
				}
			}
			_, err := fmt.Fprintln(w, tag+" OK fetched\r")
			return err
		case "UID":
			var offset, requested int
			if len(args) != 3 || args[0] != "FETCH" || args[1] != "25" {
				return fmt.Errorf("unexpected UID command %v", args)
			}
			if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &requested); err != nil ||
				offset < 0 || offset > len(raw) || requested < 1 || requested > int(mirrorSourceChunkBytes) {
				return fmt.Errorf("invalid source chunk %q", args[2])
			}
			requests <- [2]int{offset, requested}
			end := offset + min(requested, len(raw)-offset)
			_, err := fmt.Fprintf(w, "* 4 FETCH (UID 25 BODY[]<%d> {%d}\r\n%s)\r\n%s OK fetched\r\n", offset, end-offset, raw[offset:end], tag)
			return err
		default:
			return fmt.Errorf("unexpected command %s %v", verb, args)
		}
	})
	err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		batch, err := mailbox.Inventory(t.Context(), 300, 8, 256, MirrorHeaders)
		if err != nil {
			return err
		}
		if len(batch.Entries) != 2 || !batch.ReachedBase || batch.Entries[0].UID != 19 || batch.Entries[1].UID != 25 ||
			batch.Entries[1].ObjectID != "object-25" || batch.Entries[1].Size != int64(len(raw)) ||
			batch.Entries[1].InternalDate != time.Date(2026, time.October, 7, 10, 34, 56, 0, time.UTC).Unix() ||
			!slices.Equal(batch.Entries[1].Flags, []string{`\Seen`}) || string(batch.Entries[1].Header) != header {
			t.Fatalf("bounded header inventory returned %+v", batch)
		}
		if selection := mailbox.Selection(); selection.UIDValidity != 303 || selection.MailboxID != "box_A" ||
			selection.Protocol != MirrorBaseline {
			t.Fatalf("selected identity %+v", selection)
		}
		if err := mailbox.VerifyInventory(t.Context()); err != nil {
			return err
		}
		reader, err := mailbox.SourceReader(t.Context(), 25, int64(len(raw)))
		if err != nil {
			return err
		}
		body, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(body, []byte(raw)) {
			t.Fatalf("bounded source did not preserve %d bytes: got %d, %v", len(raw), len(body), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("sent %d raw requests, want two bounded chunks", len(requests))
	}
	if first, last := <-requests, <-requests; first != [2]int{0, int(mirrorSourceChunkBytes)} ||
		last != [2]int{int(mirrorSourceChunkBytes), int(mirrorSourceChunkBytes)} {
		t.Fatalf("source boundaries %v and %v", first, last)
	}
}

// The streamed fetch ends a message with a chunk shorter than requested, an
// empty one or a NIL section, whatever size was advertised; only the first
// request is sized by the advertised size. An empty or NIL chunk after the
// first one ends the message only when UID SEARCH still finds the UID after
// NOOP; a message expunged meanwhile fails as not found.
func TestMirrorIMAPSourceUsesVerifiedEmptyAndExactChunkBoundaries(t *testing.T) {
	chunk := int(mirrorSourceChunkBytes)
	for _, test := range []struct {
		name       string
		size       int
		advertised int64
		// nilEnd answers the request at the end with NIL instead of "".
		nilEnd bool
		// expunged makes NOOP report the message expunged and UID SEARCH
		// miss it.
		expunged bool
		requests [][2]int
		// confirmed is whether NOOP and UID SEARCH follow the chunks.
		confirmed bool
	}{
		{"empty literal", 0, 0, false, false, [][2]int{{0, 1}}, false},
		{"ordinary source", 32, 32, false, false, [][2]int{{0, 33}}, false},
		{"delivered larger than advertised", 32, 10, false, false, [][2]int{{0, 11}, {11, chunk}}, false},
		{"delivered smaller than advertised", 10, 32, false, false, [][2]int{{0, 33}}, false},
		{"exact chunk followed by empty quoted string", chunk, int64(chunk), false, false, [][2]int{{0, chunk}, {chunk, chunk}}, true},
		{"exact chunk followed by NIL", chunk, int64(chunk), true, false, [][2]int{{0, chunk}, {chunk, chunk}}, true},
		{"exact chunk followed by empty quoted string of an expunged message", chunk, int64(chunk), false, true, [][2]int{{0, chunk}, {chunk, chunk}}, true},
		{"exact chunk followed by NIL of an expunged message", chunk, int64(chunk), true, true, [][2]int{{0, chunk}, {chunk, chunk}}, true},
		{"short last chunk ends without another request", chunk + 5, int64(chunk), false, false, [][2]int{{0, chunk}, {chunk, chunk}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := bytes.Repeat([]byte{'m'}, test.size)
			wantDigest := sha256.Sum256(original)
			requests := make(chan [2]int, 3)
			confirmations := make(chan string, 2)
			client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "EXAMINE" {
					_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
					return err
				}
				confirm := func(command string) error {
					select {
					case confirmations <- command:
						return nil
					default:
						return errors.New("source reader exceeded its expected existence checks")
					}
				}
				if verb == "NOOP" && len(args) == 0 {
					if err := confirm("NOOP"); err != nil {
						return err
					}
					expunge := ""
					if test.expunged {
						expunge = "* 1 EXPUNGE\r\n"
					}
					_, err := fmt.Fprintf(w, "%s%s OK noop\r\n", expunge, tag)
					return err
				}
				if verb == "UID" && slices.Equal(args, []string{"SEARCH", "UID", "8"}) {
					if err := confirm("UID SEARCH"); err != nil {
						return err
					}
					found := " 8"
					if test.expunged {
						found = ""
					}
					_, err := fmt.Fprintf(w, "* SEARCH%s\r\n%s OK searched\r\n", found, tag)
					return err
				}
				if verb != "UID" || len(args) != 3 || args[0] != "FETCH" || args[1] != "8" {
					return fmt.Errorf("unexpected source command %s %v", verb, args)
				}
				var offset, limit int
				if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil ||
					offset < 0 || offset > len(original) || limit < 1 || limit > int(mirrorSourceChunkBytes) {
					return fmt.Errorf("invalid source boundary %q", args[2])
				}
				select {
				case requests <- [2]int{offset, limit}:
				default:
					return errors.New("source reader exceeded its expected request count")
				}
				if offset > 0 && offset == len(original) {
					value := `""`
					if test.nilEnd {
						value = "NIL"
					}
					_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> %s)\r\n%s OK source complete {17}\r\n", offset, value, tag)
					return err
				}
				end := min(offset+limit, len(original))
				_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n%s)\r\n%s OK source complete {17}\r\n", offset, end-offset, original[offset:end], tag)
				return err
			})
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				reader, err := mailbox.SourceReader(t.Context(), 8, test.advertised)
				if err != nil {
					return err
				}
				digest := sha256.New()
				copied, err := io.Copy(digest, reader)
				if test.expunged {
					if transport.ErrorCode(err) != transport.CodeIMAPMessageNotFound {
						return fmt.Errorf("source of an expunged message read %d bytes with %v, want %s", copied, err, transport.CodeIMAPMessageNotFound)
					}
					return nil
				}
				if err != nil || copied != int64(test.size) || !bytes.Equal(digest.Sum(nil), wantDigest[:]) {
					return fmt.Errorf("incorrect complete source length or digest, copied %d bytes: %v", copied, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(requests) != len(test.requests) {
				t.Fatalf("source made %d requests, want %d", len(requests), len(test.requests))
			}
			for _, want := range test.requests {
				if got := <-requests; got != want {
					t.Fatalf("source request = %v, want %v", got, want)
				}
			}
			var want []string
			if test.confirmed {
				want = []string{"NOOP", "UID SEARCH"}
			}
			var got []string
			for len(confirmations) > 0 {
				got = append(got, <-confirmations)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("existence check sent %v, want %v", got, want)
			}
		})
	}
}

// An empty first answer of a message that advertises bytes fails as not
// found in every form, without NOOP or UID SEARCH, and nothing is read.
func TestMirrorIMAPSourceEmptyFirstAnswerOfAdvertisedMessageIsNotFound(t *testing.T) {
	for _, value := range []string{`""`, "{0}\r\n", "NIL"} {
		t.Run(value, func(t *testing.T) {
			commands := make(chan string, 2)
			client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "EXAMINE" {
					_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
					return err
				}
				select {
				case commands <- strings.Join(append([]string{verb}, args...), " "):
				default:
					return errors.New("source reader sent more than two commands")
				}
				if verb != "UID" || !slices.Equal(args, []string{"FETCH", "8", "(BODY.PEEK[]<0.33>)"}) {
					return fmt.Errorf("unexpected source command %s %v", verb, args)
				}
				_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<0> %s)\r\n%s OK source complete\r\n", value, tag)
				return err
			})
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				reader, err := mailbox.SourceReader(t.Context(), 8, 32)
				if err != nil {
					return err
				}
				copied, err := io.Copy(io.Discard, reader)
				if copied != 0 || transport.ErrorCode(err) != transport.CodeIMAPMessageNotFound {
					return fmt.Errorf("empty first answer read %d bytes with %v, want %s", copied, err, transport.CodeIMAPMessageNotFound)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(commands) != 1 {
				t.Fatalf("source reader sent %d commands, want the one FETCH", len(commands))
			}
		})
	}
}

func TestMirrorIMAPSourceBatchReadsSeveralUIDsWithOneFetch(t *testing.T) {
	sources := map[uint32]string{3: "Subject: three\r\n\r\nthree", 5: "", 9: "Subject: nine\r\n\r\nnine body"}
	lengths := map[uint32]int64{3: int64(len(sources[3])), 5: 0, 9: int64(len(sources[9])), 10: 4}
	body := func(uid uint32, data string) string {
		return fmt.Sprintf("* %d FETCH (UID %d BODY[]<0> {%d}\r\n%s)\r\n", uid, uid, len(data), data)
	}
	valid := body(9, sources[9]) + "* 2 FETCH (FLAGS (\\Seen))\r\n" + body(3, sources[3]) + body(5, "") +
		"* 7 FETCH (UID 7 BODY[]<0> {3}\r\nfoo)\r\n"
	// Every body is cut at one octet more than the largest advertised size.
	cut := len(sources[9]) + 1
	atCut := func(fill string) string { return strings.Repeat(fill, cut) }
	for _, test := range []struct {
		name     string
		response string
		wantCode string
		// want lists the complete bodies returned, with the error if any.
		want map[uint32]string
		// wantCut lists the UIDs reported for the streamed fetch.
		wantCut []uint32
	}{
		{"returned UIDs in any order, an unrequested and an absent UID", valid, "",
			map[uint32]string{3: sources[3], 5: "", 9: sources[9]}, nil},
		{"bodies smaller and larger than advertised but below the cut are delivered",
			body(9, sources[9]) + body(3, sources[3]+"x") + body(10, "ab"), "",
			map[uint32]string{3: sources[3] + "x", 9: sources[9], 10: "ab"}, nil},
		{"a body at the requested cut instead of empty is reported and keeps its neighbours",
			body(9, sources[9]) + body(5, atCut("y")) + body(3, sources[3]), "",
			map[uint32]string{3: sources[3], 9: sources[9]}, []uint32{5}},
		{"a body at the requested cut after its neighbours is reported and keeps them",
			body(9, sources[9]) + body(3, sources[3]) + body(5, atCut("y")), "",
			map[uint32]string{3: sources[3], 9: sources[9]}, []uint32{5}},
		// The response budget is the UID count times the cut, so bodies at the
		// cut never exhaust it, wherever they come in the response.
		{"two bodies at the cut first in the response are reported and keep the bodies after them",
			body(5, atCut("y")) + body(10, atCut("z")) + body(9, sources[9]) + body(3, sources[3]), "",
			map[uint32]string{3: sources[3], 9: sources[9]}, []uint32{5, 10}},
		{"a body beyond the requested cut fails the read and keeps the bodies read before it",
			body(9, sources[9]) + body(5, atCut("y")+"y") + body(3, sources[3]), transport.CodeIMAPRawSourceTooLarge,
			map[uint32]string{9: sources[9]}, nil},
		// An empty body of a message that advertises bytes is absent in every
		// form, while the empty UID 5 that advertises none is delivered.
		{"an empty literal body of an advertised message is absent",
			body(9, sources[9]) + body(10, "") + body(5, ""), "", map[uint32]string{5: "", 9: sources[9]}, nil},
		{"an empty quoted body of an advertised message is absent",
			body(9, sources[9]) + "* 10 FETCH (UID 10 BODY[]<0> \"\")\r\n" + body(5, ""), "", map[uint32]string{5: "", 9: sources[9]}, nil},
		{"a NIL body of an advertised message is absent",
			body(9, sources[9]) + "* 10 FETCH (UID 10 BODY[]<0> NIL)\r\n" + body(5, ""), "", map[uint32]string{5: "", 9: sources[9]}, nil},
		{"a duplicate body", body(3, sources[3]) + body(3, sources[3]), transport.CodeIMAPResponseMalformed, map[uint32]string{}, nil},
		{"another section", "* 1 FETCH (UID 3 BODY[]<1> {1}\r\nx)\r\n", transport.CodeIMAPResponseMalformed, map[uint32]string{}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			commands := make(chan []string, 2)
			client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "EXAMINE" {
					_, err := fmt.Fprintf(w, "* 10 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
					return err
				}
				select {
				case commands <- append([]string{verb}, args...):
				default:
					return errors.New("source batch sent more than one command")
				}
				_, err := fmt.Fprintf(w, "%s%s OK fetched\r\n", test.response, tag)
				return err
			})
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				fetched, err := mailbox.SourceBatch(t.Context(), lengths)
				if transport.ErrorCode(err) != test.wantCode || test.wantCode == "" && err != nil {
					return fmt.Errorf("source batch error = %v, want code %q", err, test.wantCode)
				}
				got := make(map[uint32]string, len(fetched.Sources))
				for uid, data := range fetched.Sources {
					got[uid] = string(data)
				}
				if !maps.Equal(got, test.want) || !slices.Equal(fetched.Cut, test.wantCut) {
					return fmt.Errorf("source batch returned %v and cut %v, want %v and cut %v", got, fetched.Cut, test.want, test.wantCut)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"UID", "FETCH", "3,5,9,10", fmt.Sprintf("(BODY.PEEK[]<0.%d>)", len(sources[9])+1)}
			if got := <-commands; !slices.Equal(got, want) {
				t.Fatalf("source batch command = %q, want %q", got, want)
			}
		})
	}
}

// A body reported at the cut leaves the session usable: the streamed fetch
// reads the whole message on it, larger than advertised.
func TestMirrorIMAPSourceBatchCutBodyStreamsOnTheSameSession(t *testing.T) {
	neighbour := "Subject: nine\r\n\r\nnine body"
	large := strings.Repeat("L", 3*len(neighbour))
	commands := make(chan string, 4)
	client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb == "EXAMINE" {
			_, err := fmt.Fprintf(w, "* 10 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
			return err
		}
		if verb != "UID" || len(args) != 3 || args[0] != "FETCH" {
			return fmt.Errorf("unexpected source command %s %v", verb, args)
		}
		select {
		case commands <- strings.Join(args[1:], " "):
		default:
			return errors.New("the cut body needed more commands than expected")
		}
		var offset, limit int
		if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil {
			return err
		}
		if args[1] == "5,9" {
			_, err := fmt.Fprintf(w, "* 9 FETCH (UID 9 BODY[]<0> {%d}\r\n%s)\r\n* 5 FETCH (UID 5 BODY[]<0> {%d}\r\n%s)\r\n%s OK fetched\r\n",
				len(neighbour), neighbour, limit, large[:limit], tag)
			return err
		}
		end := min(offset+limit, len(large))
		_, err := fmt.Fprintf(w, "* 5 FETCH (UID 5 BODY[]<%d> {%d}\r\n%s)\r\n%s OK fetched\r\n", offset, end-offset, large[offset:end], tag)
		return err
	})
	err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		fetched, err := mailbox.SourceBatch(t.Context(), map[uint32]int64{5: 4, 9: int64(len(neighbour))})
		if err != nil {
			return err
		}
		if string(fetched.Sources[9]) != neighbour || len(fetched.Sources) != 1 || !slices.Equal(fetched.Cut, []uint32{5}) {
			return fmt.Errorf("source batch returned %v and cut %v", fetched.Sources, fetched.Cut)
		}
		reader, err := mailbox.SourceReader(t.Context(), 5, 4)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(reader)
		if err != nil || string(data) != large {
			return fmt.Errorf("streamed source = %d bytes, want %d: %v", len(data), len(large), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cut := len(neighbour) + 1
	want := []string{fmt.Sprintf("5,9 (BODY.PEEK[]<0.%d>)", cut), "5 (BODY.PEEK[]<0.5>)",
		fmt.Sprintf("5 (BODY.PEEK[]<5.%d>)", mirrorSourceChunkBytes)}
	if len(commands) != len(want) {
		t.Fatalf("source made %d commands, want %d", len(commands), len(want))
	}
	for _, command := range want {
		if got := <-commands; got != command {
			t.Fatalf("command = %q, want %q", got, command)
		}
	}
}

func TestMirrorIMAPSourceBatchRejectsInvalidRequests(t *testing.T) {
	client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb != "EXAMINE" {
			return fmt.Errorf("an invalid source batch reached the server: %s %v", verb, args)
		}
		_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 41]\r\n%s OK [READ-ONLY] selected\r\n", tag)
		return err
	})
	tooMany := make(map[uint32]int64, MirrorSourceBatchMessages+1)
	for uid := range uint32(MirrorSourceBatchMessages + 1) {
		tooMany[uid+1] = 1
	}
	err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		for _, lengths := range []map[uint32]int64{
			{}, {0: 1}, {41: 1}, {3: -1}, {3: MirrorSourceBatchBytes, 4: 1}, tooMany,
		} {
			if _, err := mailbox.SourceBatch(t.Context(), lengths); transport.ErrorCode(err) != transport.CodeIMAPInvalidValue {
				return fmt.Errorf("source batch %v error = %v", lengths, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMirrorIMAPEmptyInventorySkipsSequenceFetch(t *testing.T) {
	client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb != "EXAMINE" {
			return fmt.Errorf("empty mailbox received %s %v", verb, args)
		}
		_, err := fmt.Fprintf(w, "* 0 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 1]\r\n%s OK [READ-ONLY] selected\r\n", tag)
		return err
	})
	err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		batch, err := mailbox.Inventory(t.Context(), 0, 0, 1, MirrorUIDsOnly)
		if err != nil || len(batch.Entries) != 0 || !batch.ReachedBase {
			return fmt.Errorf("empty mailbox did not establish empty coverage: %+v %v", batch, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestMirrorIMAPNegotiatesCondstoreThenQresync(t *testing.T) {
	client, config := mirrorProtocolServer(t, "IMAP4rev1 QRESYNC", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb == "ENABLE" && slices.Equal(args, []string{"QRESYNC"}) {
			_, err := fmt.Fprintf(w, "* ENABLED QRESYNC\r\n%s OK enabled\r\n", tag)
			return err
		}
		if verb != "EXAMINE" || len(args) != 2 || args[0] != "INBOX" {
			return fmt.Errorf("unexpected command %s %v", verb, args)
		}
		sequence, delta := 50, ""
		switch args[1] {
		case "(CONDSTORE)":
		case "(QRESYNC (303 50))":
			sequence = 73
			delta = "* VANISHED (EARLIER) 7,10:12\r\n* 2 FETCH (UID 19 MODSEQ (72) FLAGS (\\Seen))\r\n"
		default:
			return fmt.Errorf("did not negotiate mailbox extensions: %v", args)
		}
		_, err := fmt.Fprintf(w, "* 2 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 31]\r\n* OK [HIGHESTMODSEQ %d]\r\n%s%s OK [READ-ONLY] selected\r\n", sequence, delta, tag)
		return err
	})
	var checkpoint MirrorCheckpoint
	err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, checkpoint, func(mailbox *MirrorMailbox) error {
		selection := mailbox.Selection()
		if selection.Protocol != MirrorCondstore || selection.HighestModSeq != 50 || selection.DeltaComplete {
			t.Fatalf("initial extension selection %+v", selection)
		}
		checkpoint = MirrorCheckpoint{UIDValidity: selection.UIDValidity, HighestModSeq: selection.HighestModSeq}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, checkpoint, func(mailbox *MirrorMailbox) error {
		selection := mailbox.Selection()
		if selection.Protocol != MirrorQresync || !selection.DeltaComplete || selection.HighestModSeq != 73 ||
			!slices.Equal(selection.Vanished, []MirrorUIDRange{{First: 7, Last: 7}, {First: 10, Last: 12}}) ||
			len(selection.Changed) != 1 || selection.Changed[0].UID != 19 || selection.Changed[0].ModSeq != 72 ||
			!slices.Equal(selection.Changed[0].Flags, []string{`\Seen`}) {
			t.Fatalf("QRESYNC did not structurally prove changes: %+v", selection)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorIMAPSelectsOnlyAfterMailboxBoundaryAndFallsBack(t *testing.T) {
	for _, test := range []struct {
		name        string
		protocol    MirrorProtocol
		connections int
	}{
		{"closed", MirrorQresync, 1},
		{"missing boundary", MirrorBaseline, 2},
		{"delta budget", MirrorCondstore, 1},
		{"response budget", MirrorBaseline, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			uidNext := uint32(31)
			if test.name == "delta budget" {
				uidNext = 400
			}
			archive := fmt.Sprintf("* 2 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT %d]\r\n", uidNext)
			const modSeq = "* OK [HIGHESTMODSEQ 73]\r\n"
			const delta = "* VANISHED (EARLIER) 7,10:12\r\n* 2 FETCH (UID 19 MODSEQ (72) FLAGS (\\Seen))\r\n"
			selectedArchive := false
			client, config := mirrorProtocolServer(t, "IMAP4rev1 QRESYNC", test.connections, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "ENABLE" && slices.Equal(args, []string{"QRESYNC"}) {
					_, err := fmt.Fprintf(w, "* ENABLED QRESYNC\r\n%s OK enabled\r\n", tag)
					return err
				}
				if verb != "EXAMINE" {
					return fmt.Errorf("unexpected command %s %v", verb, args)
				}
				if slices.Equal(args, []string{"INBOX", "(CONDSTORE)"}) {
					_, err := fmt.Fprintf(w, "* 9 EXISTS\r\n* OK [UIDVALIDITY 202]\r\n* OK [UIDNEXT 24]\r\n* OK [HIGHESTMODSEQ 54]\r\n%s OK selected\r\n", tag)
					return err
				}
				if slices.Equal(args, []string{"Archive", "(QRESYNC (303 50))"}) {
					selectedArchive = true
					old := "* 9 EXISTS\r\n* OK [UIDVALIDITY 202]\r\n* OK [UIDNEXT 24]\r\n* OK [HIGHESTMODSEQ 54]\r\n" +
						"* VANISHED (EARLIER) 19\r\n* 4 FETCH (UID 5 MODSEQ (54) FLAGS (\\Flagged))\r\n"
					body := old + "* OK [CLOSED] previous mailbox\r\n" + archive + modSeq
					switch test.name {
					case "closed":
						body += delta
					case "missing boundary":
						_, err := fmt.Fprintf(w, "%s%s%s OK [CLOSED] tagged boundary is insufficient\r\n", old, archive, tag)
						return err
					case "delta budget":
						var vanished []string
						for uid := 1; uid <= MirrorInventoryLimit+1; uid++ {
							vanished = append(vanished, strconv.Itoa(uid))
						}
						body += "* VANISHED (EARLIER) " + strings.Join(vanished, ",") + "\r\n"
					case "response budget":
						body += strings.Repeat("* OK waiting\r\n", maxFlagResponseCount)
					}
					_, err := fmt.Fprintf(w, "%s%s OK selected\r\n", body, tag)
					return err
				}
				if selectedArchive && test.protocol == MirrorBaseline && slices.Equal(args, []string{"Archive"}) {
					_, err := fmt.Fprintf(w, "%s%s OK baseline\r\n", archive, tag)
					return err
				}
				if selectedArchive && test.protocol == MirrorCondstore && slices.Equal(args, []string{"Archive", "(CONDSTORE)"}) {
					_, err := fmt.Fprintf(w, "%s%s%s OK conditional baseline\r\n", archive, modSeq, tag)
					return err
				}
				return fmt.Errorf("unexpected selection %v", args)
			})
			if err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				if mailbox.Selection().UIDValidity != 202 {
					t.Fatalf("INBOX identity: %+v", mailbox.Selection())
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			checkpoint := MirrorCheckpoint{UIDValidity: 303, HighestModSeq: 50}
			if err := client.WithMirrorMailbox(t.Context(), config, "Archive", MirrorObserveForPublication, checkpoint, func(mailbox *MirrorMailbox) error {
				selection := mailbox.Selection()
				if selection.Protocol != test.protocol || selection.UIDValidity != 303 || selection.UIDNext != uidNext || selection.Exists != 2 {
					t.Fatalf("wrong selected mailbox or fallback: %+v", selection)
				}
				if test.protocol == MirrorQresync {
					if !selection.DeltaComplete || len(selection.Changed) != 1 || selection.Changed[0].UID != 19 ||
						!slices.Equal(selection.Vanished, []MirrorUIDRange{{First: 7, Last: 7}, {First: 10, Last: 12}}) {
						t.Fatalf("previous mailbox crossed the CLOSED boundary: %+v", selection)
					}
				} else if selection.DeltaComplete || len(selection.Changed) != 0 || len(selection.Vanished) != 0 {
					t.Fatalf("unverified delta reached the fallback callback: %+v", selection)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMirrorIMAPRejectsUnstableWindowsAndWrongSourceBoundaries(t *testing.T) {
	for _, test := range []struct {
		name     string
		response string
		wantCode string
		readRaw  bool
	}{
		{"expunge invalidates the position window", "* 1 EXPUNGE\r\n", transport.CodeIMAPResponseMalformed, false},
		{"wrong partial origin", "* 1 FETCH (UID 8 BODY[]<1> {4}\r\nmail)\r\n", transport.CodeIMAPResponseMalformed, true},
		{"incorrect UID", "* 1 FETCH (UID 9 BODY[]<0> {4}\r\nmail)\r\n", transport.CodeIMAPMessageUIDMismatch, true},
		{"source beyond the requested cut", "* 1 FETCH (UID 8 BODY[]<0> {6}\r\nmailss)\r\n", transport.CodeIMAPRawSourceTooLarge, true},
		{"NIL is absent rather than an empty literal", "* 1 FETCH (UID 8 BODY[]<0> NIL)\r\n", transport.CodeIMAPMessageNotFound, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "EXAMINE" {
					_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
					return err
				}
				if verb != "FETCH" && verb != "UID" {
					return fmt.Errorf("unexpected test command %s %v", verb, args)
				}
				_, err := fmt.Fprintf(w, "%s%s OK fetched\r\n", test.response, tag)
				return err
			})
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				if !test.readRaw {
					_, err := mailbox.Inventory(t.Context(), 0, 0, 1, MirrorUIDsOnly)
					return err
				}
				source, err := mailbox.SourceReader(t.Context(), 8, 4)
				if err != nil {
					return err
				}
				data, err := io.ReadAll(source)
				if len(data) != 0 {
					t.Fatalf("unverified source escaped the chunk reader: %q", data)
				}
				return err
			})
			if transport.ErrorCode(err) != test.wantCode {
				t.Fatalf("error = %v, want code %s", err, test.wantCode)
			}
		})
	}
}

func mirrorProtocolServer(t testing.TB, capabilities string, connections int, handle func(*bufio.Writer, string, string, []string) error) (*Client, transport.ImapConfig) {
	t.Helper()
	cert := generateTestCert(t)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	client := New()
	client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for index := range connections {
			err := serveMirrorProtocol(listener, capabilities, handle)
			if index+1 < connections && (errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)) {
				continue
			}
			done <- err
			return
		}
	}()
	t.Cleanup(func() {
		if err := errors.Join(client.Close(), listener.Close()); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.EOF) {
				t.Error(err)
			}
		case <-time.After(2 * time.Second):
			t.Error("mirror TLS peer did not close")
		}
	})
	host, portText, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return client, transport.ImapConfig{Host: host, Port: port, Username: "fixture", Password: "fixture-password"}
}

func serveMirrorProtocol(listener net.Listener, capabilities string, handle func(*bufio.Writer, string, string, []string) error) (resultErr error) {
	connection, err := listener.Accept()
	if err != nil {
		return err
	}
	defer func() {
		// A peer that has already closed can reset the socket while TLS sends
		// close_notify. Only classify errors from this final close here.
		if err := connection.Close(); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	reader, writer := bufio.NewReader(connection), bufio.NewWriter(connection)
	if _, err := fmt.Fprintf(writer, "* OK [CAPABILITY %s] fixture\r\n", capabilities); err != nil {
		return err
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		tag, verb, args, err := splitCommand(strings.TrimRight(line, "\r\n"))
		if err != nil {
			return err
		}
		switch verb {
		case "CAPABILITY":
			_, err = fmt.Fprintf(writer, "* CAPABILITY %s\r\n%s OK capabilities\r\n", capabilities, tag)
		case "LOGIN":
			if !slices.Equal(args, []string{"fixture", "fixture-password"}) {
				return errors.New("unexpected authentication exchange")
			}
			_, err = fmt.Fprintf(writer, "%s OK authenticated\r\n", tag)
		case "LOGOUT":
			_, err := fmt.Fprintf(writer, "* BYE fixture closed\r\n%s OK logout completed\r\n", tag)
			return errors.Join(err, writer.Flush())
		default:
			err = handle(writer, tag, verb, args)
		}
		if err != nil {
			return err
		}
		if err := writer.Flush(); err != nil {
			return err
		}
	}
}

func TestMirrorIMAPSourceProtectsRetainedAndPendingLiterals(t *testing.T) {
	t.Run("unsolicited literal after accepted body does not overwrite payload", func(t *testing.T) {
		const want = "GOOD_PAYLOAD"
		// count = len(want)+1 = 13, so a 1-byte unsolicited literal fits within responseBudget.payloadLimit.
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 2 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<0> {%d}\r\n%s)\r\n* 2 FETCH (UID 9 BODY[]<0> {1}\r\nX)\r\n%s OK fetched\r\n", len(want), want, tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(t.Context(), 8, int64(len(want)))
			if err != nil {
				return err
			}
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != want {
				t.Fatalf("ReadAll() = %q, %v; want %q", got, err, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("unsolicited literal before accepted body is ignored cleanly", func(t *testing.T) {
		const want = "ACCEPTED_BODY_DATA"
		// count = len(want)+1 = 19, so a 1-byte unsolicited literal fits within responseBudget.payloadLimit.
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 2 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			_, err := fmt.Fprintf(w, "* 2 FETCH (UID 9 BODY[]<0> {1}\r\nU)\r\n* 1 FETCH (UID 8 BODY[]<0> {%d}\r\n%s)\r\n%s OK fetched\r\n", len(want), want, tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(t.Context(), 8, int64(len(want)))
			if err != nil {
				return err
			}
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != want {
				t.Fatalf("ReadAll() = %q, %v; want %q", got, err, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("duplicate body for same UID is rejected", func(t *testing.T) {
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<0> {2}\r\nma)\r\n* 1 FETCH (UID 8 BODY[]<0> {2}\r\nil)\r\n%s OK fetched\r\n", tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(t.Context(), 8, 4)
			if err != nil {
				return err
			}
			_, err = io.ReadAll(reader)
			return err
		})
		if transport.ErrorCode(err) != transport.CodeIMAPResponseMalformed {
			t.Fatalf("duplicate BODY error = %v, want %s", err, transport.CodeIMAPResponseMalformed)
		}
	})

	t.Run("changed UIDVALIDITY and tagged NO fail closed", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			response string
			wantCode string
		}{
			{"changed UIDVALIDITY", "* 1 FETCH (UID 8 BODY[]<0> {4}\r\nmail)\r\n* OK [UIDVALIDITY 999] changed\r\n%s OK fetched\r\n", "mailbox_uidvalidity_changed"},
			{"tagged NO", "* 1 FETCH (UID 8 BODY[]<0> {4}\r\nmail)\r\n%s NO backend error\r\n", transport.CodeIMAPFetchFailed},
		} {
			t.Run(tc.name, func(t *testing.T) {
				client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
					if verb == "EXAMINE" {
						_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
						return err
					}
					_, err := fmt.Fprintf(w, tc.response, tag)
					return err
				})
				err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
					reader, err := mailbox.SourceReader(t.Context(), 8, 4)
					if err != nil {
						return err
					}
					data, readErr := io.ReadAll(reader)
					if len(data) != 0 {
						t.Fatalf("unverified bytes escaped: %q", data)
					}
					return readErr
				})
				if transport.ErrorCode(err) != tc.wantCode {
					t.Fatalf("error = %v, want %s", err, tc.wantCode)
				}
			})
		}
	})

	t.Run("multi-block with small caller reads and zero-len read preserves exact bytes", func(t *testing.T) {
		totalSize := int(mirrorSourceChunkBytes) + 137
		original := make([]byte, totalSize)
		for i := range original {
			original[i] = byte((i*31 + 7) % 251)
		}
		wantSum := sha256.Sum256(original)
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			var offset, limit int
			if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil {
				return err
			}
			end := min(offset+limit, len(original))
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n%s)\r\n%s OK fetched\r\n", offset, end-offset, original[offset:end], tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(t.Context(), 8, int64(totalSize))
			if err != nil {
				return err
			}
			if n, err := reader.Read(nil); n != 0 || err != nil {
				t.Fatalf("Read(nil) = %d, %v; want 0, nil", n, err)
			}
			hash := sha256.New()
			// Read with small uneven caller buffer (4093 bytes) across the 8 MiB boundary.
			small := make([]byte, 4093)
			var total int
			for {
				n, readErr := reader.Read(small)
				if n > 0 {
					hash.Write(small[:n])
					total += n
				}
				if errors.Is(readErr, io.EOF) {
					break
				}
				if readErr != nil {
					return readErr
				}
			}
			if total != totalSize || !bytes.Equal(hash.Sum(nil), wantSum[:]) {
				t.Fatalf("small-buffer read mismatch: total=%d want=%d", total, totalSize)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("multiple literals on one logical line keep disjoint storage", func(t *testing.T) {
		const want = "BODY_LITERAL_OK"
		// Two literals on the same logical FETCH line: an unrelated ENVELOPE/other literal plus BODY[]<0>.
		// count = len(want)+1 = 16; use maxBytes via direct readFetchSourceWithBuffer to verify parser isolation.
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			// Send an unsolicited 1-byte literal on a separate line and a matching BODY literal, then verify exact reuse safety.
			// Plus test two literals on the same FETCH response line (FLAGS/other + BODY) within budget.
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 X-NOTE {1}\r\nZ BODY[]<0> {%d}\r\n%s)\r\n%s OK fetched\r\n", len(want), want, tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(t.Context(), 8, int64(len(want)))
			if err != nil {
				return err
			}
			got, err := io.ReadAll(reader)
			if err != nil || string(got) != want {
				t.Fatalf("multi-literal line ReadAll() = %q, %v; want %q", got, err, want)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("cancellation between chunks stops without exposing further chunks", func(t *testing.T) {
		totalSize := int(mirrorSourceChunkBytes) + 64
		original := bytes.Repeat([]byte{'c'}, totalSize)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
			if verb == "EXAMINE" {
				_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
				return err
			}
			var offset, limit int
			if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil {
				return err
			}
			end := min(offset+limit, len(original))
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n%s)\r\n%s OK fetched\r\n", offset, end-offset, original[offset:end], tag)
			return err
		})
		err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
			reader, err := mailbox.SourceReader(ctx, 8, int64(totalSize))
			if err != nil {
				return err
			}
			buf := make([]byte, 4096)
			n, err := reader.Read(buf)
			if err != nil || n == 0 {
				t.Fatalf("first read = %d, %v", n, err)
			}
			cancel()
			_, err = io.Copy(io.Discard, reader)
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled multi-chunk error = %v, want context.Canceled", err)
		}
	})
}

func benchmarkMirrorSourcePayload(size int) ([]byte, [sha256.Size]byte) {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte('a' + (i % 26))
	}
	return payload, sha256.Sum256(payload)
}

func BenchmarkMirrorSourceReader40MiB(b *testing.B) {
	const totalSize = 5 * int(mirrorSourceChunkBytes) // 40 MiB = 5 full 8 MiB blocks + 1-byte probe
	payload, wantSum := benchmarkMirrorSourcePayload(totalSize)
	client, config := mirrorProtocolServer(b, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb == "EXAMINE" {
			_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
			return err
		}
		var offset, limit int
		if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil {
			return err
		}
		if offset >= len(payload) {
			_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> \"\")\r\n%s OK fetched\r\n", offset, tag)
			return err
		}
		end := min(offset+limit, len(payload))
		if _, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n", offset, end-offset); err != nil {
			return err
		}
		if _, err := w.Write(payload[offset:end]); err != nil {
			return err
		}
		_, err := fmt.Fprintf(w, ")\r\n%s OK fetched\r\n", tag)
		return err
	})
	err := client.WithMirrorMailbox(b.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		b.ReportAllocs()
		b.SetBytes(int64(totalSize))
		b.ResetTimer()
		copyBuf := make([]byte, 32*1024)
		for range b.N {
			reader, err := mailbox.SourceReader(b.Context(), 8, int64(totalSize))
			if err != nil {
				return err
			}
			hash := sha256.New()
			n, err := io.CopyBuffer(hash, reader, copyBuf)
			if err != nil || n != int64(totalSize) || !bytes.Equal(hash.Sum(nil), wantSum[:]) {
				return fmt.Errorf("40MiB stream mismatch: n=%d err=%v", n, err)
			}
		}
		b.StopTimer()
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
}

func BenchmarkMirrorSourceReaderSmall(b *testing.B) {
	const totalSize = 64
	payload, wantSum := benchmarkMirrorSourcePayload(totalSize)
	client, config := mirrorProtocolServer(b, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb == "EXAMINE" {
			_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
			return err
		}
		var offset, limit int
		if _, err := fmt.Sscanf(args[2], "(BODY.PEEK[]<%d.%d>)", &offset, &limit); err != nil {
			return err
		}
		end := min(offset+limit, len(payload))
		_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n%s)\r\n%s OK fetched\r\n", offset, end-offset, payload[offset:end], tag)
		return err
	})
	err := client.WithMirrorMailbox(b.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
		b.ReportAllocs()
		b.SetBytes(int64(totalSize))
		b.ResetTimer()
		copyBuf := make([]byte, 1024)
		for range b.N {
			reader, err := mailbox.SourceReader(b.Context(), 8, int64(totalSize))
			if err != nil {
				return err
			}
			hash := sha256.New()
			n, err := io.CopyBuffer(hash, reader, copyBuf)
			if err != nil || n != int64(totalSize) || !bytes.Equal(hash.Sum(nil), wantSum[:]) {
				return fmt.Errorf("small stream mismatch: n=%d err=%v", n, err)
			}
		}
		b.StopTimer()
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
}

func BenchmarkFetchMessageUnaffected(b *testing.B) {
	const totalSize = 128 << 10
	payload, wantSum := benchmarkMirrorSourcePayload(totalSize)
	client, config := mirrorProtocolServer(b, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
		if verb == "SELECT" {
			_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK selected\r\n", tag)
			return err
		}
		if _, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[] {%d}\r\n", len(payload)); err != nil {
			return err
		}
		if _, err := w.Write(payload); err != nil {
			return err
		}
		_, err := fmt.Fprintf(w, ")\r\n%s OK fetched\r\n", tag)
		return err
	})
	b.ReportAllocs()
	b.SetBytes(int64(totalSize))
	b.ResetTimer()
	for range b.N {
		got, err := client.FetchMessage(b.Context(), config, "INBOX", 8, 303, 1<<20)
		if err != nil || sha256.Sum256(got) != wantSum {
			b.Fatalf("FetchMessage mismatch: len=%d err=%v", len(got), err)
		}
	}
	b.StopTimer()
}
