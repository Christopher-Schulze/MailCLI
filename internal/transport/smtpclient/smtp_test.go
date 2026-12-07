package smtpclient

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"mailcli/internal/transport"
)

const testMessage = "From: a@b.c\r\nTo: d@e.f\r\nMessage-ID: <m1@a.b>\r\nSubject: t\r\n\r\nline1\r\n.hidden\r\n\r\n"

func TestSubmitToAClosedPortReportsConnectFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := transport.SubmitConfig{Host: "127.0.0.1", Port: port, Username: "user", Password: "s3cret-app-pw"}
	_, err = New().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if transport.ErrorCode(err) != transport.CodeSMTPConnectFailed || transport.IsSubmissionOutcomeUnknown(err) {
		t.Fatalf("Submit to a closed port = %v, want %s", err, transport.CodeSMTPConnectFailed)
	}
	if _, ok := errors.AsType[*net.OpError](err); !ok {
		t.Fatalf("connect failure lost its cause: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New().Submit(canceled, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage)); transport.ErrorCode(err) != transport.CodeSMTPTimeout {
		t.Fatalf("Submit with a canceled caller = %v, want %s", err, transport.CodeSMTPTimeout)
	}
}

func TestSubmitFinalRejectionBoundsServerText(t *testing.T) {
	// Five 2 KiB lines keep each line inside the reader buffer while the reply
	// carries 10 KiB of text.
	line := strings.Repeat("zu groß\x07\tÜber ✓ ", 200)[:2<<10]
	reply := strings.Repeat("554-"+line+"\r\n", 4) + "554 " + line
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.finalReply = reply })
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	_, err := srv.client().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	failure, ok := errors.AsType[*transport.TransportError](err)
	if !ok || failure.Code != transport.CodeSMTPRejected {
		t.Fatalf("error = %v, want %s", err, transport.CodeSMTPRejected)
	}
	serverText, found := strings.CutPrefix(failure.Message, "final reply rejected: 554 ")
	serverText, _, cut := strings.Cut(serverText, "; permanent final rejection")
	if !found || !cut {
		t.Fatalf("message %q lost its code or guidance", failure.Message)
	}
	if len(serverText) > transport.MaxServerTextBytes || !utf8.ValidString(serverText) || strings.ContainsFunc(serverText, unicode.IsControl) {
		t.Fatalf("server text is %d bytes, valid UTF-8 %t", len(serverText), utf8.ValidString(serverText))
	}
	if len(err.Error()) > len(failure.Message)+64 {
		t.Fatalf("the error repeats unbounded server text: %d bytes", len(err.Error()))
	}
}

