package transport

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// PhaseNoticeDelay is how long a network phase may run before MailCLI names
// it on an interactive terminal, so a person can tell waiting from hanging.
const PhaseNoticeDelay = 2 * time.Second

// PhaseNotifier writes at most one line per phase and server to its output
// once a phase outlasts its delay. The CLI installs one only when stderr is a
// terminal; without it every phase stays silent.
type PhaseNotifier struct {
	output io.Writer
	delay  time.Duration
	mu     sync.Mutex
	shown  map[string]bool
}

// NewPhaseNotifier returns a notifier writing to output after delay.
func NewPhaseNotifier(output io.Writer, delay time.Duration) *PhaseNotifier {
	return &PhaseNotifier{output: output, delay: delay, shown: make(map[string]bool)}
}

type phaseNotifierContextKey struct{}

// WithPhaseNotifier scopes notifier to the invocation context.
func WithPhaseNotifier(ctx context.Context, notifier *PhaseNotifier) context.Context {
	return context.WithValue(ctx, phaseNotifierContextKey{}, notifier)
}

// StartPhaseNotice arms the notice for one network phase against server, a
// host name or account identifier, never an address or credential. The
// returned stop disarms it; a fast phase therefore prints nothing.
func StartPhaseNotice(ctx context.Context, phase string, server string) (stop func()) {
	notifier, _ := ctx.Value(phaseNotifierContextKey{}).(*PhaseNotifier)
	if notifier == nil {
		return func() {}
	}
	timer := time.AfterFunc(notifier.delay, func() { notifier.show(phase, server) })
	return func() { timer.Stop() }
}

func (notifier *PhaseNotifier) show(phase string, server string) {
	key := phase + "\x00" + server
	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	if notifier.shown[key] {
		return
	}
	notifier.shown[key] = true
	// The notice is advisory; a failed terminal write must not fail the command.
	_, _ = fmt.Fprintf(notifier.output, "mailcli: still waiting for %s at %s\n", phase, server)
}
