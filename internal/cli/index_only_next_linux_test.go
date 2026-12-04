//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

// indexOnlyBackend serves local index passes and fails the test on any
// operation that needs the network or credentials.
type indexOnlyBackend struct {
	t       *testing.T
	pending []bool
	rebuild []bool
}

func (backend *indexOnlyBackend) RefreshSearchIndex(_ context.Context, _ statepaths.Paths, _ accounts.Account, rebuild bool) (int, bool, error) {
	backend.rebuild = append(backend.rebuild, rebuild)
	pending := backend.pending[0]
	backend.pending = backend.pending[1:]
	return 3, pending, nil
}

func (backend *indexOnlyBackend) SyncAccount(context.Context, statepaths.Paths, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.LinuxSyncMode) (mail.LinuxSyncAccountReport, error) {
	backend.t.Error("index-only sync reached a network synchronization")
	return mail.LinuxSyncAccountReport{}, errors.New("unexpected network synchronization")
}

func (backend *indexOnlyBackend) CheckAccount(context.Context, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.SyncCheckRequest) (mail.SyncCheckResult, error) {
	backend.t.Error("index-only sync reached a network check")
	return mail.SyncCheckResult{}, errors.New("unexpected network check")
}

func (backend *indexOnlyBackend) NewAccountMessages(context.Context, statepaths.Paths, *imapclient.Client, accounts.Account, transport.ImapConfig, mail.NewMessagesRequest) (mail.NewMailbox, error) {
	backend.t.Error("index-only sync reached new-message discovery")
	return mail.NewMailbox{}, errors.New("unexpected discovery")
}

func (backend *indexOnlyBackend) Close() error { return nil }

func TestLinuxIndexOnlySyncContinuesLocally(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
		ID: "44444444-4444-4444-8444-444444444444", Enabled: true, DisplayName: "Index fixture", PrimarySender: "reader@example.invalid",
		SenderAliases: []string{"reader@example.invalid"},
		IMAP: &accounts.Endpoint{Host: "imap.example.invalid", Port: 993, TLSMode: accounts.TLSImplicit,
			Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "unused-credential"},
	}, 0, nil)

	if err != nil {
		t.Fatal(err)
	}
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	backend := &indexOnlyBackend{t: t, pending: []bool{true, false}}
	ctx := WithLinuxMirror(t.Context(), func(context.Context, statepaths.Paths, bool) (LinuxMirrorBackend, error) {
		return backend, nil
	}, func(error) string { return "" }, nil)
	run := func(args ...string) envelope {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runSync(ctx, nil, args, &stdout, &stderr); code != 0 {
			t.Fatalf("sync %v exit %d: %s %s", args, code, stdout.String(), stderr.String())
		}
		var response envelope
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	pending := run("--index-only", "--rebuild-index", "--json")
	want := []string{"--index-only", "--account", accountRef, "--json"}
	if pending.Next == nil || pending.Next.Do != "check_state" || pending.Next.Command != "sync" || !slices.Equal(pending.Next.Args, want) {
		t.Fatalf("pending index pass next = %+v; want sync %v", pending.Next, want)
	}
	finished := run(pending.Next.Args...)
	if finished.Next != nil {
		t.Fatalf("finished index pass next = %+v; want none", finished.Next)
	}
	if !slices.Equal(backend.rebuild, []bool{true, false}) || len(backend.pending) != 0 {
		t.Fatalf("index passes = %v, remaining %v; want a rebuild pass and one continuation", backend.rebuild, backend.pending)
	}
}

// sync --check --mailbox and --cursor are validated before any account
// credential or network access; a role or path needs one account.
func TestLinuxSyncCheckMailboxArgumentsFailBeforeNetwork(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	var refs []string
	for _, id := range []string{"44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"} {
		profile, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), accounts.Account{
			ID: id, Enabled: true, DisplayName: "Check fixture", PrimarySender: "reader@example.invalid",
			SenderAliases: []string{"reader@example.invalid"},
			IMAP: &accounts.Endpoint{Host: "imap.example.invalid", Port: 993, TLSMode: accounts.TLSImplicit,
				Username: "reader", AuthMethod: accounts.AuthPassword, CredentialID: "unused-credential-" + id[:1]},
		}, 0, nil)

		if err != nil {
			t.Fatal(err)
		}
		ref, err := mailref.EncodeAccount(profile.ID)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	otherInbox, err := mailref.EncodeMailbox("55555555-5555-4555-8555-555555555555", []string{"INBOX"})
	if err != nil {
		t.Fatal(err)
	}
	backend := &indexOnlyBackend{t: t}
	ctx := WithLinuxMirror(t.Context(), func(context.Context, statepaths.Paths, bool) (LinuxMirrorBackend, error) {
		return backend, nil
	}, func(error) string { return "" }, nil)
	for name, args := range map[string][]string{
		"mailbox without check":     {"--mailbox", "inbox", "--json"},
		"cursor without mailbox":    {"--check", "--cursor", "AAAA", "--json"},
		"conflicting account":       {"--check", "--mailbox", otherInbox, "--account", refs[0], "--json"},
		"role across accounts":      {"--check", "--mailbox", "inbox", "--json"},
		"path across accounts":      {"--check", "--mailbox", "Archive/2020", "--cursor", "AAAA", "--json"},
		"malformed mailbox ref":     {"--check", "--mailbox", "mbx_invalid", "--json"},
		"index-only with a mailbox": {"--index-only", "--mailbox", "inbox", "--json"},
	} {
		var stdout, stderr bytes.Buffer
		code := runSync(ctx, nil, args, &stdout, &stderr)
		var response envelope
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatalf("%s: %v %s", name, err, stderr.String())
		}
		if code == 0 || response.Error == nil || response.Error.Code != "invalid_argument" {
			t.Fatalf("%s: exit %d, error %+v; want invalid_argument", name, code, response.Error)
		}
	}
}

func TestSyncCheckResumeNextActionContinuesOnlyBudgetGaps(t *testing.T) {
	through, upper := uint32(617), uint32(17000)
	row := mail.MailboxDelta{MailboxRef: "mbx_inbox", Linux: &mail.LinuxSyncMailboxReport{
		ComparedThroughUID: &through, ComparedUpperUID: &upper, ResumeCursor: "cursor",
	}}
	check := &mail.SyncCheckResult{Mailboxes: []mail.MailboxDelta{row},
		Failures: []mail.SyncCheckFailure{{Mailbox: "INBOX", Code: "uid_comparison_incomplete"}}}
	next := pendingNextAction(responseData{SyncCheck: check})
	want := []string{"--check", "--mailbox", "mbx_inbox", "--cursor", "cursor", "--json"}
	if next == nil || next.Do != "check_state" || next.Command != "sync" || !slices.Equal(next.Args, want) {
		t.Fatalf("budget-only next = %+v; want sync %v", next, want)
	}
	check.Failures = append(check.Failures, mail.SyncCheckFailure{Mailbox: "Sent", Code: "imap_unavailable"})
	if next := pendingNextAction(responseData{SyncCheck: check}); next == nil || next.Do != "ask_user" || next.Command != "" {
		t.Fatalf("a non-resumable gap was routed to a continuation: %+v", next)
	}
}
