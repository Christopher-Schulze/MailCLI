package mail

import (
	"context"
	"errors"
	"io"
	"os"

	"mailcli/internal/privatefile"
)

type DraftSourceDependencies struct {
	SourceRefs     []string
	AttachmentSums []string
}

// ErrDraftDependenciesUnreadable reports retained draft state whose source
// dependencies could not be established; callers keep every candidate.
var ErrDraftDependenciesUnreadable = errors.New("draft source dependencies are unreadable")

// draftDependencyPageSize bounds each keyset page of draft references.
const draftDependencyPageSize = 512

// ReadDraftSourceDependencies returns the references needed to keep raw mail
// reachable from locally stored drafts. It reads every draft in keyset pages
// over the pinned directory and leaves missing storage untouched. A changed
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
	if err := verifyDraftListDirectory(state, identity); err != nil {
		return dependencies, err
	}
	for after := ""; ; {
		if _, err := pinned.Seek(0, io.SeekStart); err != nil {
			return dependencies, err
		}
		refs, err := selectDraftListRefs(ctx, root, pinned, after, draftDependencyPageSize)
		if err != nil {
			return dependencies, err
		}
		for _, ref := range refs {
			if !validDraftReference(ref) {
				return dependencies, errors.New("cannot establish the identity of a retained draft")
			}
			document, err := readDraftSummaryRecord[storedDraftDocument](ctx, ref+".json", state)
			if err != nil {
				return dependencies, err
			}
			if document.Ref != ref {
				return dependencies, errors.New("draft reference does not match its file")
			}
			if document.SourceRef != "" {
				dependencies.SourceRefs = append(dependencies.SourceRefs, document.SourceRef)
			}
			for _, attachment := range document.Attachments {
				dependencies.AttachmentSums = append(dependencies.AttachmentSums, attachment.SHA256)
			}
		}
		if len(refs) < draftDependencyPageSize {
			break
		}
		after = refs[len(refs)-1]
	}
	if err := verifyDraftListDirectory(state, identity); err != nil {
		return dependencies, err
	}
	return dependencies, nil
}
