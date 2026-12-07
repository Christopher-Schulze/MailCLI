package transport

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"
)

// lockedBuffer is safe for the notifier's timer goroutine.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func waitForOutput(t *testing.T, output *lockedBuffer) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for output.String() == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	return output.String()
}

func TestSlowPhaseNamesItselfOnce(t *testing.T) {
	output := &lockedBuffer{}
	ctx := WithPhaseNotifier(context.Background(), NewPhaseNotifier(output, time.Millisecond))
	stop := StartPhaseNotice(ctx, "the IMAP server", "imap.example.com")
	want := "mailcli: still waiting for the IMAP server at imap.example.com\n"
	if got := waitForOutput(t, output); got != want {
		t.Fatalf("notice = %q, want %q", got, want)
	}
	stop()
	// A second slow operation of the same phase and server stays silent.
	again := StartPhaseNotice(ctx, "the IMAP server", "imap.example.com")
	other := StartPhaseNotice(ctx, "the SMTP server", "smtp.example.com")
	time.Sleep(50 * time.Millisecond)
	again()
	other()
	if got := output.String(); got != want+"mailcli: still waiting for the SMTP server at smtp.example.com\n" {
		t.Fatalf("notices = %q, want one line per phase and server", got)
	}
}

func TestFastPhaseStaysSilent(t *testing.T) {
	output := &lockedBuffer{}
	ctx := WithPhaseNotifier(context.Background(), NewPhaseNotifier(output, 50*time.Millisecond))
	stop := StartPhaseNotice(ctx, "the IMAP server", "imap.example.com")
	stop()
	time.Sleep(100 * time.Millisecond)
	if got := output.String(); got != "" {
		t.Fatalf("fast phase printed %q", got)
	}
}
