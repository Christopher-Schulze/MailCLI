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

func platformAccountHandler(string) commandRunner {
	return nil
}
