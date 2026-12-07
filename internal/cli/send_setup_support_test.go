package cli

import (
	"context"
	"io"
	"mailcli/internal/mail"
)

func runSend(args []string, stdout io.Writer, stderr io.Writer) int {
	return runSendWithBindingsContext(context.Background(), args, stdout, stderr, nil, nil)
}

func runSendWithInvalidator(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	invalidateCredentials func(context.Context, string),
) int {
	return runSendWithBindingsContext(context.Background(), args, stdout, stderr, invalidateCredentials, nil)
}

func runSendWithBindings(
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	invalidateCredentials func(context.Context, string),
	bindings mail.AccountBindingStore,
) int {
	return runSendWithBindingsContext(context.Background(), args, stdout, stderr, invalidateCredentials, bindings)
}

func runSendWithBindingsContext(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	invalidateCredentials func(context.Context, string),
	bindings mail.AccountBindingStore,
) int {
	handler := func(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
		if bindings == nil {
			bindings = sendSetupBindings()
		}
		return runSendSetup(ctx, args, stdout, stderr, invalidateCredentials, bindings, sendSetupAccounts)
	}
	return runCommandFamily(ctx, nil, "send", args, stdout, stderr, handler)
}
