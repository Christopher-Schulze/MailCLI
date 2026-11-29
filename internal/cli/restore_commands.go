package cli

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

type restoreBeginResult struct {
	DataRoot       string `json:"data_root"`
	StoreID        string `json:"store_id"`
	ReferenceEpoch string `json:"reference_epoch"`
	State          string `json:"state"`
}

func runRestoreFamily(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runCommandFamily(ctx, service, "restore", args, stdout, stderr, nil)
}

func runRestoreBegin(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "restore.begin"
	flags := newFlagSet("restore begin", stderr)
	dataRoot := flags.String("data-root", "", "exact configured private XDG MailCLI data directory")
	storeID := flags.String("expected-store-id", "", "store ID verified against the selected backup")
	confirm := flags.Bool("confirm", false, "confirm starting recovery in the selected cold copy")
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if !*confirm {
		return failCommand(command, *jsonOutput, confirmationRequired("restore begin"), stdout, stderr)
	}
	if !filepath.IsAbs(*dataRoot) || !mailref.ValidUUID(*storeID) {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "supply the absolute copied data root and its expected store ID"}, stdout, stderr)
	}
	paths, err := statepaths.Default()
	if err != nil {
		return failCommand(command, *jsonOutput, errors.Join(statepaths.ErrRestoreMarker, err), stdout, stderr)
	}
	if filepath.Clean(*dataRoot) != paths.Data {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "the selected restore root does not match this invocation's configured XDG data directory"}, stdout, stderr)
	}
	if _, err := accounts.NewStore(paths).Load(ctx); err != nil {
		return failCommand(command, *jsonOutput, errors.Join(statepaths.ErrRestoreMarker, err), stdout, stderr)
	}
	epoch, alreadyBegun, err := paths.BeginRestore(ctx, *storeID)
	if err != nil {
		return failCommand(command, *jsonOutput, err, stdout, stderr)
	}
	state := "begun"
	if alreadyBegun {
		state = "already_begun"
	}
	result := &restoreBeginResult{DataRoot: paths.Data, StoreID: *storeID, ReferenceEpoch: epoch, State: state}
	if *jsonOutput {
		return writeSuccess(stdout, command, responseData{RestoreBegin: result})
	}
	writeFormat(stdout, "%s\t%s\t%s\n", result.State, result.ReferenceEpoch, result.DataRoot)
	return 0
}
