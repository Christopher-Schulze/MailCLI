package credentials

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"

	"mailcli/internal/statepaths"
)

const testKeyringAccount = "5C8348B6-F0C7-45C6-86B7-D839B241A7A1"
const testKeyringValue = "fixture mail password"

// Each reexecuted native keyring probe writes its own profile in the owning fixture.
func TestMain(m *testing.M) {
	if dir := os.Getenv("MAILCLI_KEYRING_PROFILE_DIR"); dir != "" {
		base := filepath.Join(dir, "keyring-"+strconv.Itoa(os.Getpid()))
		if err := os.Mkdir(base+".expected", 0700); err != nil {
			panic(err)
		}
		os.Args = append(os.Args, "-test.coverprofile="+base+".cover")
	}
	os.Exit(m.Run())
}

func TestSecretServiceRejectsRemoteOrMalformedBusAddresses(t *testing.T) {
	for _, address := range []string{
		"tcp:host=localhost,port=4711",
		"unix:path=relative",
		"unix:path=/tmp/path;tcp:host=localhost",
		"unix:path=/tmp/bad%00",
	} {
		t.Run(address, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
			service := NewSecretService(statepaths.Paths{Data: t.TempDir()})
			if err := service.Probe(context.Background()); !errors.Is(err, ErrUntrustedBus) {
				t.Fatalf("untrusted bus was probed: %v", err)
			}
		})
	}
}

// A connection failure keeps its D-Bus error name, errno or Go type, never
// the cause's message text, and still matches ErrServiceConnection.
func TestSecretServiceConnectionFailureNamesItsCause(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		want  string
	}{
		{"dbus error", dbus.Error{Name: "org.freedesktop.DBus.Error.NoReply", Body: []any{"private detail"}},
			"secret service connection failed: org.freedesktop.DBus.Error.NoReply"},
		{"errno", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", unix.EAGAIN)},
			"secret service connection failed: EAGAIN"},
		{"other", errors.New("private detail"), "secret service connection failed: *errors.errorString"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := serviceConnectionFailure(test.cause)
			if !errors.Is(err, ErrServiceConnection) || err.Error() != test.want {
				t.Fatalf("serviceConnectionFailure() = %q, want %q matching ErrServiceConnection", err, test.want)
			}
		})
	}
}

// A retry that reached its slot lock or failed for another reason reports
// its own error; only a retry that failed to connect again reports the first
// attempt's connection failure.
func TestSecretServiceRetriedResultReportsWhatTheRetryKnows(t *testing.T) {
	first := serviceConnectionFailure(errors.New("first attempt"))
	retryConnection := serviceConnectionFailure(errors.New("retry attempt"))
	uncertain := errors.Join(ErrCredentialUncertain, retryConnection)
	for _, test := range []struct {
		name        string
		retry       error
		retryLocked bool
		want        error
	}{
		{"retry succeeds", nil, true, nil},
		{"retry reached the lock and its write is uncertain", uncertain, true, uncertain},
		{"retry reached the lock and found a conflict", ErrConflict, true, ErrConflict},
		{"retry reached the lock and lost its connection", retryConnection, true, retryConnection},
		{"retry found the collection locked before the lock", ErrLocked, false, ErrLocked},
		{"retry found no item before the lock", ErrNotFound, false, ErrNotFound},
		{"retry failed to connect before the lock", retryConnection, false, first},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := retriedResult(first, test.retry, test.retryLocked); got != test.want {
				t.Fatalf("retriedResult() = %v, want %v", got, test.want)
			}
		})
	}
	if got := retriedResult(first, uncertain, true); !errors.Is(got, ErrCredentialUncertain) {
		t.Fatalf("an uncertain retry was reported as %v", got)
	}
}

func TestSecretServiceMissingBusDoesNotCreateState(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(root, "unavailable-bus"))
	service := NewSecretService(statepaths.Paths{Data: filepath.Join(root, "data")})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := service.Probe(ctx); !errors.Is(err, ErrSessionBusMissing) || !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("unavailable bus: %v", err)
	}
	if _, err := os.Stat(service.lockRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-bus probe created state: %v", err)
	}
}

