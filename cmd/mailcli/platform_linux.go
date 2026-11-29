package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"mailcli/internal/cli"
	"mailcli/internal/mail"
)

func run() int {
	args, jsonOutput, err := cli.ResolveOutputMode(os.Args[1:], os.Stdout, os.Getenv("MAILCLI_OUTPUT"))
	if err != nil {
		if jsonOutput {
			if cli.WriteFailureEnvelope(os.Stdout, cli.AttemptedCommand(args), "invalid_argument", err.Error()) != 0 {
				return 1
			}
		} else {
			fmt.Fprintln(os.Stderr, err)
		}
		return 2
	}

	ctx := context.Background()
	if cli.RequiresSignalContext(args) {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	ctx, closeCredentials := cli.WithLinuxCredentialScope(ctx)
	service := mail.NewService(nil)
	transport := &invocationTransport{closeResource: closeCredentials}
	if cli.RequiresMailService(args) {
		var closeService func() error
		service, closeService = linuxReadService()
		if closeService != nil {
			transport.closeResource = func() error { return errors.Join(closeService(), closeCredentials()) }
		}
	}
	return runInvocation(withLinuxMirror(ctx), service, args, jsonOutput, transport, nil)
}
