package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"mailcli/internal/privatefile"
)

type DraftSourceDependencies struct {
	SourceRefs     []string
	AttachmentSums []string
}

// ErrDraftDependenciesUnreadable reports retained draft state whose source
// dependencies could not be established; callers keep every candidate.
var ErrDraftDependenciesUnreadable = errors.New("draft source dependencies are unreadable")

// draftDependencyBatchSize bounds each directory read of the dependency scan.
const draftDependencyBatchSize = 256

// ReadDraftSourceDependencies returns the references needed to keep raw mail
// reachable from locally stored drafts. It reads every draft in one pass over
// the pinned directory and leaves missing storage untouched. A changed
// directory returns privatefile.ErrChanged; any other failure except
// cancellation is wrapped in ErrDraftDependenciesUnreadable.
func ReadDraftSourceDependencies(ctx context.Context, directory string) (DraftSourceDependencies, error) {
	dependencies, err := readDraftSourceDependencies(ctx, directory)
	if err == nil || errors.Is(err, privatefile.ErrChanged) || ctx.Err() != nil {
		return dependencies, err
	}
	return dependencies, errors.Join(ErrDraftDependenciesUnreadable, err)
}

func readDraftSourceDependencies(ctx context.Context, directory string) (_ DraftSourceDependencies, resultErr error) {
	var dependencies DraftSourceDependencies
	pinned, err := privatefile.OpenDirectory(ctx, directory, false)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return dependencies, nil
	}
	if err != nil {
		return dependencies, err
	}
	defer func() { resultErr = errors.Join(resultErr, pinned.Close()) }()
	identity, err := pinned.Stat()
	if err != nil {
		return dependencies, err
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return dependencies, err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(identity, opened) {
		return dependencies, errors.Join(privatefile.ErrChanged, err)
	}
	state := &draftStorage{rootName: directory, root: root, directory: pinned}
	// A directory change makes the scan incomplete, not the store unreadable.
	changed := func(cause error) error {
		if err := verifyDraftDirectory(state, identity, true); err != nil {
			return errors.Join(privatefile.ErrChanged, err, cause)
		}
		return cause
	}
	if err := changed(nil); err != nil {
		return dependencies, err
	}
	// One linear pass over the pinned directory; the identity check between
	// batches and at the end proves the pass saw one directory state.
	for {
		if err := ctx.Err(); err != nil {
			return dependencies, err
		}
		names, err := pinned.Readdirnames(draftDependencyBatchSize)
		if err != nil && !errors.Is(err, io.EOF) {
			return dependencies, changed(fmt.Errorf("list drafts: %w", err))
		}
		for _, name := range names {
			if !strings.HasPrefix(name, "draft_") || !strings.HasSuffix(name, ".json") {
				continue
			}
			if info, inspectErr := root.Lstat(name); inspectErr == nil && info.IsDir() {
				continue
			}
			ref := strings.TrimSuffix(name, ".json")
			if !validDraftReference(ref) {
				return dependencies, changed(errors.New("cannot establish the identity of a retained draft"))
			}
			document, err := readDraftSummaryRecord[storedDraftDocument](ctx, name, state)
			if err != nil {
				if ctx.Err() != nil {
					return dependencies, err
				}
				return dependencies, changed(err)
			}
			if document.Ref != ref {
				return dependencies, changed(errors.New("draft reference does not match its file"))
			}
			if document.SourceRef != "" {
				dependencies.SourceRefs = append(dependencies.SourceRefs, document.SourceRef)
			}
			for _, attachment := range document.Attachments {
				dependencies.AttachmentSums = append(dependencies.AttachmentSums, attachment.SHA256)
			}
		}
		if err := changed(nil); err != nil {
			return dependencies, err
		}
		if len(names) == 0 || errors.Is(err, io.EOF) {
			return dependencies, nil
		}
	}
}