func TestSubmitSuccess(t *testing.T) {
	srv := newFakeSMTPServer(t)
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

	ev, err := srv.client().Submit(context.Background(), cfg, "a@b.c",
		[]string{"d@e.f", "d@e.f", "g@h.i"}, []byte(testMessage))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if !strings.HasPrefix(ev.ServerResponse, "250") {
		t.Errorf("ServerResponse = %q, want 250 prefix", ev.ServerResponse)
	}
	if ev.MessageID != "<m1@a.b>" {
		t.Errorf("MessageID = %q, want <m1@a.b>", ev.MessageID)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.mailFrom != "a@b.c" {
		t.Errorf("mailFrom = %q, want a@b.c", srv.mailFrom)
	}
	if want := []string{"d@e.f", "g@h.i"}; !reflect.DeepEqual(srv.rcpts, want) {
		t.Errorf("rcpts = %v, want %v (deduplicated, order-stable)", srv.rcpts, want)
	}
	if !bytes.Equal(srv.data, []byte(testMessage)) {
		t.Errorf("payload = %q, want %q", srv.data, testMessage)
	}
	if srv.authCalls != 1 {
		t.Errorf("authCalls = %d, want 1", srv.authCalls)
	}
	// Both greetings, before and after STARTTLS, name the address literal.
	if want := []string{"[127.0.0.1]", "[127.0.0.1]"}; !reflect.DeepEqual(srv.ehloArguments, want) {
		t.Errorf("EHLO arguments = %q, want %q", srv.ehloArguments, want)
	}
}

func TestSubmitReaderSuccess(t *testing.T) {
	srv := newFakeSMTPServer(t)
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	reader := strings.NewReader(testMessage)
	ev, err := srv.client().SubmitReader(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, "<streamed@a.b>", reader, int64(len(testMessage)))
	if err != nil {
		t.Fatalf("SubmitReader: %v", err)
	}
	if ev.MessageID != "<streamed@a.b>" || !strings.HasPrefix(ev.ServerResponse, "250") {
		t.Fatalf("evidence = %+v", ev)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if string(srv.data) != testMessage {
		t.Fatalf("payload = %q, want %q", srv.data, testMessage)
	}
}

func TestSubmitFinalReplyRejectsTransientAndPermanent(t *testing.T) {
	cases := []struct {
		name       string
		reply      string
		wantStatus string
		guidance   string
	}{
		{name: "transient", reply: "451 4.3.0 Greylisted", wantStatus: "4.3.0 Greylisted", guidance: "transient final rejection"},
		{name: "permanent", reply: "550 5.7.1 Policy rejection", wantStatus: "5.7.1 Policy rejection", guidance: "permanent final rejection"},
		{name: "multiline transient", reply: "451-4.3.0 Greylisted\r\n451 4.3.0 Try later", wantStatus: "4.3.0 Greylisted 4.3.0 Try later", guidance: "transient final rejection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.finalReply = tc.reply })
			cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

			_, err := srv.client().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
			if err == nil {
				t.Fatal("Submit: want explicit rejection, got nil")
			}
			if got := transport.ErrorCode(err); got != transport.CodeSMTPRejected {
				t.Fatalf("error code = %q, want %q: %v", got, transport.CodeSMTPRejected, err)
			}
			if _, ok := errors.AsType[*transport.SubmissionError](err); ok {
				t.Fatalf("error = %v, complete negative reply must not be submission-unknown", err)
			}
			var responseErr *textproto.Error
			if !errors.As(err, &responseErr) || responseErr.Code < 400 || responseErr.Code >= 600 {
				t.Fatalf("error = %v, want preserved negative textproto response", err)
			}
			if !strings.Contains(err.Error(), tc.wantStatus) || !strings.Contains(err.Error(), tc.guidance) {
				t.Fatalf("error = %q, want status %q and guidance %q", err, tc.wantStatus, tc.guidance)
			}
		})
	}
}

func TestSubmitFinalReplyAcceptsCRLFMultilineResponse(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
		s.finalReply = "250-first accepted line\r\n250 2.0.0 queued"
	})
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

	ev, err := srv.client().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got, want := ev.ServerResponse, "250 first accepted line\n2.0.0 queued"; got != want {
		t.Fatalf("ServerResponse = %q, want %q", got, want)
	}
}

func TestSubmitFinalReplyAcceptsBareReplyCode(t *testing.T) {
	cases := []struct {
		name, reply, response string
		code                  int
		guidance              string
	}{
		{name: "bare accepted", reply: "250", response: "250"},
		{name: "multiline ending bare", reply: "250-first accepted line\r\n250", response: "250 first accepted line\n"},
		{name: "bare permanent", reply: "550", code: 550, guidance: "permanent final rejection"},
		{name: "bare transient", reply: "451", code: 451, guidance: "transient final rejection"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.finalReply = tc.reply })
			cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

			ev, err := srv.client().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
			if tc.code == 0 {
				if err != nil || ev.ServerResponse != tc.response {
					t.Fatalf("Submit = %q, %v; want %q", ev.ServerResponse, err, tc.response)
				}
				return
			}
			if got := transport.ErrorCode(err); got != transport.CodeSMTPRejected {
				t.Fatalf("error code = %q, want %q: %v", got, transport.CodeSMTPRejected, err)
			}
			var responseErr *textproto.Error
			if !errors.As(err, &responseErr) || responseErr.Code != tc.code || !strings.Contains(err.Error(), tc.guidance) {
				t.Fatalf("error = %v, want code %d with %q", err, tc.code, tc.guidance)
			}
			rejection, ok := errors.AsType[*transport.SMTPReplyError](err)
			if !ok || rejection.ReplyCode != tc.code || !rejection.Final || rejection.TransientFinal() != (tc.code < 500) {
				t.Fatalf("typed final rejection = %+v, present=%t, want reply %d", rejection, ok, tc.code)
			}
		})
	}
}

