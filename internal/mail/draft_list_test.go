package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func createDraftListFixture(t testing.TB, count, bodyBytes int) (*Service, []string) {
	t.Helper()
	service := NewServiceWithDraftRoot(nil, filepath.Join(t.TempDir(), "drafts"))
	// The first draft goes through the real creation path; every further draft
	// copies its immutable record bytes under a fresh reference, which skips
	// two full-device flushes per draft. Listing still reads every record.
	template, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
		To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Listed", Body: strings.Repeat("x", bodyBytes),
	}})
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(filepath.Join(service.draftRoot, template.Ref+".json"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(service.draftRoot, template.Ref+".json"))
	if err != nil {
		t.Fatal(err)
	}
	refs := []string{template.Ref}
	for len(refs) < count {
		ref, err := newDraftReference()
		if err != nil {
			t.Fatal(err)
		}
		copied := bytes.ReplaceAll(record, []byte(template.Ref), []byte(ref))
		if err := os.WriteFile(filepath.Join(service.draftRoot, ref+".json"), copied, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(service.draftRoot, ref+".lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return service, refs
}

func TestDraftListPagesCoverLargeDirectoryExactly(t *testing.T) {
	service, refs := createDraftListFixture(t, 2049, 32)
	readLocks := func() map[string]os.FileInfo {
		entries, err := os.ReadDir(service.draftRoot)
		if err != nil {
			t.Fatal(err)
		}
		locks := make(map[string]os.FileInfo, len(refs))
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".lock") {
				continue
			}
			path := filepath.Join(service.draftRoot, entry.Name())
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 0 ||
				!ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
				t.Fatalf("lock %s is not an empty private regular file: %v", path, info)
			}
			locks[path] = info
		}
		return locks
	}
	beforeLocks := readLocks()
	if len(beforeLocks) != len(refs) {
		t.Fatalf("fixture locks = %d, want %d", len(beforeLocks), len(refs))
	}
	for _, ref := range refs {
		path, err := draftLockPath(service.draftRoot, ref)
		if err != nil {
			t.Fatal(err)
		}
		if beforeLocks[path] == nil {
			t.Fatalf("fixture lock missing: %s", path)
		}
	}
	var observed []string
	request := ListDraftsRequest{}
	var revision string
	for number := 0; ; number++ {
		page, err := service.ListDrafts(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		wantLimit := request.Limit
		if wantLimit == 0 {
			wantLimit = DefaultDraftListLimit
		}
		if page.Pagination.Limit != wantLimit || len(page.Drafts) != min(wantLimit, len(refs)-len(observed)) {
			t.Fatalf("page %d count=%d, limit=%d, observed=%d", number, len(page.Drafts), page.Pagination.Limit, len(observed))
		}
		if number == 0 {
			revision = page.Pagination.Revision
		}
		if revision == "" || page.Pagination.Revision != revision {
			t.Fatalf("unchanged collection revision changed on page %d", number)
		}
		for _, draft := range page.Drafts {
			if draft.Subject != "Listed" || draft.StateError != "" {
				t.Fatalf("unexpected summary: %+v", draft)
			}
			observed = append(observed, draft.Ref)
		}
		if page.Pagination.NextCursor == "" {
			break
		}
		if len(observed) >= len(refs) || page.Pagination.NextCursor == request.Cursor {
			t.Fatal("continuation did not advance or points beyond the final entry")
		}
		request = ListDraftsRequest{Limit: MaximumDraftListLimit, Cursor: page.Pagination.NextCursor}
		if number%2 == 0 {
			request.Limit = 37
		}
	}
	if !slices.Equal(observed, refs) {
		t.Fatalf("pagination lost, repeated, or reordered records: got %d, want %d", len(observed), len(refs))
	}
	afterLocks := readLocks()
	if len(afterLocks) != len(beforeLocks) {
		t.Fatalf("listing changed lock count: got %d, want %d", len(afterLocks), len(beforeLocks))
	}
	for path, before := range beforeLocks {
		after := afterLocks[path]
		if after == nil || !os.SameFile(before, after) || before.Mode() != after.Mode() ||
			!before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() {
			t.Fatalf("listing changed retained lock %s: before=%v, after=%v", path, before, after)
		}
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		opened, statErr := file.Stat()
		if statErr != nil || !os.SameFile(before, opened) {
			t.Fatalf("retained lock %s changed while opening: %v", path, errors.Join(statErr, file.Close()))
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("listing left lock %s held: %v", path, errors.Join(err, file.Close()))
		}
		if err := errors.Join(syscall.Flock(int(file.Fd()), syscall.LOCK_UN), file.Close()); err != nil {
			t.Fatalf("release retained lock probe %s: %v", path, err)
		}
	}
}

func TestDraftListRejectsInvalidRequestsBeforeCreatingStorage(t *testing.T) {
	for _, test := range []struct {
		name    string
		request ListDraftsRequest
		code    string
	}{
		{"negative limit", ListDraftsRequest{Limit: -1}, "invalid_argument"},
		{"excessive limit", ListDraftsRequest{Limit: 201}, "invalid_argument"},
		{"malformed cursor", ListDraftsRequest{Cursor: "wrong cursor"}, "invalid_cursor"},
		{"oversized cursor", ListDraftsRequest{Cursor: strings.Repeat("x", 513)}, "invalid_cursor"},
		{"wrong version", ListDraftsRequest{Cursor: base64.RawURLEncoding.EncodeToString([]byte("dl3\n" + strings.Repeat("a", 64) + "\ndraft_test"))}, "invalid_cursor"},
		{"path cursor", ListDraftsRequest{Cursor: base64.RawURLEncoding.EncodeToString([]byte("dl2\n" + strings.Repeat("a", 64) + "\ndraft_../test"))}, "invalid_cursor"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "absent")
			service := NewServiceWithDraftRoot(nil, root)
			page, err := service.ListDrafts(context.Background(), test.request)
			if errorCode(err) != test.code || len(page.Drafts) != 0 {
				t.Fatalf("page=%+v, error=%v", page, err)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid request touched storage: %v", err)
			}
		})
	}
}

