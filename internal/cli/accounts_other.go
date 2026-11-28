//go:build !linux

package cli

import (
	"context"
	"io"

	"mailcli/internal/mail"
)

func platformAccountCatalog(ctx context.Context, service *mail.Service) (mail.AccountCatalog, error) {
	return service.ListAccountCatalog(ctx)
}

func runPlatformSendSetup(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runSendSetupCommand(ctx, service, args, stdout, stderr)
}

func runPlatformAccountsSetup(_ context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return failCommand("accounts.setup", JSONOutputRequested(args), &commandError{
		code: "unsupported_platform", message: "standalone account setup requires Linux",
	}, stdout, stderr)
}

func runPlatformAccountsRemove(_ context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return failCommand("accounts.remove", JSONOutputRequested(args), &commandError{
		code: "unsupported_platform", message: "standalone account removal requires Linux",
	}, stdout, stderr)
}

func runPlatformAccountsAuthorize(_ context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return failCommand("accounts.authorize", JSONOutputRequested(args), &commandError{
		code: "unsupported_platform", message: "standalone account authorization requires Linux",
	}, stdout, stderr)
}
