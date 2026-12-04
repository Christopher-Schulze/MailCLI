package cli

import (
	"bytes"
	"io"
	"testing"
)

func BenchmarkCapabilitiesForCommand(b *testing.B) {
	for _, fixture := range []struct {
		name string
		args []string
	}{
		{"schemas", []string{"--for", "messages.get", "--schemas", "--json"}},
		{"output_schema", []string{"--for", "messages.get", "--output-schema", "--json"}},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var output bytes.Buffer
				if code := runCapabilities(fixture.args, &output, io.Discard); code != 0 {
					b.Fatalf("exit %d: %s", code, output.String())
				}
				b.ReportMetric(float64(output.Len()), "output_B")
			}
		})
	}
}
