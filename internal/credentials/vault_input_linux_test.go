package credentials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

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
	keys, err := ServiceKeysFromFD(ctx, 3, recipient)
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
			if err := os.WriteFile(filepath.Join(root, "public"), []byte(private), 0o644); err != nil {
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
	if _, err := ServiceKeysFromFD(ctx, 0, ""); !errors.Is(err, ErrUnsafeUnlockSource) {
		t.Fatalf("reserved stdin accepted: %v", err)
	}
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