func TestSubmitFinalReplyUncertaintyRetainsUnknownOutcome(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeSMTPServer)
	}{
		{name: "dropped", setup: func(s *fakeSMTPServer) { s.dropFinalReply = true }},
		{name: "malformed", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("not-an-smtp-response\r\n") }},
		{name: "two digit code", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("25\r\n") }},
		{name: "four digit code", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("2500\r\n") }},
		{name: "non-digit code", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("25a\r\n") }},
		{name: "out of range bare code", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("650\r\n") }},
		{name: "truncated", setup: func(s *fakeSMTPServer) { s.finalReplyBytes = []byte("451 4.3.0 temporary") }},
		{name: "mismatched multiline", setup: func(s *fakeSMTPServer) {
			s.finalReply = "451-4.3.0 temporary\r\n550 5.7.1 policy\r\n451 4.3.0 try later"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTPServer(t, tc.setup)
			cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

			_, err := srv.client().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
			if err == nil {
				t.Fatal("Submit: want unknown outcome, got nil")
			}
			if got := transport.ErrorCode(err); got != transport.CodeSMTPSubmissionUnknown {
				t.Fatalf("error code = %q, want %q: %v", got, transport.CodeSMTPSubmissionUnknown, err)
			}
			if _, ok := errors.AsType[*transport.SubmissionError](err); !ok {
				t.Fatalf("error = %v, want SubmissionError", err)
			}
			if strings.Contains(err.Error(), "transient final rejection") || strings.Contains(err.Error(), "permanent final rejection") {
				t.Fatalf("error = %v, uncertain reply must not carry rejection guidance", err)
			}
		})
	}
}

func TestSubmitReaderRejectsNegativeSize(t *testing.T) {
	_, err := New().SubmitReader(context.Background(), transport.SubmitConfig{}, "a@b.c", []string{"d@e.f"}, "", strings.NewReader(testMessage), -1)
	if transport.ErrorCode(err) != transport.CodeSMTPRejected {
		t.Fatalf("error = %v, want smtp_rejected", err)
	}
}

func TestSubmitErrors(t *testing.T) {
	cfg := func(srv *fakeSMTPServer) transport.SubmitConfig {
		return transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	}

	cases := []struct {
		name        string
		setup       func(*fakeSMTPServer)
		wantCode    string
		wantContain string
	}{
		{
			name:     "auth failure",
			setup:    func(s *fakeSMTPServer) { s.authFail = true },
			wantCode: transport.CodeSMTPAuthFailed,
		},
		{
			name:        "rcpt rejection",
			setup:       func(s *fakeSMTPServer) { s.rejectRcpt = "bad@x.y" },
			wantCode:    transport.CodeSMTPRejected,
			wantContain: "User unknown",
		},
		{
			name:     "no STARTTLS advertised",
			setup:    func(s *fakeSMTPServer) { s.noStartTLS = true },
			wantCode: transport.CodeSMTPTLSFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newFakeSMTPServer(t, tc.setup)

			_, err := srv.client().Submit(context.Background(), cfg(srv), "a@b.c",
				[]string{"d@e.f", "bad@x.y"}, []byte(testMessage))
			if err == nil {
				t.Fatal("Submit: want error, got nil")
			}
			if got := transport.ErrorCode(err); got != tc.wantCode {
				t.Errorf("code = %q, want %q (err: %v)", got, tc.wantCode, err)
			}
			if tc.wantContain != "" && !strings.Contains(err.Error(), tc.wantContain) {
				t.Errorf("error %q does not contain %q", err, tc.wantContain)
			}
			if strings.Contains(err.Error(), "s3cret-app-pw") {
				t.Errorf("error %q leaks the password", err)
			}
		})
	}
}

func TestSubmitDefaultTLSRejectsSelfSigned(t *testing.T) {
	srv := newFakeSMTPServer(t)
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}

	// Production path: no injected TLS config, default verification must fail
	// against the fake's self-signed certificate.
	_, err := New().Submit(context.Background(), cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want TLS failure, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTLSFailed {
		t.Errorf("code = %q, want %q (err: %v)", got, transport.CodeSMTPTLSFailed, err)
	}
}

func TestSubmitContextCanceledBeforeStart(t *testing.T) {
	srv := newFakeSMTPServer(t)
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want error, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTimeout {
		t.Errorf("code = %q, want %q (err: %v)", got, transport.CodeSMTPTimeout, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Submit took %v after pre-canceled ctx", elapsed)
	}
}

func TestSubmitContextDeadlineDuringGreeting(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.stallGreeting = true })
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want error, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTimeout {
		t.Errorf("code = %q, want %q (err: %v)", got, transport.CodeSMTPTimeout, err)
	}
	// Must abort well under the 10s dial / 30s command budgets.
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Submit took %v, want abort within ~150ms", elapsed)
	}
}

