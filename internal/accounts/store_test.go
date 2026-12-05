package accounts

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func testPaths(t *testing.T) statepaths.Paths {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths, err := statepaths.Resolve(home, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func testProfile(t *testing.T) Account {
	t.Helper()
	id, err := mailref.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	imap := Endpoint{Host: "Imap.Example.org", Port: 993, TLSMode: TLSImplicit, Username: "receive", AuthMethod: AuthPassword, CredentialID: id + "-receive"}
	smtp := Endpoint{Host: "Smtp.Example.org", Port: 587, TLSMode: TLSStart, Username: "submit", AuthMethod: AuthPassword, CredentialID: id + "-submit"}
	return Account{ID: id, Enabled: true, DisplayName: "Test account", PrimarySender: "sender@example.org", SenderAliases: []string{"sender@example.org"}, IMAP: &imap, SMTP: &smtp}
}

func TestLinuxProfilesPersistAndBindStore(t *testing.T) {
	ctx := context.Background()
	paths := testPaths(t)
	store := NewStore(paths)
	empty, err := store.Load(ctx)
	if err != nil || len(empty.Accounts) != 0 || empty.Revision != 0 || empty.StoreID != "" {
		t.Fatalf("empty catalog: %+v, error=%v", empty, err)
	}
	for _, root := range []string{paths.Config, paths.Data, paths.State, paths.Cache} {
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reading created %s: %v", root, err)
		}
	}
	initial := testProfile(t)
	profile, err := store.Upsert(ctx, initial, 0)
	if err != nil || profile.ID != initial.ID || profile.Revision != 1 || profile.IMAP.Host != "imap.example.org" || profile.SMTP.Username != "submit" {
		t.Fatalf("create: %+v, error=%v", profile, err)
	}
	reopened := NewStore(paths)
	catalog, err := reopened.Load(ctx)
	if err != nil || len(catalog.Accounts) != 1 || !mailref.ValidUUID(catalog.StoreID) || catalog.Revision != 1 {
		t.Fatalf("reopen: %+v, error=%v", catalog, err)
	}
	if id, err := paths.ReadStoreID(ctx); err != nil || id != catalog.StoreID {
		t.Fatalf("store identity: %s, error=%v", id, err)
	}
	mismatchedPaths := paths
	mismatchedPaths.Data = testPaths(t).Data
	wrong := NewStore(mismatchedPaths)
	if _, err := wrong.Load(ctx); !errors.Is(err, ErrDifferentStore) {
		t.Fatalf("wrong store load: %v", err)
	}
	if _, err := wrong.Upsert(ctx, profile, profile.Revision); !errors.Is(err, ErrDifferentStore) {
		t.Fatalf("wrong store update: %v", err)
	}
	if _, err := os.Stat(mismatchedPaths.Data); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrong store update initialized data root: %v", err)
	}
	profile.DisplayName = "Renamed"
	profile.SMTP = nil
	updated, err := reopened.Upsert(ctx, profile, profile.Revision)
	if err != nil || updated.ID != profile.ID || updated.Revision != 2 || updated.SMTP != nil {
		t.Fatalf("update: %+v, error=%v", updated, err)
	}
	if err := reopened.Remove(ctx, profile.ID, profile.Revision); !errors.Is(err, ErrProfileConflict) {
		t.Fatalf("stale removal: %v", err)
	}
	if err := reopened.Remove(ctx, updated.ID, updated.Revision); err != nil {
		t.Fatal(err)
	}
	empty, err = reopened.Load(ctx)
	if err != nil || len(empty.Accounts) != 0 || empty.StoreID != catalog.StoreID || empty.Revision != 3 {
		t.Fatalf("removed catalog: %+v, error=%v", empty, err)
	}
}

