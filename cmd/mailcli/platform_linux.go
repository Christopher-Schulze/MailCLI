package main

import (
	"context"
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
	service := mail.NewService(nil)
	transport := &invocationTransport{}
	if cli.RequiresMailService(args) {
		service, transport.closeResource = linuxReadService()
	}
	return runInvocation(withLinuxMirror(ctx), service, args, jsonOutput, transport, nil)
}
