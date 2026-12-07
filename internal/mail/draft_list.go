package mail

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"
)

const (
	DefaultDraftListLimit = DefaultPageLimit
	MaximumDraftListLimit = MaximumPageLimit
)

type ListDraftsRequest struct {
	Limit  int
	Cursor string
}

type DraftPagination struct {
	Limit      int    `json:"limit"`
	Revision   string `json:"revision"`
	NextCursor string `json:"next_cursor,omitempty"`
}

type DraftPage struct {
	Drafts     []DraftSummary  `json:"drafts"`
	Pagination DraftPagination `json:"page"`
}

// ListDrafts returns one reference-ordered page. Continuation is bound to the
// draft directory's identity (path, device and inode) and resumes strictly
// after the last returned reference, so drafts changing in parallel never
// invalidate it: a draft created during paging may or may not appear, a draft
// removed during paging is skipped, and none is returned twice. Each request
// traverses the directory once in bounded chunks, retains only its page
// references and decodes those records; no snapshot is retained.
func (s *Service) ListDrafts(ctx context.Context, request ListDraftsRequest) (result DraftPage, resultErr error) {
	if err := draftContextError(ctx, "list"); err != nil {
		return DraftPage{}, err
	}
	if request.Limit == 0 {
		request.Limit = DefaultDraftListLimit
	}
	if request.Limit < 1 || request.Limit > MaximumDraftListLimit {
		return DraftPage{}, validationError("draft list limit must be between 1 and 200")
	}
	revision, after, err := decodeDraftListCursor(request.Cursor)
	if err != nil {
		return DraftPage{}, err
	}
	root, present, err := s.resolveExistingDraftRoot(ctx)
	if err != nil {
		return DraftPage{}, err
	}
	if !present {
		// Listing never creates the directory; a continuation into a directory
		// that disappeared is a changed listing.
		if request.Cursor != "" {
			return DraftPage{}, draftListChangedError()
		}
		return DraftPage{Drafts: []DraftSummary{}, Pagination: DraftPagination{Limit: request.Limit}}, nil
	}
	pinned, err := os.OpenRoot(root)
	if err != nil {
		return DraftPage{}, fmt.Errorf("open draft directory: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, pinned.Close()) }()
	directory, err := pinned.Open(".")
	if err != nil {
		return DraftPage{}, fmt.Errorf("open draft listing: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, directory.Close()) }()
	state := &draftStorage{rootName: root, root: pinned, directory: directory}
	result, err = readDraftPage(ctx, state, request.Limit, revision, after)
	return result, classifyDraftContextError(ctx, err, "list")
}

func readDraftPage(ctx context.Context, state *draftStorage, limit int, revision, after string) (DraftPage, error) {
	identity, err := state.directory.Stat()
	if err != nil {
		return DraftPage{}, fmt.Errorf("inspect draft directory: %w", err)
	}
	currentRevision, err := draftListIdentity(state.rootName, identity)
	if err != nil {
		return DraftPage{}, err
	}
	if revision != "" && revision != currentRevision {
		return DraftPage{}, draftListChangedError()
	}
	if err := verifyDraftListRoot(state, identity); err != nil {
		return DraftPage{}, err
	}
	refs, err := selectDraftListRefs(ctx, state.root, state.directory, after, limit+1)
	if err != nil {
		return DraftPage{}, err
	}
	page := DraftPage{Drafts: make([]DraftSummary, 0, min(limit, len(refs))), Pagination: DraftPagination{Limit: limit, Revision: currentRevision}}
	if len(refs) > limit {
		refs = refs[:limit]
		page.Pagination.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(draftListCursorVersion + currentRevision + "\n" + refs[len(refs)-1]))
	}
	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return DraftPage{}, err
		}
		draft, err := readDraftSummary(ctx, ref, state)
		if err != nil {
			if _, statErr := state.lstat(ref + ".json"); os.IsNotExist(statErr) {
				continue // Removed during paging.
			}
			draft = DraftSummary{Ref: ref, StateError: err.Error()}
		}
		page.Drafts = append(page.Drafts, draft)
	}
	if err := ctx.Err(); err != nil {
		return DraftPage{}, err
	}
	if err := verifyDraftListRoot(state, identity); err != nil {
		return DraftPage{}, err
	}
	return page, nil
}

func selectDraftListRefs(ctx context.Context, root *os.Root, directory *os.File, after string, limit int) ([]string, error) {
	refs := make([]string, 0, limit)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := directory.Readdirnames(256)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("list drafts: %w", err)
		}
		for _, name := range names {
			if !strings.HasPrefix(name, "draft_") || !strings.HasSuffix(name, ".json") {
				continue
			}
			ref := strings.TrimSuffix(name, ".json")
			if ref <= after || len(refs) == limit && (limit == 0 || ref >= refs[limit-1]) {
				continue
			}
			// Only candidates need type metadata. Keep unreadable records visible
			// for the authoritative summary read to report their state error.
			if info, inspectErr := root.Lstat(name); inspectErr == nil && info.IsDir() {
				continue
			}
			index := sort.SearchStrings(refs, ref)
			if index == limit {
				continue
			}
			if len(refs) < limit {
				refs = append(refs, "")
			}
			copy(refs[index+1:], refs[index:len(refs)-1])
			refs[index] = ref
		}
		if errors.Is(err, io.EOF) {
			return refs, nil
		}
	}
}

