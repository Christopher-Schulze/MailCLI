//go:build !linux || !cgo || (!sqlite_fts5 && !fts5)

package cli

import (
	"context"
	"flag"
	"io"

	"mailcli/internal/mail"
)

const (
	linuxMirrorAvailable    = false
	platformSyncDescription = "Sync Mail.app; --check observes IMAP"
	platformSyncCheckHelp   = "check server vs local message counts over IMAP without launching Mail.app"
)

func parseReadFlags(ctx context.Context, flags *flag.FlagSet, args []string, _ *bool, stdout, stderr io.Writer) (context.Context, int) {
	return ctx, parseFlags(flags, args, stdout, stderr)
}

func platformSync(ctx context.Context, service *mail.Service, accountRef string, _ mirrorCommandOptions) (mail.SyncResult, error) {
	return service.Sync(ctx, accountRef)
}

func platformSyncCheck(ctx context.Context, service *mail.Service, accountRef string, _ mirrorCommandOptions) (mail.SyncCheckResult, error) {
	return service.SyncCheck(ctx, accountRef)
}

func platformNewMessages(ctx context.Context, service *mail.Service, request mail.NewMessagesRequest, _ mirrorCommandOptions) (mail.NewMessagesResult, error) {
	return service.NewMessages(ctx, request)
}
