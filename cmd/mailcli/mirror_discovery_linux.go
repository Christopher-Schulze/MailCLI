//go:build !cgo || (!sqlite_fts5 && !fts5)

package main

import (
	"context"

	"mailcli/internal/mail"
)

func withLinuxMirror(ctx context.Context) context.Context { return ctx }

func linuxReadService() (*mail.Service, func() error) { return mail.NewService(nil), nil }
