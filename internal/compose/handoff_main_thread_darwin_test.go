package compose

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"
)

const mainThreadProbeEnvironment = "MAILCLI_COMPOSE_MAIN_THREAD_PROBE"

// init mirrors cmd/mailcli: only an init-time lock keeps the main goroutine
// on the process's initial thread.
func init() {
	runtime.LockOSThread()
}

func TestMain(m *testing.M) {
	if os.Getenv(mainThreadProbeEnvironment) == "1" {
		os.Exit(runMainThreadProbe())
	}
	os.Exit(m.Run())
}

// runMainThreadProbe starts many goroutines before calling the native entry
// from the main goroutine and from a foreign goroutine. An empty request
// fails validation right after the thread check, before any AppKit UI.
func runMainThreadProbe() int {
	var churn sync.WaitGroup
	for index := range 512 {
		churn.Go(func() {
			buffer := make([]byte, 1024*(index%16+1))
			runtime.Gosched()
			_ = buffer
		})
	}
	churn.Wait()
	runtime.GC()
	codes := make(map[string]string, 2)
	probe := func() (string, error) {
		raw, err := nativeComposeEmail("", make(chan struct{}))
		if err != nil {
			return "", err
		}
		var response nativeResponse
		if err := json.Unmarshal([]byte(raw), &response); err != nil {
			return "", err
		}
		return response.Code, nil
	}
	code, err := probe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	codes["main"] = code
	foreign := make(chan string)
	go func() {
		code, err := probe()
		if err != nil {
			code = err.Error()
		}
		foreign <- code
	}()
	codes["foreign"] = <-foreign
	if err := json.NewEncoder(os.Stdout).Encode(codes); err != nil {
		return 1
	}
	return 0
}

func TestNativeComposeRunsOnTheInitialThreadAfterGoroutineChurn(t *testing.T) {
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	command.Env = append(os.Environ(), mainThreadProbeEnvironment+"=1")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("probe subprocess: %v, output %s", err, output)
	}
	var codes map[string]string
	if err := json.Unmarshal(output, &codes); err != nil {
		t.Fatalf("probe output %q: %v", output, err)
	}
	if codes["main"] != "invalid_argument" || codes["foreign"] != "handoff_thread_invalid" {
		t.Fatalf("native thread check = %v, want main invalid_argument and foreign handoff_thread_invalid", codes)
	}
}