func TestDraftListCursorAcrossCollectionChanges(t *testing.T) {
	for _, mutation := range []string{"create", "update", "discard", "claim", "root replacement", "other root"} {
		t.Run(mutation, func(t *testing.T) {
			service, refs := createDraftListFixture(t, 3, 32)
			first, err := service.ListDrafts(context.Background(), ListDraftsRequest{Limit: 1})
			if err != nil || first.Pagination.NextCursor == "" {
				t.Fatalf("first page=%+v, error=%v", first, err)
			}
			draft, err := service.GetDraftContext(context.Background(), refs[0])
			if err != nil {
				t.Fatal(err)
			}
			switch mutation {
			case "create":
				_, err = service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{To: draft.To, Body: "added"}})
			case "update":
				_, err = service.UpdateDraftContext(context.Background(), UpdateDraftRequest{Ref: draft.Ref, ExpectedRevision: draft.Revision, Input: DraftInput{To: draft.To, Body: "changed"}})
			case "discard":
				err = service.DiscardDraftContext(context.Background(), draft.Ref)
			case "claim":
				_, err = beginSendAttempt(sendAttemptOptions{Root: service.draftRoot, Ref: draft.Ref})
			case "root replacement":
				var original os.FileInfo
				original, err = os.Stat(service.draftRoot)
				if err == nil {
					err = os.Rename(service.draftRoot, service.draftRoot+"-retained")
				}
				if err == nil {
					err = os.Mkdir(service.draftRoot, 0o700)
				}
				if err == nil {
					err = os.Chtimes(service.draftRoot, original.ModTime(), original.ModTime())
				}
			case "other root":
				service, _ = createDraftListFixture(t, 3, 32)
			}
			if err != nil {
				t.Fatal(err)
			}
			page, err := service.ListDrafts(context.Background(), ListDraftsRequest{Cursor: first.Pagination.NextCursor})
			if mutation == "root replacement" || mutation == "other root" {
				if errorCode(err) != "invalid_cursor" || len(page.Drafts) != 0 || page.Pagination.NextCursor != "" {
					t.Fatalf("changed directory accepted: page=%+v, error=%v", page, err)
				}
				return
			}
			if err != nil || len(page.Drafts) == 0 || page.Drafts[0].Ref <= first.Drafts[0].Ref {
				t.Fatalf("membership change rejected the cursor: page=%+v, error=%v", page, err)
			}
		})
	}
}

