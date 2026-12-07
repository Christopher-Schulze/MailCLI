package cli

import (
	"context"
	"io"
	"strconv"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

func BenchmarkProjectedRawOutput(b *testing.B) {
	for _, fixture := range []struct {
		name  string
		size  int
		limit int64
		want  int
	}{
		{"tiny_allowed", 64, 1 << 20, 0},
		{"128KiB_default_limit", 128 << 10, 1 << 20, 0},
		{"256KiB_default_limit", 256 << 10, 1 << 20, 0},
		{"512KiB_default_limit", 512 << 10, 1 << 20, 0},
		{"1MiB_default_limit_rejected", 1 << 20, 1 << 20, 1},
		{"128KiB_allowed", 128 << 10, 64 << 20, 0},
		{"512KiB_allowed", 512 << 10, 64 << 20, 0},
		{"1MiB_allowed", 1 << 20, 64 << 20, 0},
		{"8MiB_allowed", 8 << 20, 64 << 20, 0},
		{"8MiB_rejected", 8 << 20, 1 << 20, 1},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			body := strings.Repeat("x", fixture.size)
			service := mail.NewService(&projectionGateway{raw: body})
			args := []string{"messages", "raw", "--ref", "msg_ref", "--max-bytes", strconv.FormatInt(fixture.limit, 10), "--json"}
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			b.ResetTimer()
			for b.Loop() {
				// The process path: Run writes into a JSONOutput that buffers
				// small envelopes and lets a large raw source stream through.
				output := NewJSONOutput(io.Discard)
				code := output.Finalize(args, Run(context.Background(), service, args, output, io.Discard), nil, io.Discard)
				if code != fixture.want {
					b.Fatal("unexpected output status", code)
				}
			}
		})
	}
}
