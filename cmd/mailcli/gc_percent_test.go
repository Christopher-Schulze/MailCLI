package main

import (
	"runtime/debug"
	"testing"
)

func TestApplyDefaultGCPercentYieldsToExplicitGOGC(t *testing.T) {
	const explicit = 150
	previous := debug.SetGCPercent(explicit)
	t.Cleanup(func() { debug.SetGCPercent(previous) })
	for _, test := range []struct {
		name        string
		environment map[string]string
		wantApplied bool
		wantPercent int
	}{
		{name: "explicit GOGC wins", environment: map[string]string{"GOGC": "150"}, wantPercent: explicit},
		{name: "explicit GOGC off wins", environment: map[string]string{"GOGC": "off"}, wantPercent: explicit},
		{name: "empty GOGC counts as set", environment: map[string]string{"GOGC": ""}, wantPercent: explicit},
		{name: "unset GOGC gets the default", environment: map[string]string{}, wantApplied: true, wantPercent: defaultGCPercent},
	} {
		t.Run(test.name, func(t *testing.T) {
			debug.SetGCPercent(explicit)
			lookup := func(key string) (string, bool) {
				value, ok := test.environment[key]
				return value, ok
			}
			if applied := applyDefaultGCPercent(lookup); applied != test.wantApplied {
				t.Fatalf("applied = %v, want %v", applied, test.wantApplied)
			}
			if percent := debug.SetGCPercent(explicit); percent != test.wantPercent {
				t.Fatalf("GC percent = %d, want %d", percent, test.wantPercent)
			}
		})
	}
}
