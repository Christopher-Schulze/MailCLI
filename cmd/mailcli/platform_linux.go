package main

import (
	"context"
	"fmt"
	"os"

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

	// Linux discovery never opens Apple Mail storage or the macOS Keychain.
	service := mail.NewService(nil)
	return runInvocation(context.Background(), service, args, jsonOutput, &invocationTransport{}, nil)
}
