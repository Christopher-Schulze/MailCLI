package credentials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/statepaths"
)

func TestVaultReadsAnInheritedIdentityInNewProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	paths := statepaths.Paths{Data: t.TempDir()}
	keys, err := RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	slot := keyringFixtureSlot(t)
	if _, err := NewVault(paths, keys).Replace(ctx, slot, 0, Value{Password: "vault child fixture"}, false); err != nil {
		t.Fatal(err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	_, writeErr := io.WriteString(writer, "# test key\n"+private+"\n")
	if err := errors.Join(writeErr, writer.Close()); err != nil {
		t.Fatal("write protected fixture identity")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestVaultInheritedIdentityProcess$")
	child.ExtraFiles = []*os.File{reader}
	child.Env = append(os.Environ(), "MAILCLI_TEST_VAULT_RECIPIENT="+public, "MAILCLI_TEST_VAULT_DATA="+paths.Data)
	output, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("vault child unlock: %v\n%s", err, output)
	}
}

func TestVaultInheritedIdentityProcess(t *testing.T) {
	recipient := os.Getenv("MAILCLI_TEST_VAULT_RECIPIENT")
	if recipient == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var inputs InheritedInputs
	if err := inputs.Capture(3); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := inputs.Close(); err != nil {
			t.Error(err)
		}
	})
	keys, err := inputs.ServiceKeys(ctx, 3, recipient)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(statepaths.Paths{Data: os.Getenv("MAILCLI_TEST_VAULT_DATA")}, keys)
	record, err := vault.Read(ctx, keyringFixtureSlot(t), false)
	if err != nil || record.Revision != 1 || record.Value.Password != "vault child fixture" {
		t.Fatalf("reopened vault: revision=%d, error=%v", record.Revision, err)
	}
}

func TestVaultReadsOnlyPrivateSupervisorIdentity(t *testing.T) {
	root := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", root)
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "mailcli.age")
	if err := os.WriteFile(file, []byte(private+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func()
		want   error
	}{
		{"mailcli.age", func() {}, nil},
		{"../mailcli.age", func() {}, ErrUnsafeUnlockSource},
		{"public", func() {
			unsafe := filepath.Join(root, "public")
			if err := os.WriteFile(unsafe, []byte(private), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(unsafe, 0o644); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafeUnlockSource},
		{"link", func() {
			if err := os.Symlink(file, filepath.Join(root, "link")); err != nil {
				t.Fatal(err)
			}
		}, ErrUnsafeUnlockSource},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.change()
			keys, err := ServiceKeysFromDirectory(context.Background(), test.name, public)
			if !errors.Is(err, test.want) || (err == nil && keys.identity == nil) {
				t.Fatalf("load protected source: %v", err)
			}
		})
	}
}

