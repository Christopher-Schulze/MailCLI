package mail

import (
	"context"
	"errors"
	"os"

	"mailcli/internal/privatefile"
)

type DraftSourceDependencies struct {
	SourceRefs     []string
	AttachmentSums []string
}

// ReadDraftSourceDependencies returns the references needed to keep raw mail
// reachable from locally stored drafts. It leaves missing storage untouched.
func ReadDraftSourceDependencies(ctx context.Context, directory string) (_ DraftSourceDependencies, resultErr error) {
	const maximumDrafts = 4096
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
	refs, err := selectDraftListRefs(ctx, root, pinned, "", maximumDrafts+1)
	if err != nil {
		return dependencies, err
	}
	if len(refs) > maximumDrafts {
		return dependencies, errors.New("cannot prove draft dependencies within the source collection limit")
	}
	for _, ref := range refs {
		if !validDraftReference(ref) {
			return dependencies, errors.New("cannot establish the identity of a retained draft")
		}
		document, err := readDraftSummaryRecord[storedDraftDocument](ctx, ref+".json", state)
		if err != nil {
			return dependencies, err
		}
		if document.Draft.Ref != ref {
			return dependencies, errors.New("draft reference does not match its file")
		}
		if document.Draft.SourceRef != "" {
			dependencies.SourceRefs = append(dependencies.SourceRefs, document.Draft.SourceRef)
		}
		for _, attachment := range document.Draft.Attachments {
			dependencies.AttachmentSums = append(dependencies.AttachmentSums, attachment.SHA256)
		}
	}
	if err := verifyDraftListDirectory(state, identity); err != nil {
		return dependencies, err
	}
	return dependencies, nil
}
