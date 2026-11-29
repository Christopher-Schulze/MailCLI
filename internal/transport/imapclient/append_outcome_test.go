package imapclient

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

func TestAppendToSentContinuationResponses(t *testing.T) {
	const messageID = "<continuation@example.com>"
	message := []byte("Message-ID: " + messageID + "\r\n\r\nmessage\r\n")
	lineBoundary := make([]string, 100)
	for index := range lineBoundary {
		lineBoundary[index] = "* 3 EXISTS"
	}
	// The byte budget includes CRLF and the final continuation line.
	byteBoundary := "* OK " + strings.Repeat("x", (64<<10)-len("* OK \r\n+ go ahead\r\n"))
	tests := []struct {
		name      string
		lines     []string
		rejection string
		wantCode  string
		wantText  string
		limitName string
		limit     int64
	}{
		{name: "EXISTS", lines: []string{"* 3 EXISTS"}},
		{name: "ALERT", lines: []string{"* OK [ALERT] maintenance"}},
		{name: "line boundary", lines: lineBoundary},
		{name: "byte boundary", lines: []string{byteBoundary}},
		{name: "NO", lines: []string{"* 3 EXISTS"}, rejection: "NO [OVERQUOTA] quota exceeded", wantCode: transport.CodeIMAPQuotaExceeded, wantText: "[OVERQUOTA] quota exceeded"},
		{name: "BAD", rejection: "BAD invalid literal", wantCode: transport.CodeIMAPCommandRejected, wantText: "invalid literal"},
		{name: "line flood", lines: append(append([]string(nil), lineBoundary...), "* 3 EXISTS"), wantCode: transport.CodeIMAPResourceLimitExceeded, limitName: "APPEND continuation untagged responses", limit: maxAppendContinuationLines},
		{name: "byte flood", lines: []string{byteBoundary + "x"}, wantCode: transport.CodeIMAPResourceLimitExceeded, limitName: "APPEND continuation response bytes", limit: maxAppendContinuationBytes},
		{name: "oversized line", lines: []string{"* OK " + strings.Repeat("x", maxIMAPResponseLineBytes)}, wantCode: transport.CodeIMAPResourceLimitExceeded, limitName: "APPEND continuation response bytes", limit: maxAppendContinuationBytes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := newFakeServer(t, fakeServerConfig{
				authOK: true, sentMboxes: []string{"Sent"}, appendOK: true,
				appendContinuationLines: test.lines, appendContinuationReject: test.rejection,
			})
			client, cfg := newFakeClient(t, srv)
			t.Cleanup(func() { _ = client.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			source := &appendContinuationReader{reader: bytes.NewReader(message)}
			evidence, err := client.AppendToSentReader(ctx, cfg, source, int64(len(message)), messageID)
			if code := transport.ErrorCode(err); code != test.wantCode {
				t.Fatalf("APPEND error = %v, want code %q", err, test.wantCode)
			}
			if test.wantText != "" {
				rejection, ok := transport.TaggedIMAPRejection(err)
				if !ok || rejection.Text != test.wantText {
					t.Fatalf("APPEND rejection evidence = %+v, present=%t, want server text %q", rejection, ok, test.wantText)
				}
			}
			if test.limitName != "" {
				var overflow *transport.TransportError
				if !errors.As(err, &overflow) || overflow.Limit == nil || overflow.Limit.Name != test.limitName ||
					overflow.Limit.Value != test.limit || overflow.ObservedAtLeast != test.limit+1 {
					t.Fatalf("APPEND limit evidence = %+v, want %s bound %d", overflow, test.limitName, test.limit)
				}
				guidance := mail.GuidanceForError("drafts.reconcile", err)
				if guidance.EffectCertainty != mail.EffectNone || guidance.Retryability != mail.RetryTerminal ||
					guidance.ReplayAllowed || guidance.Recovery.Action != mail.RecoveryInspect {
					t.Fatalf("pre-dispatch APPEND guidance = %+v", guidance)
				}
			}
			called, _, _, data := srv.AppendRecord()
			if test.wantCode != "" {
				if source.reads != 0 || called || evidence != (transport.AppendEvidence{}) {
					t.Fatalf("pre-continuation failure read source %d times, committed=%v, evidence=%+v", source.reads, called, evidence)
				}
				return
			}
			if !called || !bytes.Equal(data, message) || !evidence.Appended || evidence.MatchCount != 1 {
				t.Fatalf("APPEND committed=%v data=%q evidence=%+v", called, data, evidence)
			}
		})
	}
}

func TestDoAppendSurfacesFinalTaggedRejection(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	sess := &session{
		conn: clientConn,
		br:   bufio.NewReader(clientConn),
		bw:   bufio.NewWriter(clientConn),
	}
	peerDone := make(chan error, 1)
	go func() {
		var peerErr error
		defer func() { peerDone <- errors.Join(peerErr, serverConn.Close()) }()
		reader := bufio.NewReader(serverConn)
		command, err := reader.ReadString('\n')
		if err != nil {
			peerErr = err
			return
		}
		if !strings.Contains(command, " APPEND ") {
			peerErr = errors.New("fake IMAP peer expected APPEND")
			return
		}
		if _, err := io.WriteString(serverConn, "+ continue\r\n"); err != nil {
			peerErr = err
			return
		}
		literal := make([]byte, 3)
		if _, err := io.ReadFull(reader, literal); err != nil {
			peerErr = err
			return
		}
		if string(literal) != "x\r\n" {
			peerErr = errors.New("fake IMAP peer received an unexpected APPEND literal")
			return
		}
		_, peerErr = io.WriteString(serverConn, "A001 NO [OVERQUOTA] quota reached\r\n")
	}()
	defer func() { _ = clientConn.Close() }()

	_, err := (&Client{}).doAppend(context.Background(), sess, "A001", "Sent", strings.NewReader("x"), 1)
	if err == nil || transport.ErrorCode(err) != transport.CodeIMAPQuotaExceeded {
		t.Fatalf("final APPEND rejection = %v, want %s", err, transport.CodeIMAPQuotaExceeded)
	}
	rejection, ok := transport.TaggedIMAPRejection(err)
	if !ok || rejection.Command != "APPEND" || rejection.Status != "NO" ||
		rejection.ResponseCode == nil || *rejection.ResponseCode != "OVERQUOTA" ||
		rejection.Text != "[OVERQUOTA] quota reached" {
		t.Fatalf("final APPEND rejection evidence = %+v, present=%t", rejection, ok)
	}
	if sess.dirty {
		t.Fatal("definitive final APPEND rejection dirtied the session")
	}
	if err := <-peerDone; err != nil {
		t.Fatalf("fake IMAP peer: %v", err)
	}
}

type appendContinuationReader struct {
	reader *bytes.Reader
	reads  int
}

func (r *appendContinuationReader) Read(buffer []byte) (int, error) {
	r.reads++
	return r.reader.Read(buffer)
}

func TestDoAppendDistinguishesPreTerminatorFailures(t *testing.T) {
	partial := bytes.Repeat([]byte{'x'}, 5000)
	oversized := bytes.Repeat([]byte{'y'}, 4096)
	literal := []byte("literal")

	tests := []struct {
		name             string
		reader           io.Reader
		size             int64
		failDeadlineCall int
		failWriteCall    int
		failWriteAfter   int
		peerReadBytes    int
		wantPeerBytes    []byte
		wantPeerPrefix   []byte
		wantCode         string
	}{
		{
			name:             "transfer deadline before literal",
			reader:           bytes.NewReader(literal),
			size:             int64(len(literal)),
			failDeadlineCall: 2,
			peerReadBytes:    -1,
			wantCode:         transport.CodeIMAPAppendIncomplete,
		},
		{
			name:           "source read after partial literal",
			reader:         &appendFailureReader{data: partial, err: errors.New("injected source read")},
			size:           int64(len(partial) + 1000),
			peerReadBytes:  -1,
			wantPeerPrefix: partial,
			wantCode:       transport.CodeIMAPAppendIncomplete,
		},
		{
			name:           "short source",
			reader:         bytes.NewReader(partial),
			size:           int64(len(partial) + 1000),
			peerReadBytes:  -1,
			wantPeerPrefix: partial,
			wantCode:       transport.CodeIMAPAppendIncomplete,
		},
		{
			name:           "literal flush after partial write",
			reader:         bytes.NewReader(literal),
			size:           int64(len(literal)),
			failWriteCall:  2,
			failWriteAfter: 3,
			peerReadBytes:  -1,
			wantPeerBytes:  literal[:3],
			wantCode:       transport.CodeIMAPAppendIncomplete,
		},
		{
			name:          "oversized source cannot supply the terminator",
			reader:        bytes.NewReader(append(append([]byte(nil), oversized...), '\r', '\n')),
			size:          int64(len(oversized)),
			peerReadBytes: -1,
			wantPeerBytes: oversized,
			wantCode:      transport.CodeIMAPAppendIncomplete,
		},
		{
			name:           "partial terminator write",
			reader:         bytes.NewReader(literal),
			size:           int64(len(literal)),
			failWriteCall:  3,
			failWriteAfter: 1,
			peerReadBytes:  -1,
			wantPeerBytes:  append(append([]byte(nil), literal...), '\r'),
			wantCode:       transport.CodeIMAPAppendOutcomeUnknown,
		},
		{
			name:          "final reply lost after complete terminator",
			reader:        bytes.NewReader(literal),
			size:          int64(len(literal)),
			peerReadBytes: len(literal) + 2,
			wantPeerBytes: append(append([]byte(nil), literal...), '\r', '\n'),
			wantCode:      transport.CodeIMAPAppendOutcomeUnknown,
		},
		{
			name:             "final reply deadline after complete terminator",
			reader:           bytes.NewReader(literal),
			size:             int64(len(literal)),
			failDeadlineCall: 3,
			peerReadBytes:    len(literal) + 2,
			wantPeerBytes:    append(append([]byte(nil), literal...), '\r', '\n'),
			wantCode:         transport.CodeIMAPAppendOutcomeUnknown,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			clientWire := &appendOutcomeConn{
				Conn:             clientConn,
				failDeadlineCall: test.failDeadlineCall,
				failWriteCall:    test.failWriteCall,
				failWriteAfter:   test.failWriteAfter,
			}
			sess := &session{
				conn: clientWire,
				br:   bufio.NewReader(clientWire),
				bw:   bufio.NewWriter(clientWire),
				nextTag: func() string {
					return "A001"
				},
			}
			peerResult := startAppendOutcomePeer(serverConn, test.peerReadBytes)
			_, gotErr := (&Client{}).doAppend(context.Background(), sess, "A001", "Sent", test.reader, test.size)
			_ = clientWire.Close()
			peer := <-peerResult
			if peer.err != nil {
				t.Fatalf("fake IMAP peer read error = %v", peer.err)
			}
			if test.wantPeerPrefix != nil {
				if len(peer.data) == 0 || len(peer.data) > len(test.wantPeerPrefix) || !bytes.Equal(peer.data, test.wantPeerPrefix[:len(peer.data)]) {
					t.Fatalf("fake IMAP peer received bytes that are not a source prefix: %x", peer.data)
				}
			} else if !bytes.Equal(peer.data, test.wantPeerBytes) {
				t.Fatalf("fake IMAP peer received %d bytes, want %d", len(peer.data), len(test.wantPeerBytes))
			}
			if gotErr == nil || transport.ErrorCode(gotErr) != test.wantCode {
				t.Fatalf("doAppend() error = %v, want code %q", gotErr, test.wantCode)
			}
			if test.wantCode == transport.CodeIMAPAppendIncomplete {
				var incomplete *transport.TransportError
				if !errors.As(gotErr, &incomplete) || incomplete.Message != "IMAP APPEND literal failed before its terminating CRLF was attempted" {
					t.Fatalf("APPEND incomplete diagnostic exceeds its dispatch evidence: %v", gotErr)
				}
			}
			if !sess.dirty {
				t.Fatal("APPEND failure left the interrupted session clean")
			}
		})
	}
}