func TestVaultIdentityReadCancelsWithoutConsumingStdin(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(reader.Close(), writer.Close()); err != nil {
			t.Error(err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	if _, err := readProtectedDescriptor(ctx, int(reader.Fd())); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled protected credential: %v", err)
	}
	var inputs InheritedInputs
	if err := inputs.Capture(0); !errors.Is(err, ErrUnsafeUnlockSource) {
		t.Fatalf("reserved stdin accepted: %v", err)
	}
}

func TestInheritedCredentialInputs(t *testing.T) {
	for _, test := range []struct {
		name, source, content, result string
		unsafe, malformed, canceled   bool
	}{
		{name: "private file", source: "regular", content: "fixture\r\n", result: "fixture"},
		{name: "dedicated pipe", source: "pipe", content: "fixture\n", result: "fixture"},
		{name: "immutable memory file", source: "sealed", content: "fixture", result: "fixture"},
		{name: "maximum input", source: "regular", content: strings.Repeat("x", maximumIdentityBytes), result: strings.Repeat("x", maximumIdentityBytes)},
		{name: "oversize input", source: "regular", content: strings.Repeat("x", maximumIdentityBytes+1), unsafe: true},
		{name: "public file", source: "public", content: "fixture", unsafe: true},
		{name: "write only", source: "write-only", content: "fixture", unsafe: true},
		{name: "control-only access mode", source: "control", content: "fixture", unsafe: true},
		{name: "metadata-only descriptor", source: "path", content: "fixture", unsafe: true},
		{name: "directory", source: "directory", unsafe: true},
		{name: "mutable memory file", source: "unsealed", content: "fixture", unsafe: true},
		{name: "embedded carriage return", source: "regular", content: "fixture\rvalue\n", malformed: true},
		{name: "cancelled pipe", source: "stalled", canceled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := inheritedCredentialFixture(t, test.source, test.content)
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(ctx, executable, "-test.run=^TestInheritedCredentialInputProcess$")
			child.ExtraFiles = []*os.File{source}
			child.Env = append(os.Environ(), "MAILCLI_TEST_INHERITED_INPUT=1", "MAILCLI_TEST_INHERITED_RESULT="+test.result,
				"MAILCLI_TEST_INHERITED_UNSAFE="+strconv.FormatBool(test.unsafe), "MAILCLI_TEST_INHERITED_MALFORMED="+strconv.FormatBool(test.malformed),
				"MAILCLI_TEST_INHERITED_CANCELED="+strconv.FormatBool(test.canceled))
			if output, err := child.CombinedOutput(); err != nil {
				t.Fatalf("descriptor child: %v\n%s", err, output)
			}
		})
	}
}

func inheritedCredentialFixture(t *testing.T, source, content string) *os.File {
	t.Helper()
	var file *os.File
	var err error
	switch source {
	case "pipe", "stalled":
		var writer *os.File
		file, writer, err = os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if source == "stalled" {
			t.Cleanup(func() {
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
			})
		} else {
			_, err := io.WriteString(writer, content)
			if err := errors.Join(err, writer.Close()); err != nil {
				t.Fatal(err)
			}
		}
	case "sealed", "unsealed":
		fd, openErr := unix.MemfdCreate("mailcli-credential-fixture", unix.MFD_ALLOW_SEALING|unix.MFD_CLOEXEC)
		if openErr != nil {
			t.Fatal(openErr)
		}
		file = os.NewFile(uintptr(fd), "fixture memory file")
		if err := file.Chmod(0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(file, content); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if source == "sealed" {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_ADD_SEALS, unix.F_SEAL_WRITE|unix.F_SEAL_GROW|unix.F_SEAL_SHRINK); err != nil {
				t.Fatal(err)
			}
		}
	case "directory":
		file, err = os.Open(t.TempDir())
	default:
		path := filepath.Join(t.TempDir(), "input")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if source == "public" {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		mode := unix.O_RDONLY
		if source == "write-only" {
			mode = unix.O_WRONLY
		} else if source == "path" {
			mode = unix.O_PATH
		} else if source == "control" {
			mode = unix.O_ACCMODE
		}
		file, err = os.OpenFile(path, mode, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Error(err)
		}
	})
	return file
}

