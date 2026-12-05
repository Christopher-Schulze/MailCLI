//go:build linux

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
)

// seedFullLinuxCatalog fills the catalog to its limit; every fourth profile
// is disabled.
func seedFullLinuxCatalog(t *testing.T, root string) statepaths.Paths {
	t.Helper()
	paths := statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli"),
		State: filepath.Join(root, "state", "mailcli"), Cache: filepath.Join(root, "cache", "mailcli")}
	store := accounts.NewStore(paths)
	for index := range 128 {
		address := fmt.Sprintf("full-%03d@example.org", index)
		if _, err := store.UpsertWithRetirement(t.Context(), accounts.Account{
			ID: fmt.Sprintf("CCCCCCCC-DDDD-4EEE-8FFF-%012X", index+1), DisplayName: "Full catalog", Enabled: index%4 != 0,
			PrimarySender: address, SenderAliases: []string{address},
			SMTP: &accounts.Endpoint{Host: "smtp.example.org", Port: 465, TLSMode: accounts.TLSImplicit,
				Username: address, AuthMethod: accounts.AuthPassword, CredentialID: fmt.Sprintf("full-credential-%03d", index)},
		}, 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

// privateTreeFiles lists the regular files below root, relative to it.
func privateTreeFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// A full catalog stops every new-profile path before discovery, OAuth,
// network probes or credential writes, with one terminal ask-user code.
func TestLinuxNewAccountStopsOnFullCatalogBeforeExternalWork(t *testing.T) {
	root := t.TempDir()
	paths := seedFullLinuxCatalog(t, root)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var connections atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	document, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "new@example.org",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit},
		SMTP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "sender", TLSMode: accounts.TLSImplicit}})
	if err != nil {
		t.Fatal(err)
	}
	before := privateTreeFiles(t, root)
	for _, args := range [][]string{
		{"accounts", "setup", "--input", "-", "--credential-store", "vault", "--imap-credential-fd", "3", "--smtp-credential-fd", "4", "--json"},
		{"accounts", "authorize", "--address", "new@gmail.com", "--show-challenge", "--json"},
		{"send", "setup", "--from", "new@example.org", "--credential-fd", "3", "--json"},
	} {
		secrets := []string{"fixture imap password", "fixture smtp password"}
		if args[0] != "accounts" || args[1] != "setup" {
			secrets = secrets[:1]
		}
		if args[1] == "authorize" {
			secrets = nil
		}
		response := runLinuxAccountFixtureCLI(t, root, filepath.Join(root, "no-ca.pem"), document, secrets, 1, args...)
		if response.OK || response.Error == nil || response.Error.Code != accountLimitReachedCode ||
			!strings.Contains(response.Error.Message, "maximum of 128 profiles, 32 of them disabled") ||
			response.Error.Guidance == nil || response.Error.Guidance.Retryability != mail.RetryTerminal ||
			response.Next == nil || response.Next.Do != "ask_user" {
			t.Fatalf("%v on a full catalog = %+v next %+v", args, response.Error, response.Next)
		}
	}
	if connections.Load() != 0 {
		t.Fatalf("a full catalog still opened %d connections", connections.Load())
	}
	if after := privateTreeFiles(t, root); !slices.Equal(after, before) {
		t.Fatalf("private files changed on a full catalog: before %v, after %v", before, after)
	}
	catalog, err := accounts.NewStore(paths).Load(t.Context())
	if err != nil || len(catalog.Accounts) != 128 || catalog.Revision != 128 {
		t.Fatalf("catalog after refusals = %d accounts, revision %d, %v", len(catalog.Accounts), catalog.Revision, err)
	}
	if err := checkLinuxAccountCapacity(t.Context(), paths, catalog.Accounts[5]); err != nil {
		t.Fatalf("an existing profile was refused: %v", err)
	}
	// A concurrent setup can fill the last slot after the precheck; the
	// publication refusal maps to the same code.
	published := linuxAccountFailure(fmt.Errorf("publish account: %w", &accounts.AccountLimitError{Maximum: 128, Disabled: 32}))
	if errorCode(published) != accountLimitReachedCode {
		t.Fatalf("publication-time limit = %v", published)
	}
	var limit *accounts.AccountLimitError
	if !errors.As(published, &limit) {
		t.Fatalf("publication-time limit lost its cause: %v", published)
	}
}

// send setup for a new sender resolves the sender and checks capacity on one
// read of the catalog document.
func TestLinuxSendSetupReadsTheCatalogOnce(t *testing.T) {
	root := t.TempDir()
	paths := seedFullLinuxCatalog(t, root)
	watch, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(watch) })
	if _, err := unix.InotifyAddWatch(watch, paths.Config, unix.IN_OPEN); err != nil {
		t.Fatal(err)
	}
	response := runLinuxAccountFixtureCLI(t, root, filepath.Join(root, "no-ca.pem"), nil, []string{"fixture smtp password"}, 1,
		"send", "setup", "--from", "new@example.org", "--credential-fd", "3", "--json")
	if response.Error == nil || response.Error.Code != accountLimitReachedCode {
		t.Fatalf("send setup on a full catalog = %+v", response.Error)
	}
	opens := 0
	buffer := make([]byte, 64<<10)
	for {
		count, err := unix.Read(watch, buffer)
		if errors.Is(err, unix.EAGAIN) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		for offset := 0; offset+unix.SizeofInotifyEvent <= count; {
			event := (*unix.InotifyEvent)(unsafe.Pointer(&buffer[offset]))
			name := buffer[offset+unix.SizeofInotifyEvent : offset+unix.SizeofInotifyEvent+int(event.Len)]
			if string(bytes.TrimRight(name, "\x00")) == "accounts.json" {
				opens++
			}
			offset += unix.SizeofInotifyEvent + int(event.Len)
		}
	}
	if opens != 1 {
		t.Fatalf("send setup opened the catalog document %d times", opens)
	}
}
