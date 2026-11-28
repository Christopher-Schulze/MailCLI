//go:build cgo && (sqlite_fts5 || fts5)

package main

import (
	"context"
	"errors"

	"mailcli/internal/cli"
	"mailcli/internal/mail"
	"mailcli/internal/mailstore"
	"mailcli/internal/statepaths"
)

func withLinuxMirror(ctx context.Context) context.Context {
	return cli.WithLinuxMirror(ctx, func(ctx context.Context, paths statepaths.Paths, write bool) (cli.LinuxMirrorBackend, error) {
		return mailstore.OpenLinuxMirrorForCommand(ctx, paths, write)
	}, mailstore.LinuxMirrorErrorCode, mailstore.ProbeLinuxSQLite)
}

func linuxReadService() (*mail.Service, func() error) {
	gateway := mailstore.NewLinuxReadGateway(cli.ConfigureLinuxReadTransport)
	send, closeSend := cli.NewLinuxSendTransport()
	return mail.NewServiceWithReadTransport(gateway, send), func() error {
		return errors.Join(gateway.Close(), closeSend())
	}
}