// Context checks provide a deterministic IO-boundary trigger while using the
// real cancellation state and real filesystem operations underneath.
type draftListBoundaryContext struct {
	context.Context
	checks  int
	trigger int
	action  func()
	caller  string
}

func (c *draftListBoundaryContext) Err() error {
	c.checks++
	if c.checks == c.trigger {
		pc, _, _, ok := runtime.Caller(1)
		if ok {
			c.caller = runtime.FuncForPC(pc).Name()
		}
		c.action()
	}
	return c.Context.Err()
}

func TestDraftListCancelsAndSkipsConcurrentRemovals(t *testing.T) {
	for _, test := range []struct {
		name    string
		trigger int
		change  bool
	}{
		{"cancel before IO", 1, false},
		{"cancel during directory scan", 3, false},
		{"cancel during record reads", 7, false},
		{"change during directory scan", 3, true},
		{"change during record reads", 7, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, refs := createDraftListFixture(t, 3, 8*1024)
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &draftListBoundaryContext{Context: base, trigger: test.trigger, action: cancel}
			if test.change {
				ctx.action = func() {
					if err := os.Rename(filepath.Join(service.draftRoot, refs[0]+".json"), filepath.Join(service.draftRoot, "retained.json")); err != nil {
						t.Fatal(err)
					}
				}
			}
			started := time.Now()
			page, err := service.ListDrafts(ctx, ListDraftsRequest{Limit: 2})
			phase := ""
			switch test.trigger {
			case 1:
				phase = "draftContextError"
			case 3:
				phase = "selectDraftListRefs"
			case 7:
				phase = "contextReader.Read"
			}
			if !strings.HasSuffix(ctx.caller, phase) {
				t.Fatalf("trigger %d interrupted %s, expected %s", test.trigger, ctx.caller, phase)
			}
			if test.change {
				// A draft removed during the pass is skipped; the page succeeds.
				if ctx.checks < test.trigger || err != nil || len(page.Drafts) == 0 {
					t.Fatalf("checks=%d, page=%+v, error=%v, want a page without the removed draft", ctx.checks, page, err)
				}
				for _, draft := range page.Drafts {
					if draft.Ref == refs[0] || draft.StateError != "" {
						t.Fatalf("removed draft reported: %+v", draft)
					}
				}
			} else if ctx.checks < test.trigger || errorCode(err) != "draft_operation_canceled" || len(page.Drafts) != 0 {
				t.Fatalf("checks=%d, page=%+v, error=%v, want draft_operation_canceled", ctx.checks, page, err)
			}
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Fatalf("bounded interrupted page took %s", elapsed)
			}
		})
	}
}

func TestDraftListKeepsUnreadableAndMalformedRecordsVisible(t *testing.T) {
	service, refs := createDraftListFixture(t, 1, 1024*1024)
	for index, content := range []string{`{"body":"confidential\q"}`, `{"subject":"confidential","to":"wrong type"}`} {
		ref := fmt.Sprintf("draft_%024d", index)
		if err := os.WriteFile(filepath.Join(service.draftRoot, ref+".json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
	}
	fifoRef := "draft_000000000000000000000002"
	if err := syscall.Mkfifo(filepath.Join(service.draftRoot, fifoRef+".json"), 0o600); err != nil {
		t.Fatal(err)
	}
	refs = append(refs, fifoRef)
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	if err != nil || len(page.Drafts) != len(refs) {
		t.Fatalf("page=%+v, error=%v", page, err)
	}
	errorsFound := 0
	for _, draft := range page.Drafts {
		if draft.StateError != "" {
			errorsFound++
		} else if draft.Ref != refs[0] || draft.Subject != "Listed" {
			t.Fatalf("incorrect intact draft summary: %+v", draft)
		}
	}
	payload, err := json.Marshal(page)
	if err != nil || errorsFound != 3 || strings.Contains(string(payload), "confidential") || strings.Contains(string(payload), `"body":`) {
		t.Fatalf("state errors=%d, serialization error=%v, output=%s", errorsFound, err, payload)
	}
}

func TestDraftPruneCollectsEveryPageBeforeMutating(t *testing.T) {
	service, refs := createDraftListFixture(t, MaximumDraftListLimit+1, 8)
	for _, ref := range refs {
		ageDraftFile(t, service.draftRoot, ref, 40)
	}
	result, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 30 * 24 * time.Hour, Confirm: true})
	if err != nil || !slices.Equal(result.Removed, refs) || len(result.Candidates) != len(refs) {
		t.Fatalf("pruned=%d, candidates=%d, want=%d, error=%v", len(result.Removed), len(result.Candidates), len(refs), err)
	}
	page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
	if err != nil || len(page.Drafts) != 0 || page.Drafts == nil {
		t.Fatalf("empty page=%+v, error=%v", page, err)
	}
}