func TestSubmitContextDeadlineBeforeStartTLSHandshake(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) {
		s.startTLSDelay = 300 * time.Millisecond
	})
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want STARTTLS timeout, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTimeout {
		t.Fatalf("error code = %q, want %s: %v", got, transport.CodeSMTPTimeout, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Submit took %v, want abort within ~100ms", elapsed)
	}
}

func TestSubmitContextDeadlineDuringStartTLSHandshake(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.stallStartTLS = true })
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want STARTTLS handshake timeout, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTimeout {
		t.Fatalf("error code = %q, want %s: %v", got, transport.CodeSMTPTimeout, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Submit took %v, want abort within ~150ms", elapsed)
	}
}

func TestSubmitCancellationDuringStartTLSHandshake(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.stallStartTLS = true })
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	if err == nil {
		t.Fatal("Submit: want STARTTLS cancellation, got nil")
	}
	if got := transport.ErrorCode(err); got != transport.CodeSMTPTimeout {
		t.Fatalf("error code = %q, want %s: %v", got, transport.CodeSMTPTimeout, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Submit took %v, want abort within ~50ms", elapsed)
	}
}

func TestSubmitNoDoubleCloseOnCancel(t *testing.T) {
	srv := newFakeSMTPServer(t)
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	// Cancel before the call; the sync.Once close guard must prevent
	// a double-close panic when both the context goroutine and the
	// deferred cleanup run.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	// A second call on a fresh cancelled context must also work without panic.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, _ = srv.client().Submit(ctx2, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
}

func TestTransferBudgetForSize(t *testing.T) {
	if got := transferBudgetForSize(0); got != commandBudget {
		t.Fatalf("empty payload budget = %v, want command budget %v", got, commandBudget)
	}
	if got := transferBudgetForSize(512 << 20); got != commandBudget+512*time.Second {
		t.Fatalf("512 MiB budget = %v, want %v", got, commandBudget+512*time.Second)
	}
	if got := transferBudgetForSize(100 << 30); got != transferCap {
		t.Fatalf("100 GiB budget = %v, want capped %v", got, transferCap)
	}
}

func bigTestMessageLines(n int) []byte {
	var b strings.Builder
	b.WriteString("From: a@b.c\r\nTo: d@e.f\r\nMessage-ID: <big@a.b>\r\nSubject: big\r\n\r\n")
	line := "payload " + strings.Repeat("x", 990) + "\r\n"
	for range n {
		b.WriteString(line)
	}
	return []byte(b.String())
}

type deadlineSetting struct {
	setAt    time.Time
	deadline time.Time
}

// deadlineRecorder observes when each deadline is set on the SMTP connection.
type deadlineRecorder struct {
	net.Conn
	mu        sync.Mutex
	deadlines []deadlineSetting
}

func (d *deadlineRecorder) SetDeadline(t time.Time) error {
	d.mu.Lock()
	d.deadlines = append(d.deadlines, deadlineSetting{setAt: time.Now(), deadline: t})
	d.mu.Unlock()
	return d.Conn.SetDeadline(t)
}

