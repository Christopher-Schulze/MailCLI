package cli

import (
	"bytes"
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mailcli/internal/transport"
	"mailcli/internal/transport/smtpclient"
)

type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func TestPhaseNoticesOnlyForTerminalStderr(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		terminal bool
		want     string
	}{
		{name: "terminal", terminal: true, want: "mailcli: still waiting for the IMAP server at imap.example.com\n"},
		{name: "pipe", terminal: false, want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			output := &syncBuffer{}
			ctx := withPhaseNotices(context.Background(), output, test.terminal)
			stop := transport.StartPhaseNotice(ctx, "the IMAP server", "imap.example.com")
			time.Sleep(transport.PhaseNoticeDelay + 200*time.Millisecond)
			stop()
			if got := output.String(); got != test.want {
				t.Fatalf("stderr = %q, want %q", got, test.want)
			}
		})
	}
	// A buffer is not a terminal, so Run's own decision installs nothing.
	if writerIsTerminal(&bytes.Buffer{}) {
		t.Fatal("a buffer counts as a terminal")
	}
}

// TestSilentSMTPServerProducesOneNotice drives the real SMTP client against a
// server that accepts and never greets.
func TestSilentSMTPServerProducesOneNotice(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			defer func() { _ = conn.Close() }()
			time.Sleep(time.Second)
		}
	}()
	host, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	output := &syncBuffer{}
	ctx := transport.WithPhaseNotifier(context.Background(), transport.NewPhaseNotifier(output, 20*time.Millisecond))
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := smtpclient.New().Probe(ctx, transport.SubmitConfig{Host: host, Port: portNumber, ImplicitTLS: true, Username: "user", Password: "secret"}); err == nil {
		t.Fatal("Probe() against a silent server succeeded")
	}
	got := output.String()
	if got != "mailcli: still waiting for the SMTP server at 127.0.0.1\n" || strings.Contains(got, "secret") {
		t.Fatalf("notice = %q", got)
	}
}