type appendOutcomeConn struct {
	net.Conn
	deadlineCalls    int
	failDeadlineCall int
	writeCalls       int
	failWriteCall    int
	failWriteAfter   int
}

func (c *appendOutcomeConn) SetDeadline(deadline time.Time) error {
	c.deadlineCalls++
	if c.failDeadlineCall != 0 && c.deadlineCalls == c.failDeadlineCall {
		return errors.New("injected IMAP deadline failure")
	}
	return c.Conn.SetDeadline(deadline)
}

func (c *appendOutcomeConn) Write(data []byte) (int, error) {
	c.writeCalls++
	if c.failWriteCall != 0 && c.writeCalls == c.failWriteCall {
		written, err := c.Conn.Write(data[:c.failWriteAfter])
		if err != nil {
			return written, err
		}
		return written, errors.New("injected IMAP write failure")
	}
	return c.Conn.Write(data)
}

type appendFailureReader struct {
	data []byte
	err  error
}

func (r *appendFailureReader) Read(buffer []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	written := copy(buffer, r.data)
	r.data = r.data[written:]
	return written, nil
}

type appendPeerResult struct {
	data []byte
	err  error
}

func startAppendOutcomePeer(conn net.Conn, readBytes int) <-chan appendPeerResult {
	result := make(chan appendPeerResult, 1)
	go func() {
		peer := appendPeerResult{}
		defer func() {
			peer.err = errors.Join(peer.err, conn.Close())
			result <- peer
		}()
		reader := bufio.NewReader(conn)
		command, err := reader.ReadString('\n')
		if err != nil {
			peer.err = err
			return
		}
		fields := strings.Fields(command)
		if len(fields) < 3 || fields[1] != "APPEND" {
			peer.err = errors.New("fake IMAP peer expected APPEND")
			return
		}
		if _, err := io.WriteString(conn, "+ continue\r\n"); err != nil {
			peer.err = err
			return
		}
		if readBytes < 0 {
			peer.data, peer.err = io.ReadAll(reader)
		} else {
			peer.data = make([]byte, readBytes)
			_, peer.err = io.ReadFull(reader, peer.data)
		}
	}()
	return result
}
