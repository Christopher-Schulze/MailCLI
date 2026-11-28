//go:build !cgo || (!sqlite_fts5 && !fts5)

package cli

import (
	"context"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
)

func initialLinuxMirrorPreview(context.Context, statepaths.Paths, accounts.Account, credentials.Store, bool) string {
	return "pending"
}

func platformResumeRestoredAccount(context.Context, statepaths.Paths, accounts.Account, int, bool) (linuxSetupOutcome, error) {
	return linuxSetupOutcome{}, &mail.OperationError{Code: "unsupported_platform", Message: "resuming a restored account requires native Linux mail storage"}
}
