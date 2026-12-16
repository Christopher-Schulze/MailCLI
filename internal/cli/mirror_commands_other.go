//go:build !linux || !cgo || (!sqlite_fts5 && !fts5)

package cli

import (
	"context"
	"flag"
	"io"
	"slices"

	"mailcli/internal/mail"
)

const (
	linuxMirrorAvailable  = false
	platformSyncCheckHelp = "check server vs local message counts over IMAP without launching Mail.app"
	platformSyncHelpNote  = "\nThis refresh needs the running Mail.app. List new mail with mailcli messages new;\nreading, changing and sending mail work without Mail.app.\n"
)

func parseReadFlags(ctx context.Context, flags *flag.FlagSet, args []string, _ *bool, stdout, stderr io.Writer) (context.Context, int) {
	return ctx, parseFlags(flags, args, stdout, stderr)
}

func platformSync(ctx context.Context, service *mail.Service, accountRef string, _ mirrorCommandOptions) (mail.SyncResult, error) {
	return service.Sync(ctx, accountRef)
}

func platformSyncWatch(context.Context, string, mirrorCommandOptions, io.Writer) (mail.SyncResult, error) {
	return mail.SyncResult{}, &mail.ValidationError{Message: "foreground synchronization requires the native Linux mail store"}
}

func runLinuxDoctor(_ context.Context, args []string, stdout, stderr io.Writer) int {
	return failCommand("doctor", slices.Contains(args, "--json"),
		&mail.OperationError{Code: "unsupported_platform", Message: "Linux store diagnostics require the native Linux mail backend"}, stdout, stderr)
}

func platformSyncCheck(ctx context.Context, service *mail.Service, accountRef string, _ mirrorCommandOptions) (mail.SyncCheckResult, error) {
	return service.SyncCheck(ctx, accountRef)
}

func platformNewMessages(ctx context.Context, service *mail.Service, request mail.NewMessagesRequest, _ mirrorCommandOptions) (mail.NewMessagesResult, error) {
	return service.NewMessages(ctx, request)
}