func TestInheritedCredentialInputProcess(t *testing.T) {
	if os.Getenv("MAILCLI_TEST_INHERITED_INPUT") != "1" {
		return
	}
	const original = 3
	var inputs InheritedInputs
	requireFlags := func(fd, expected int) {
		t.Helper()
		if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags != expected {
			t.Fatalf("descriptor %d has flags %d, want %d: %v", fd, flags, expected, err)
		}
	}
	requireFlags(original, 0)
	invalid := int64(1 << 30)
	if strconv.IntSize == 64 {
		invalid = 1<<32 | original
	}
	if err := inputs.Capture(original, int(invalid)); !errors.Is(err, ErrUnsafeUnlockSource) || len(inputs.files) != 0 {
		t.Fatal("invalid descriptor number changed the input set")
	}
	requireFlags(original, 0)
	if os.Getenv("MAILCLI_TEST_INHERITED_UNSAFE") == "true" {
		if err := inputs.Capture(original); !errors.Is(err, ErrUnsafeUnlockSource) || len(inputs.files) != 0 {
			t.Fatal("unsafe source entered the input set")
		}
		requireFlags(original, 0)
		return
	}
	if _, err := unix.FcntlInt(original, unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	if err := inputs.Capture(original); !errors.Is(err, ErrUnsafeUnlockSource) {
		t.Fatal("a process-local descriptor was mistaken for an inherited input")
	}
	requireFlags(original, unix.FD_CLOEXEC)
	if _, err := unix.FcntlInt(original, unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	if err := inputs.Capture(original); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := inputs.Close(); err != nil {
			t.Error(err)
		}
	})
	duplicate := inputs.files[original]
	if duplicate <= original {
		t.Fatal("inherited source was used without a distinct duplicate")
	}
	requireFlags(original, unix.FD_CLOEXEC)
	requireFlags(duplicate, unix.FD_CLOEXEC)
	child := exec.CommandContext(t.Context(), "/bin/sh", "-c",
		`test -d /proc/self/fd && test ! -e "/proc/self/fd/$1" && test ! -e "/proc/self/fd/$2"`, "fixture",
		strconv.Itoa(original), strconv.Itoa(duplicate))
	if err := child.Run(); err != nil {
		t.Fatal("inherited credential descriptors reached the child process")
	}
	ctx := t.Context()
	var wantErr error
	if os.Getenv("MAILCLI_TEST_INHERITED_CANCELED") == "true" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		wantErr = context.DeadlineExceeded
	} else if os.Getenv("MAILCLI_TEST_INHERITED_MALFORMED") == "true" {
		wantErr = ErrInvalidRecord
	}
	password, err := inputs.ReadPassword(ctx, original)
	if !errors.Is(err, wantErr) || password != os.Getenv("MAILCLI_TEST_INHERITED_RESULT") {
		t.Fatal("bounded credential acquisition returned an unexpected result")
	}
	if err := inputs.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.FcntlInt(uintptr(duplicate), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatal("invocation did not retire its owned duplicate")
	}
	requireFlags(original, unix.FD_CLOEXEC)
}

func TestVaultProvisionSupervisorFixture(t *testing.T) {
	root := os.Getenv("MAILCLI_TEST_VAULT_SUPERVISOR_ROOT")
	if root == "" {
		return
	}
	public, private, err := GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.OpenFile(filepath.Join(root, "service-key"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := io.WriteString(output, private+"\n")
	if err := errors.Join(writeErr, output.Close()); err != nil {
		t.Fatal("write disposable supervisor key")
	}
	keys, err := RecipientKeys(private, public)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(statepaths.Paths{Data: filepath.Join(root, "data")}, keys)
	if _, err := vault.Replace(context.Background(), keyringFixtureSlot(t), 0, Value{Password: "supervised vault fixture"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(os.Stdout, "RECIPIENT", public); err != nil {
		t.Fatal(err)
	}
}

func TestVaultSystemdCredentialProcess(t *testing.T) {
	root := os.Getenv("MAILCLI_TEST_VAULT_SUPERVISOR_ROOT")
	public := os.Getenv("MAILCLI_TEST_VAULT_SYSTEMD_RECIPIENT")
	if root == "" || public == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	keys, err := ServiceKeysFromDirectory(ctx, "mailcli-key", public)
	if err != nil {
		t.Fatal(err)
	}
	vault := NewVault(statepaths.Paths{Data: filepath.Join(root, "data")}, keys)
	slot := keyringFixtureSlot(t)
	record, err := vault.Read(ctx, slot, false)
	if err != nil || record.Revision != 1 || record.Value.Password != "supervised vault fixture" {
		t.Fatalf("supervised vault record: revision=%d, error=%v", record.Revision, err)
	}
	updated, err := vault.Replace(ctx, slot, record.Revision, Value{Password: "supervised rotation fixture"}, false)
	if err != nil || updated.Revision != 2 {
		t.Fatalf("supervised rotation: revision=%d, error=%v", updated.Revision, err)
	}
}