func TestSecretServiceRuntimeSocketInspection(t *testing.T) {
	runtimeDir := filepath.Join(t.TempDir(), "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(runtimeDir, "bus")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, test := range []struct {
		name, address, runtime string
		want                   error
	}{
		{name: "private runtime", runtime: runtimeDir},
		{name: "explicit address has priority", address: "unix:path=" + socket, runtime: "relative-runtime"},
		{name: "invalid explicit address", address: "tcp:host=localhost", runtime: runtimeDir, want: ErrUntrustedBus},
		{name: "relative runtime", runtime: "relative-runtime", want: ErrUntrustedBus},
		{name: "missing runtime", runtime: filepath.Join(runtimeDir, "missing"), want: ErrSessionBusMissing},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("DBUS_SESSION_BUS_ADDRESS", test.address)
			t.Setenv("XDG_RUNTIME_DIR", test.runtime)
			if err := InspectSecretServiceSocket(); !errors.Is(err, test.want) {
				t.Fatalf("socket inspection = %v, want %v", err, test.want)
			}
		})
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	if err := os.Chmod(runtimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InspectSecretServiceSocket(); !errors.Is(err, ErrUntrustedBus) {
		t.Fatalf("socket inspection accepted a non-private runtime directory: %v", err)
	}
	if err := NewSecretService(statepaths.Paths{}).Probe(t.Context()); !errors.Is(err, ErrUntrustedBus) {
		t.Fatalf("connection accepted a non-private runtime directory: %v", err)
	}
	if err := listener.SetDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	accepted, err := listener.AcceptUnix()
	if err == nil {
		t.Fatal(errors.Join(errors.New("offline inspection connected to the session bus"), accepted.Close()))
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestSecretServicePolicyDenialsKeepTheirCause(t *testing.T) {
	bus := &localBus{}
	for _, name := range []string{"org.freedesktop.DBus.Error.AccessDenied", "org.freedesktop.DBus.Error.AuthFailed"} {
		t.Run(name, func(t *testing.T) {
			failure := dbus.Error{Name: name, Body: []any{"fixture detail"}}
			if err := bus.operationError(t.Context(), failure); !errors.Is(err, ErrKeyringDenied) || strings.Contains(err.Error(), "fixture detail") {
				t.Fatal("policy denial did not return a redacted category")
			}
		})
	}
}

func TestSecretServiceDiscoveryBoundsAStalledHandshake(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "bus")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+socket)
	service := NewSecretService(statepaths.Paths{Data: t.TempDir()})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	// A real socket can connect successfully while its peer never completes
	// D-Bus authentication. The connect deadline must cover that exchange.
	if err := service.Probe(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled bus authentication: %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if err := service.Probe(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled bus authentication: %v", err)
	}
}

func keyringFixtureSlot(t testing.TB) Slot {
	t.Helper()
	account := testAccount(t)
	account.ID = testKeyringAccount
	slot, err := SlotFor(account, IMAP)
	if err != nil {
		t.Fatal(err)
	}
	return slot
}

func TestSecretServiceNativeRoundTrip(t *testing.T) {
	data := os.Getenv("MAILCLI_TEST_KEYRING_DATA")
	if data == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	if !filepath.IsAbs(data) || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Fatal("integration requires the disposable Secret Service session")
	}
	service := NewSecretService(statepaths.Paths{Data: data})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := service.Probe(ctx); err != nil {
		t.Fatal(err)
	}
	if err := InspectSecretServiceCollection(ctx); err != nil {
		t.Fatalf("unlocked default collection metadata: %v", err)
	}
	slot := keyringFixtureSlot(t)
	created, err := service.Replace(ctx, slot, 0, Value{Password: testKeyringValue}, false)
	if err != nil || created.Revision != 1 {
		t.Fatalf("keyring creation: revision=%d, error=%v", created.Revision, err)
	}
	bus, err := connectLocalBus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bus.conn.Close(); err != nil {
			t.Error(err)
		}
	})
	item, err := bus.findItem(ctx, slot, false)
	if err != nil {
		t.Fatal(err)
	}
	var label dbus.Variant
	if err := bus.conn.Object(bus.owner, item).CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		secretItemInterface, "Label").Store(&label); err != nil || label.Value() != "MailCLI "+slot.accountID+" ("+slot.id+")" {
		t.Fatal("real keyring item did not retain its nonsecret account and slot label")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestSecretServiceNativeReopenProcess$")
	child.Env = append(os.Environ(), "MAILCLI_TEST_KEYRING_REOPEN=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("new credential reader: %v\n%s", err, output)
	}

	var workers sync.WaitGroup
	outcomes := make(chan error, 2)
	for _, replacement := range []string{"fixture replacement A", "fixture replacement B"} {
		workers.Go(func() {
			_, err := service.Replace(ctx, slot, created.Revision, Value{Password: replacement}, false)
			outcomes <- err
		})
	}
	workers.Wait()
	close(outcomes)
	successes := 0
	for err := range outcomes {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
	}
	record, err := service.Read(ctx, slot, false)
	if err != nil || successes != 1 || record.Revision != 2 ||
		(record.Value.Password != "fixture replacement A" && record.Value.Password != "fixture replacement B") {
		t.Fatalf("keyring rotation: successes=%d, revision=%d, error=%v", successes, record.Revision, err)
	}
	if err := service.Delete(ctx, slot, record.Revision, false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Read(ctx, slot, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted credential lookup: %v", err)
	}
}

// Three reads of one backend share one connection and one encrypted session; a
// connection dropped between reads is reopened once and the read succeeds;
// Close ends the connection and the next read opens a fresh one.
func TestSecretServiceNativeSharedReads(t *testing.T) {
	data := os.Getenv("MAILCLI_TEST_KEYRING_DATA")
	if data == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	if !filepath.IsAbs(data) || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		t.Fatal("integration requires the disposable Secret Service session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	writer := NewSecretService(statepaths.Paths{Data: data})
	slot := keyringFixtureSlot(t)
	created, err := writer.Replace(ctx, slot, 0, Value{Password: testKeyringValue}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Delete(context.Background(), slot, created.Revision, false); err != nil {
			t.Error(err)
		}
	})
	reader := NewSecretService(statepaths.Paths{Data: data})
	for range 3 {
		record, err := reader.Read(ctx, slot, false)
		if err != nil || record.Value.Password != testKeyringValue {
			t.Fatalf("shared read: %v", err)
		}
	}
	if reader.readConnects != 1 || reader.readSessions != 1 {
		t.Fatalf("three reads opened %d connections and %d sessions, want 1 and 1", reader.readConnects, reader.readSessions)
	}
	if err := reader.readBus.conn.Close(); err != nil {
		t.Fatal(err)
	}
	if record, err := reader.Read(ctx, slot, false); err != nil || record.Value.Password != testKeyringValue {
		t.Fatalf("read after a dropped connection: %v", err)
	}
	if reader.readConnects != 2 || reader.readSessions != 2 {
		t.Fatalf("the dropped connection reopened %d connections and %d sessions in total, want 2 and 2", reader.readConnects, reader.readSessions)
	}
	if err := reader.Close(); err != nil || reader.readBus != nil || reader.readSession != nil {
		t.Fatalf("Close() = %v, connection kept: %t", err, reader.readBus != nil)
	}
	if _, err := reader.Read(ctx, slot, false); err != nil || reader.readConnects != 3 {
		t.Fatalf("read after Close: %v, %d connections", err, reader.readConnects)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkSecretServiceNativeReads measures three reads of one credential:
// through one backend (one connection and session), through three backends
// opened one after another (one connection and session per read), and through
// three backends opened concurrently (three accounts configured at once).
func BenchmarkSecretServiceNativeReads(b *testing.B) {
	data := os.Getenv("MAILCLI_TEST_KEYRING_DATA")
	if data == "" {
		b.Skip("run the explicit isolated Secret Service integration benchmark")
	}
	if !filepath.IsAbs(data) || os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		b.Fatal("the benchmark requires the disposable Secret Service session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	writer := NewSecretService(statepaths.Paths{Data: data})
	slot := keyringFixtureSlot(b)
	created, err := writer.Replace(ctx, slot, 0, Value{Password: testKeyringValue}, false)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := writer.Delete(context.Background(), slot, created.Revision, false); err != nil {
			b.Error(err)
		}
	})
	// read names the failing step: the read itself or closing the backend.
	read := func(service *SecretService) error {
		record, err := service.Read(ctx, slot, false)
		if err == nil && record.Value.Password != testKeyringValue {
			err = errors.New("the benchmark read another value")
		}
		if err != nil {
			err = fmt.Errorf("read after %d connections and %d sessions: %w", service.readConnects, service.readSessions, err)
		}
		if closeErr := service.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close: %w", closeErr))
		}
		return err
	}
	b.Run("one-backend", func(b *testing.B) {
		for b.Loop() {
			service := NewSecretService(statepaths.Paths{Data: data})
			for range 3 {
				if _, err := service.Read(ctx, slot, false); err != nil {
					b.Fatal(err)
				}
			}
			if err := service.Close(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("three-backends-sequential", func(b *testing.B) {
		for b.Loop() {
			for range 3 {
				if err := read(NewSecretService(statepaths.Paths{Data: data})); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	// The concurrent case runs every operation and reports each distinct
	// failure once, so one run shows how often and where concurrent opens fail.
	b.Run("three-backends-concurrent", func(b *testing.B) {
		failures := map[string]int{}
		for b.Loop() {
			errs := make(chan error, 3)
			for range 3 {
				go func() { errs <- read(NewSecretService(statepaths.Paths{Data: data})) }()
			}
			for range 3 {
				if err := <-errs; err != nil {
					failures[err.Error()]++
				}
			}
		}
		for failure, count := range failures {
			b.Errorf("%d of %d operations failed: %s", count, b.N, failure)
		}
	})
}

func TestSecretServiceNativeReopenProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_REOPEN") != "1" {
		return
	}
	service := NewSecretService(statepaths.Paths{Data: os.Getenv("MAILCLI_TEST_KEYRING_DATA")})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := service.Read(ctx, keyringFixtureSlot(t), false)
	if err != nil || result.Revision != 1 || result.Value.Password != testKeyringValue {
		t.Fatalf("process reopen: revision=%d, error=%v", result.Revision, err)
	}
}

func TestSecretServiceNativeSeparateSession(t *testing.T) {
	data := os.Getenv("MAILCLI_TEST_KEYRING_DATA")
	if data == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	service := NewSecretService(statepaths.Paths{Data: data})
	slot := keyringFixtureSlot(t)
	if _, err := service.Replace(ctx, slot, 0, Value{Password: testKeyringValue}, false); err != nil {
		t.Fatal(err)
	}
	secondRoot := t.TempDir()
	runtimeRoot, dataRoot := filepath.Join(secondRoot, "runtime"), filepath.Join(secondRoot, "keyrings")
	for _, dir := range []string{runtimeRoot, dataRoot} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	provider := os.Getenv("MAILCLI_TEST_KEYRING_PROVIDER")
	if provider == "" {
		provider = "gnome-keyring-daemon"
	}
	child := exec.CommandContext(ctx, "dbus-run-session", "--", "bash", "-c", `
set -euo pipefail
"$MAILCLI_TEST_KEYRING_PROVIDER" --foreground --unlock --components=secrets <<< "fixture keyring unlock phrase" &
daemon=$!
trap 'kill "$daemon" 2>/dev/null || true; wait "$daemon" 2>/dev/null || true' EXIT
gdbus wait --session --timeout 8 org.freedesktop.secrets
"$1" -test.run='^TestSecretServiceNativeSeparateSessionProcess$'
`, "keyring-fixture", executable)
	child.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeRoot, "XDG_DATA_HOME="+dataRoot,
		"MAILCLI_TEST_KEYRING_DATA="+filepath.Join(secondRoot, "profiles"),
		"MAILCLI_TEST_KEYRING_PROVIDER="+provider, "MAILCLI_TEST_KEYRING_SEPARATE=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("separate Secret Service session: %v\n%s", err, output)
	}
	old, err := service.Read(ctx, slot, false)
	if err != nil || old.Revision != 1 || old.Value.Password != testKeyringValue {
		t.Fatalf("separate session touched an existing credential: revision=%d, error=%v", old.Revision, err)
	}
	if err := service.Delete(ctx, slot, old.Revision, false); err != nil {
		t.Fatal(err)
	}
}

func TestSecretServiceNativeSeparateSessionProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_SEPARATE") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	service := NewSecretService(statepaths.Paths{Data: os.Getenv("MAILCLI_TEST_KEYRING_DATA")})
	slot := keyringFixtureSlot(t)
	if _, err := service.Read(ctx, slot, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign session credential lookup: %v", err)
	}
	record, err := service.Replace(ctx, slot, 0, Value{Password: "unrelated keyring fixture"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Delete(ctx, slot, record.Revision, false); err != nil {
		t.Fatal(err)
	}
}

func TestSecretServiceNativeBusOwnerChange(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_DATA") == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, "dbus-run-session", "--", executable, "-test.run=^TestSecretServiceNativeOwnerChangeProcess$")
	child.Env = append(os.Environ(), "MAILCLI_TEST_KEYRING_OWNER_CHANGE=1")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("native D-Bus owner change: %v\n%s", err, output)
	}
}

func TestSecretServiceNativeOwnerChangeProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_OWNER_CHANGE") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first, err := dbus.ConnectSessionBus(dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := first.Close(); err != nil {
			t.Error(err)
		}
	})
	owner, err := first.RequestName(serviceName, dbus.NameFlagDoNotQueue)
	if err != nil || owner != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("first owner: %v, %v", owner, err)
	}
	session, err := connectLocalBus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.conn.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := first.ReleaseName(serviceName); err != nil {
		t.Fatal(err)
	}
	second, err := dbus.ConnectSessionBus(dbus.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := second.Close(); err != nil {
			t.Error(err)
		}
	})
	owner, err = second.RequestName(serviceName, dbus.NameFlagDoNotQueue)
	if err != nil || owner != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("replacement owner: %v, %v", owner, err)
	}
	if err := session.verifyOwner(ctx); !errors.Is(err, ErrServiceOwnerChange) {
		t.Fatalf("owner replacement: %v", err)
	}
}

