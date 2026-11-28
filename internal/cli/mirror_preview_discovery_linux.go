//go:build !cgo || (!sqlite_fts5 && !fts5)

package cli

import (
	"context"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/statepaths"
)

func initialLinuxMirrorPreview(context.Context, statepaths.Paths, accounts.Account, credentials.Store, bool) string {
	return "pending"
}
