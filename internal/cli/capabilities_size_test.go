package cli

import (
	"bytes"
	"testing"
)

// The capability views are what an agent pays for in tokens. Each budget is
// at most about half of the size before generic descriptions and
// default-valued markers were dropped and the unfiltered call became an index.
// The one-command output view also has no room for the shared error types.
func TestCapabilityViewsStayWithinTheirTokenBudgets(t *testing.T) {
	for _, test := range []struct {
		args   []string
		budget int
	}{
		{args: []string{"--for", "messages.get", "--output-schema", "--json"}, budget: 18_000},
		{args: []string{"--json"}, budget: 30_000},
		{args: []string{"--outputs", "--json"}, budget: 300_000},
	} {
		code, output, response := captureCapabilitiesJSON(t, test.args...)
		t.Logf("capabilities %v: %d bytes", test.args, len(output))
		if code != 0 || len(output) > test.budget {
			t.Errorf("capabilities %v: exit %d, %d bytes, budget %d", test.args, code, len(output), test.budget)
		}
		declared := 0
		if defaults := response.Data.Capabilities.OutputDefaults; defaults != nil {
			declared = 1
			if defaults.Nullable || defaults.AlwaysPresent || defaults.Description == "" {
				t.Errorf("capabilities %v declares output defaults %+v", test.args, defaults)
			}
		}
		if count := bytes.Count(output, []byte("serialized by its owning")); count != declared {
			t.Errorf("capabilities %v states the serialization rule %d times, want %d", test.args, count, declared)
		}
		for _, marker := range []string{`"nullable":false`, `"always_present":false`} {
			if count := bytes.Count(output, []byte(marker)); count != declared {
				t.Errorf("capabilities %v publishes %s %d times, want only the declaration (%d)", test.args, marker, count, declared)
			}
		}
	}
}