func BenchmarkDraftListPage(b *testing.B) {
	for _, count := range []int{1, 2049} {
		service, _ := createDraftListFixture(b, count, 32)
		b.Run(fmt.Sprintf("records-%d", count), func(b *testing.B) {
			request := ListDraftsRequest{Limit: 25}
			page, err := service.ListDrafts(context.Background(), request)
			if err != nil {
				b.Fatal(err)
			}
			output, err := json.Marshal(page)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.ReportMetric(float64(len(output)), "output_B/op")
			b.ReportMetric(float64(len(page.Drafts)), "records/op")
			for range b.N {
				page, err := service.ListDrafts(context.Background(), request)
				if err != nil || len(page.Drafts) != min(count, request.Limit) {
					b.Fatalf("page count=%d, error=%v", len(page.Drafts), err)
				}
			}
		})
	}
}

func TestReadOnlyDraftOperationsDoNotCreateTheDraftDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	for _, service := range []*Service{
		NewServiceWithDraftRoot(nil, filepath.Join(t.TempDir(), "drafts")),
		NewServiceWithDraftRoot(nil, ""),
	} {
		root := service.draftRoot
		if root == "" {
			var err error
			if root, err = defaultDraftRoot(); err != nil {
				t.Fatal(err)
			}
		}
		absent := func(step string) {
			t.Helper()
			if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s created the draft directory %s: %v", step, root, err)
			}
		}
		page, err := service.ListDrafts(context.Background(), ListDraftsRequest{})
		if err != nil || len(page.Drafts) != 0 || page.Drafts == nil || page.Pagination.NextCursor != "" {
			t.Fatalf("ListDrafts(missing root) = %+v, %v", page, err)
		}
		absent("drafts list")
		ref := "draft_000000000000000000000000"
		if _, err := service.GetDraftContext(context.Background(), ref); errorCode(err) != "not_found" {
			t.Fatalf("GetDraftContext(missing root) error = %v", err)
		}
		absent("drafts inspect")
		if _, err := service.GetDraftForEdit(context.Background(), ref); errorCode(err) != "not_found" {
			t.Fatalf("GetDraftForEdit(missing root) error = %v", err)
		}
		if _, err := service.GetSendReceipt(context.Background(), ref); errorCode(err) != "not_found" {
			t.Fatalf("GetSendReceipt(missing root) error = %v", err)
		}
		if _, err := service.GetSendReceipt(context.Background(), "../receipt"); errorCode(err) != "invalid_argument" {
			t.Fatalf("GetSendReceipt(missing root, malformed ref) error = %v", err)
		}
		if _, err := service.ReconcileDraft(context.Background(), ref); errorCode(err) != "not_found" {
			t.Fatalf("ReconcileDraft(missing root) error = %v", err)
		}
		absent("drafts reconcile")
		dryRun, err := service.PruneDraftsContext(context.Background(), PruneDraftsRequest{OlderThan: 48 * time.Hour})
		if err != nil || !dryRun.DryRun || dryRun.Stable == nil || !*dryRun.Stable || len(dryRun.Candidates) != 0 || len(dryRun.Removed) != 0 {
			t.Fatalf("PruneDraftsContext(missing root, dry run) = %+v, %v", dryRun, err)
		}
		absent("drafts prune dry run")
		if _, err := service.CreateDraftContext(context.Background(), CreateDraftRequest{Input: DraftInput{
			To: []Recipient{{Address: "recipient@example.com"}}, Subject: "Created", Body: "Body",
		}}); err != nil {
			t.Fatalf("CreateDraft() error = %v", err)
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("write path draft directory = %v, %v", info, err)
		}
	}
}
