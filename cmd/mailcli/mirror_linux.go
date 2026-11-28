//go:build cgo && (sqlite_fts5 || fts5)

package main

import (
	"context"

	"mailcli/internal/cli"
	"mailcli/internal/mailstore"
	"mailcli/internal/statepaths"
)

func withLinuxMirror(ctx context.Context) context.Context {
	return cli.WithLinuxMirror(ctx, func(ctx context.Context, paths statepaths.Paths, write bool) (cli.LinuxMirrorBackend, error) {
		return mailstore.OpenLinuxMirrorForCommand(ctx, paths, write)
	}, mailstore.LinuxMirrorErrorCode)
}