func draftListRevision(root string, identity os.FileInfo) (string, error) {
	stat, ok := identity.Sys().(*syscall.Stat_t)
	if !ok || !identity.IsDir() {
		return "", errors.New("draft directory identity is unavailable")
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d:%d:%d", root, stat.Dev, stat.Ino, identity.ModTime().UnixNano()))
	return fmt.Sprintf("%x", digest), nil
}

// draftListCursorVersion prefixes every draft list cursor. Cursors of the
// earlier mtime-bound format (dl1) are rejected as invalid.
const draftListCursorVersion = "dl2\n"

// draftListIdentity binds draft list pagination to the directory's path,
// device and inode. Unlike draftListRevision it ignores the modification time,
// so membership changes keep a cursor valid while a replaced or different
// directory still rejects it.
func draftListIdentity(root string, identity os.FileInfo) (string, error) {
	stat, ok := identity.Sys().(*syscall.Stat_t)
	if !ok || !identity.IsDir() {
		return "", errors.New("draft directory identity is unavailable")
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "draft-list-v2\x00%s\x00%d:%d", root, stat.Dev, stat.Ino))
	return fmt.Sprintf("%x", digest), nil
}

// verifyDraftListRoot requires that the pinned directory is still the one the
// configured path names; membership changes inside it are allowed.
func verifyDraftListRoot(state *draftStorage, expected os.FileInfo) error {
	return verifyDraftDirectory(state, expected, false)
}

// verifyDraftDirectory requires that the pinned directory is still the one the
// configured path names and, when unchanged is set, that its modification time
// is unchanged, proving that one pass saw a single directory state.
func verifyDraftDirectory(state *draftStorage, expected os.FileInfo, unchanged bool) error {
	for _, path := range []string{"", state.rootName} {
		var current os.FileInfo
		var err error
		if path == "" {
			current, err = state.directory.Stat()
		} else {
			current, err = os.Stat(path)
		}
		if err != nil || !os.SameFile(expected, current) || unchanged && !expected.ModTime().Equal(current.ModTime()) {
			return draftListChangedError()
		}
	}
	return nil
}

func decodeDraftListCursor(cursor string) (string, string, error) {
	if cursor == "" {
		return "", "", nil
	}
	invalid := &ValidationError{Code: "invalid_cursor", Message: "invalid draft list cursor; restart drafts list without --cursor", Flag: "--cursor"}
	if len(cursor) > 512 {
		return "", "", invalid
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil || !strings.HasPrefix(string(payload), draftListCursorVersion) {
		return "", "", invalid
	}
	revision, after, ok := strings.Cut(string(payload[len(draftListCursorVersion):]), "\n")
	if !ok || len(revision) != 64 || strings.Trim(revision, "0123456789abcdef") != "" ||
		!strings.HasPrefix(after, "draft_") || len(after) > 250 || strings.ContainsAny(after, "/\\\x00") {
		return "", "", invalid
	}
	return revision, after, nil
}

func draftListChangedError() error {
	return &OperationError{Code: "invalid_cursor", Message: "draft directory changed during pagination; restart drafts list without --cursor", Flag: "--cursor"}
}