// A 10 MB payload earns a ~40 s transfer budget against the flat 30 s
// command budget. The recorder proves the payload phase ran under the
// transfer deadline and the final reply under a restored command budget,
// relative to each phase rather than to the entire DATA call. (Loopback
// kernel buffers make timing-based proofs vacuous: macOS autotune absorbs
// megabytes, so a throttled server only delays the final reply, never
// the client write.)
func TestSendDataSetsTransferDeadline(t *testing.T) {
	srv := newFakeSMTPServer(t)
	raw, err := net.Dial("tcp", net.JoinHostPort(srv.host(), strconv.Itoa(srv.port())))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	rec := &deadlineRecorder{Conn: raw}
	client, err := smtp.NewClient(rec, srv.host())
	if err != nil {
		t.Fatalf("smtp client: %v", err)
	}
	ctx := context.Background()
	tlsCfg := srv.clientTLSConfig()
	if err := bumpDeadline(rec, ctx); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	if err := client.Hello("localhost"); err != nil {
		t.Fatalf("EHLO: %v", err)
	}
	if err := client.StartTLS(tlsCfg); err != nil {
		t.Fatalf("STARTTLS: %v", err)
	}
	if err := client.Auth(smtp.PlainAuth("", "user", "s3cret-app-pw", srv.host())); err != nil {
		t.Fatalf("AUTH: %v", err)
	}
	if err := client.Mail("a@b.c"); err != nil {
		t.Fatalf("MAIL: %v", err)
	}
	if err := client.Rcpt("d@e.f"); err != nil {
		t.Fatalf("RCPT: %v", err)
	}
	msg := bigTestMessageLines(10 << 10)
	wantTransfer := transferBudgetForSize(int64(len(msg)))
	if wantTransfer <= commandBudget+5*time.Second {
		t.Fatalf("test setup: transfer budget %v not clearly above command budget %v", wantTransfer, commandBudget)
	}
	rec.mu.Lock()
	beforeData := len(rec.deadlines)
	rec.mu.Unlock()
	resp, err := sendData(rec, ctx, client, bytes.NewReader(msg), int64(len(msg)))
	if err != nil {
		t.Fatalf("sendData: %v", err)
	}
	rec.mu.Lock()
	got := append([]deadlineSetting(nil), rec.deadlines[beforeData:]...)
	rec.mu.Unlock()
	if !strings.HasPrefix(resp, "250") {
		t.Fatalf("response = %q, want 250", resp)
	}
	if len(got) != 3 {
		t.Fatalf("DATA deadlines = %v, want command, transfer, restored final reply", got)
	}
	for _, phase := range []struct {
		name    string
		setting deadlineSetting
		budget  time.Duration
	}{
		{name: "DATA command", setting: got[0], budget: commandBudget},
		{name: "payload transfer", setting: got[1], budget: wantTransfer},
		{name: "final reply", setting: got[2], budget: commandBudget},
	} {
		remaining := phase.setting.deadline.Sub(phase.setting.setAt)
		if remaining < phase.budget-5*time.Second || remaining > phase.budget {
			t.Fatalf("%s deadline = %v from its SetDeadline call, want budget %v", phase.name, remaining, phase.budget)
		}
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !bytes.Equal(srv.data, msg) {
		t.Fatalf("payload bytes = %d, want %d intact", len(srv.data), len(msg))
	}
}

// transferError maps a live-context socket timeout to the dedicated
// transfer code, keeps done-context as command timeout, and passes
// anything else to the generic session classification.
func TestTransferErrorClassifiesTimeout(t *testing.T) {
	ctx := context.Background()
	timeoutOp := &net.OpError{Op: "write", Net: "tcp", Err: os.ErrDeadlineExceeded}
	var typed *transport.TransportError
	if err := transferError(ctx, timeoutOp); !errors.As(err, &typed) || typed.Code != transport.CodeSMTPTransferTimeout {
		t.Fatalf("transferError = %v, want smtp_transfer_timeout", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := transferError(canceled, timeoutOp); !errors.As(err, &typed) || typed.Code != transport.CodeSMTPTimeout {
		t.Fatalf("transferError = %v, want smtp_timeout on done context", err)
	}
	if err := transferError(ctx, errors.New("boom")); errors.As(err, &typed) && typed.Code == transport.CodeSMTPTransferTimeout {
		t.Fatalf("transferError = %v, plain errors must not map to transfer timeout", err)
	}
}

func TestStartTLSErrorPreservesNetworkCause(t *testing.T) {
	timeoutOp := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	err := startTLSError(context.Background(), timeoutOp)
	var typed *transport.TransportError
	if !errors.As(err, &typed) || typed.Code != transport.CodeSMTPTimeout {
		t.Fatalf("startTLSError = %v, want smtp_timeout", err)
	}
	if _, ok := errors.AsType[*net.OpError](err); !ok {
		t.Fatalf("startTLSError = %v, want wrapped network cause", err)
	}
}

// A server that stalls the final reply must be terminated by context
// cancellation with a typed timeout, not by the command budget.
func TestSubmitContextCancelDuringStalledReply(t *testing.T) {
	srv := newFakeSMTPServer(t, func(s *fakeSMTPServer) { s.stallFinalReply = true })
	cfg := transport.SubmitConfig{Host: srv.host(), Port: srv.port(), Username: "user", Password: "s3cret-app-pw"}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	_, err := srv.client().Submit(ctx, cfg, "a@b.c", []string{"d@e.f"}, []byte(testMessage))
	elapsed := time.Since(start)
	var typed *transport.TransportError
	if !errors.As(err, &typed) || typed.Code != transport.CodeSMTPTimeout {
		t.Fatalf("Submit error = %v, want smtp_timeout", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("Submit took %v, want cancel-driven abort well under the command budget", elapsed)
	}
}