// A shared snapshot serves unchanged bytes without a new decode, still checks
// the store binding on every call, and picks up a changed document at once.
func TestLinuxCatalogSnapshotSharesUnchangedCatalog(t *testing.T) {
	ctx := context.Background()
	paths := testPaths(t)
	store := NewStore(paths)
	profile, err := store.Upsert(ctx, testProfile(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot CatalogSnapshot
	first, err := store.LoadShared(ctx, &snapshot)
	if err != nil || len(first.Accounts) != 1 || first.Revision != 1 {
		t.Fatalf("first shared load: %+v, %v", first, err)
	}
	first.Accounts[0].DisplayName = "caller change"
	second, err := store.LoadShared(ctx, &snapshot)
	if err != nil || second.Accounts[0].DisplayName != "Test account" {
		t.Fatalf("a caller's change reached the shared catalog: %+v, %v", second, err)
	}
	mismatched := paths
	mismatched.Data = testPaths(t).Data
	if foreign, err := NewStore(mismatched).LoadShared(ctx, &snapshot); !errors.Is(err, ErrDifferentStore) || foreign.Accounts != nil || foreign.StoreID != "" {
		t.Fatalf("cached catalog skipped the store binding or returned it anyway: %+v, %v", foreign, err)
	}
	profile.DisplayName = "Renamed"
	if _, err := store.Upsert(ctx, profile, profile.Revision); err != nil {
		t.Fatal(err)
	}
	changed, err := store.LoadShared(ctx, &snapshot)
	if err != nil || changed.Revision != 2 || changed.Accounts[0].DisplayName != "Renamed" {
		t.Fatalf("changed catalog: %+v, %v", changed, err)
	}
}

func TestLinuxProfileConflictAndSenderScope(t *testing.T) {
	ctx := context.Background()
	paths := testPaths(t)
	store := NewStore(paths)
	left, err := store.Upsert(ctx, testProfile(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	right, err := store.Upsert(ctx, testProfile(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doc.ResolveSender(left.PrimarySender, ""); !errors.Is(err, ErrAmbiguousSender) {
		t.Fatalf("implicit sender: %v", err)
	}
	if match, err := doc.ResolveSender(right.PrimarySender, right.ID); err != nil || match.ID != right.ID {
		t.Fatalf("explicit sender: %+v, error=%v", match, err)
	}
	var workers sync.WaitGroup
	outcomes := make(chan error, 2)
	for _, label := range []string{"first", "second"} {
		workers.Go(func() {
			input := left
			input.DisplayName = label
			_, err := NewStore(paths).Upsert(ctx, input, left.Revision)
			outcomes <- err
		})
	}
	workers.Wait()
	close(outcomes)
	successes := 0
	for err := range outcomes {
		if err == nil {
			successes++
		} else if !errors.Is(err, ErrProfileConflict) {
			t.Fatal(err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful competing writers=%d, want one", successes)
	}
	doc, err = store.Load(ctx)
	if err != nil || len(doc.Accounts) != 2 || doc.Revision != 3 || doc.Accounts[0].Revision != 2 {
		t.Fatalf("concurrent update: %+v, error=%v", doc, err)
	}
}

func TestLinuxProfilesRejectMalformedOrUnsafeAccountData(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(string) string
	}{
		{"duplicate", func(s string) string { return strings.Replace(s, `"revision":1`, `"revision":1,"revi\u0073ion":1`, 1) }},
		{"wrong case", func(s string) string { return strings.Replace(s, `"revision":1`, `"Revision":1`, 1) }},
		{"extra object", func(s string) string { return s + "{}" }},
		{"unknown field", func(s string) string { return `{"password":"marker",` + s[1:] }},
		{"future version", func(s string) string { return strings.Replace(s, `"schema_version":1`, `"schema_version":2`, 1) }},
		{"malformed Unicode", func(s string) string { return strings.Replace(s, "Test account", `\ud800`, 1) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			paths := testPaths(t)
			store := NewStore(paths)
			profile, err := store.Upsert(ctx, testProfile(t), 0)
			if err != nil {
				t.Fatal(err)
			}
			catalog, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(&catalog)
			if err != nil {
				t.Fatal(err)
			}
			malformed := test.change(string(encoded))
			target := filepath.Join(paths.Config, catalogFilename)
			if malformed == string(encoded) {
				t.Fatal("fixture did not change")
			}
			if err := os.WriteFile(target, []byte(malformed), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Upsert(ctx, profile, profile.Revision); !errors.Is(err, ErrInvalidProfile) || strings.Contains(err.Error(), "marker") {
				t.Fatalf("malformed account: %v", err)
			}
			retained, err := os.ReadFile(target)
			if err != nil || string(retained) != malformed {
				t.Fatalf("invalid catalog was replaced, error=%v", err)
			}
		})
	}
}

// A full catalog refuses a new profile with the limit and disabled count,
// while existing profiles remain updatable.
func TestLinuxCatalogLimitCountsDisabledProfiles(t *testing.T) {
	ctx := t.Context()
	store := NewStore(testPaths(t))
	var last Account
	for index := range maximumAccounts {
		profile := testProfile(t)
		profile.Enabled = index%4 != 0
		saved, err := store.Upsert(ctx, profile, 0)
		if err != nil {
			t.Fatalf("profile %d: %v", index, err)
		}
		last = saved
	}
	catalog, err := store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var limit *AccountLimitError
	if err := catalog.CheckNewAccountCapacity(); !errors.As(err, &limit) || limit.Maximum != maximumAccounts || limit.Disabled != maximumAccounts/4 {
		t.Fatalf("capacity = %v", err)
	}
	if _, err := store.Upsert(ctx, testProfile(t), 0); !errors.As(err, &limit) || limit.Disabled != maximumAccounts/4 ||
		!strings.Contains(err.Error(), "disabled profiles count toward the limit") {
		t.Fatalf("new profile on a full catalog: %v", err)
	}
	last.DisplayName = "Still editable"
	if updated, err := store.Upsert(ctx, last, last.Revision); err != nil || updated.DisplayName != "Still editable" {
		t.Fatalf("update on a full catalog: %+v, %v", updated, err)
	}
}
