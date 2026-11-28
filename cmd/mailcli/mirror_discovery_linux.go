//go:build !cgo || (!sqlite_fts5 && !fts5)

package main

import "context"

func withLinuxMirror(ctx context.Context) context.Context { return ctx }