func TestSecretServiceNativeMapsMissingProviderAndCollection(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_DATA") == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	provider := os.Getenv("MAILCLI_TEST_KEYRING_PROVIDER")
	if provider == "" {
		provider = "gnome-keyring-daemon"
	}
	for _, mode := range []string{"no-provider", "no-collection"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			runtimeDir := filepath.Join(root, "runtime")
			if err := os.Mkdir(runtimeDir, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, "dbus-run-session", "--", "bash", "-c", `
set -euo pipefail
if [[ "$MAILCLI_TEST_KEYRING_METADATA" == "no-collection" ]]; then
  "$MAILCLI_TEST_KEYRING_PROVIDER" --foreground --components=secrets &
  daemon=$!
  trap 'kill "$daemon" 2>/dev/null || true; wait "$daemon" 2>/dev/null || true' EXIT
  gdbus wait --session --timeout 8 org.freedesktop.secrets
fi
"$1" -test.run='^TestSecretServiceNativeMetadataProcess$'
`, "keyring-fixture", executable)
			child.Env = append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeDir, "XDG_DATA_HOME="+filepath.Join(root, "keyrings"),
				"XDG_CONFIG_HOME="+filepath.Join(root, "config"), "XDG_STATE_HOME="+filepath.Join(root, "state"),
				"MAILCLI_TEST_KEYRING_PROVIDER="+provider, "MAILCLI_TEST_KEYRING_METADATA="+mode)
			if output, err := child.CombinedOutput(); err != nil {
				t.Fatalf("desktop collection inspection: %v\n%s", err, output)
			}
		})
	}
}

