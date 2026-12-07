package main

import "runtime/debug"

// defaultGCPercent halves the garbage collections of a one-shot invocation.
// Measured against the generated 600-message fixture store (TASK 1105): body
// search ran about 12 to 24 percent faster in median wall time at about 4 MiB
// more peak RSS; list and get pages were unchanged.
const defaultGCPercent = 200

// applyDefaultGCPercent sets defaultGCPercent unless GOGC is set, so an
// explicit GOGC value, including off, always wins.
func applyDefaultGCPercent(lookupEnv func(string) (string, bool)) bool {
	if _, set := lookupEnv("GOGC"); set {
		return false
	}
	debug.SetGCPercent(defaultGCPercent)
	return true
}
