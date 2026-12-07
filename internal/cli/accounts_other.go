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
	var invalidateCredentials func(context.Context, string)
	var bindings mail.AccountBindingStore
	listAccounts := sendSetupAccounts
	if service != nil {
		invalidateCredentials = service.InvalidateCredentials
		bindings = service.AccountBindingStore()
		listAccounts = service.ListAccountCatalog
	}
	if bindings == nil {
		bindings = sendSetupBindings()
	}
	return runSendSetup(ctx, args, stdout, stderr, invalidateCredentials, bindings, listAccounts)
}

func platformAccountHandler(string) commandRunner {
	return nil
}