func TestSecretServiceNativeMetadataProcess(t *testing.T) {
	var want error
	switch os.Getenv("MAILCLI_TEST_KEYRING_METADATA") {
	case "no-provider":
		want = ErrSecretServiceInactive
	case "no-collection":
		want = ErrKeyringUnavailable
	default:
		return
	}
	if err := InspectSecretServiceCollection(t.Context()); !errors.Is(err, want) {
		t.Fatalf("collection status = %v, want %v", err, want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := InspectSecretServiceCollection(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled metadata inspection = %v", err)
	}
}

func TestSecretServiceNativeRejectsForeignUser(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_OTHER_USER") != "1" {
		t.Skip("run the isolated Secret Service test with a second OS user")
	}
	root, err := os.MkdirTemp("/tmp", "mailcli-keyring-peer-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	// Only the test executable is reachable by the second uid. The real
	// keyring files and credential locks stay in the private fixture root.
	if err := os.Chmod(root, 0o711); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := original.Close(); err != nil {
			t.Error(err)
		}
	}()
	childExecutable := filepath.Join(root, "credential-probe")
	copied, err := os.OpenFile(childExecutable, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o500)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(copied, original)
	if copyErr == nil {
		copyErr = copied.Chmod(0o555)
	}
	if err := errors.Join(copyErr, copied.Close()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	socket := filepath.Join(root, "foreign-test-bus")
	broker := exec.CommandContext(ctx, "dbus-daemon", "--session", "--nofork", "--nopidfile",
		"--address=unix:path="+socket, "--print-address=1")
	startup, err := broker.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := broker.Start(); err != nil {
		if closeErr := startup.Close(); closeErr != nil {
			t.Error(closeErr)
		}
		t.Fatal(err)
	}
	defer func() {
		cancel()
		var exit *exec.ExitError
		if err := broker.Wait(); err != nil && !errors.As(err, &exit) {
			t.Error(err)
		}
	}()
	line, err := bufio.NewReader(startup).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimSpace(line)
	if err := os.Chmod(socket, 0o666); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", address)
	// The owner can complete D-Bus authentication. This bus deliberately has
	// no keyring so the other user must be rejected before service discovery.
	if _, err := connectLocalBus(ctx); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("own-user control could not reach the fixture bus: %v", err)
	}
	child := exec.CommandContext(ctx, "sudo", "-n", "-u", "nobody", "--", "env",
		"DBUS_SESSION_BUS_ADDRESS="+address,
		"MAILCLI_TEST_KEYRING_FOREIGN_PROBE=1", childExecutable, "-test.run=^TestSecretServiceNativeForeignProbeProcess$")
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("foreign user probe: %v\n%s", err, output)
	}
}

func TestSecretServiceNativeForeignProbeProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_KEYRING_FOREIGN_PROBE") != "1" {
		return
	}
	if _, err := connectLocalBus(context.Background()); !errors.Is(err, ErrUntrustedBus) {
		t.Fatalf("foreign process could use another user's session: %v", err)
	}
}

func TestSecretServiceNativeAmbiguityAndLockedResult(t *testing.T) {
	data := os.Getenv("MAILCLI_TEST_KEYRING_DATA")
	if data == "" {
		t.Skip("run the explicit isolated Secret Service integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	service := NewSecretService(statepaths.Paths{Data: data})
	slot, err := SlotFor(testAccount(t), IMAP)
	if err != nil {
		t.Fatal(err)
	}
	_, err = service.Replace(ctx, slot, 0, Value{Password: testKeyringValue}, false)
	if err != nil {
		t.Fatal(err)
	}
	bus, err := connectLocalBus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bus.conn.Close(); err != nil {
			t.Error(err)
		}
	})
	item, err := bus.findItem(ctx, slot, false)
	if err != nil {
		t.Fatal(err)
	}
	collection, err := bus.defaultCollection(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := encode(slot, Record{Revision: 1, Value: Value{Password: "second test credential"}})
	if err != nil {
		t.Fatal(err)
	}
	defer clear(value)
	if err := bus.writeItem(ctx, slot, collection, "", value); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Read(ctx, slot, false); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("duplicate keyring attributes: %v", err)
	}
	if err := bus.deleteItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	var locked []dbus.ObjectPath
	var prompt dbus.ObjectPath
	err = bus.conn.Object(bus.owner, servicePath).CallWithContext(ctx,
		secretServiceInterface+".Lock", 0, []dbus.ObjectPath{collection}).Store(&locked, &prompt)
	if err != nil || prompt != "/" || len(locked) != 1 || locked[0] != collection {
		t.Fatalf("fixture keyring could not be locked: %v", err)
	}
	if _, err := service.Read(ctx, slot, false); !errors.Is(err, ErrLocked) {
		t.Fatalf("noninteractive locked keyring lookup: %v", err)
	}
	if err := InspectSecretServiceCollection(ctx); !errors.Is(err, ErrLocked) {
		t.Fatalf("noninteractive locked collection metadata: %v", err)
	}
}
