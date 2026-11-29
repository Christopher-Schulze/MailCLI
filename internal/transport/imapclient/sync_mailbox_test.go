package imapclient

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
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
		last != [2]int{int(mirrorSourceChunkBytes), len(header) + 1} {
		t.Fatalf("source boundaries %v and %v", first, last)
	}
}

func TestMirrorIMAPSourceUsesVerifiedEmptyAndExactChunkBoundaries(t *testing.T) {
	for _, test := range []struct {
		name     string
		size     int
		requests [][2]int
	}{
		{"empty literal", 0, [][2]int{{0, 1}}},
		{"ordinary source", 32, [][2]int{{0, 33}}},
		{"exact chunk followed by empty quoted string", int(mirrorSourceChunkBytes), [][2]int{{0, int(mirrorSourceChunkBytes)}, {int(mirrorSourceChunkBytes), 1}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := bytes.Repeat([]byte{'m'}, test.size)
			wantDigest := sha256.Sum256(original)
			requests := make(chan [2]int, 3)
			client, config := mirrorProtocolServer(t, "IMAP4rev1", 1, func(w *bufio.Writer, tag, verb string, args []string) error {
				if verb == "EXAMINE" {
					_, err := fmt.Fprintf(w, "* 1 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 11]\r\n%s OK [READ-ONLY] selected\r\n", tag)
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
					_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> \"\")\r\n%s OK source complete {17}\r\n", offset, tag)
					return err
				}
				end := min(offset+limit, len(original))
				_, err := fmt.Fprintf(w, "* 1 FETCH (UID 8 BODY[]<%d> {%d}\r\n%s)\r\n%s OK source complete {17}\r\n", offset, end-offset, original[offset:end], tag)
				return err
			})
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				reader, err := mailbox.SourceReader(t.Context(), 8, int64(test.size))
				if err != nil {
					return err
				}
				digest := sha256.New()
				copied, err := io.Copy(digest, reader)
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
		})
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
		{"source beyond declared end", "* 1 FETCH (UID 8 BODY[]<0> {5}\r\nmails)\r\n", transport.CodeIMAPResponseMalformed, true},
		{"truncated declared source", "* 1 FETCH (UID 8 BODY[]<0> {2}\r\nma)\r\n", transport.CodeIMAPResponseMalformed, true},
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

func mirrorProtocolServer(t *testing.T, capabilities string, connections int, handle func(*bufio.Writer, string, string, []string) error) (*Client, transport.ImapConfig) {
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
