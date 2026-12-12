//go:build !race

package cli

// raceDetectorEnabled reports a test binary built with -race, whose
// instrumentation allocates on its own and so breaks byte allocation bounds.
const raceDetectorEnabled = false
