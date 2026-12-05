//go:build darwin

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

const mainThreadProbeVariable = "MAILCLI_MAIN_THREAD_PROBE"

// initialThread is evaluated during package initialization, which the
// runtime runs on the process's initial thread.
var initialThread = currentThread()

func currentThread() uintptr {
	thread, _, _ := syscall.Syscall(syscall.SYS_THREAD_SELFID, 0, 0, 0)
	return thread
}

func TestMain(m *testing.M) {
	if os.Getenv(mainThreadProbeVariable) == "1" {
		os.Exit(runMainThreadProbe())
	}
	os.Exit(m.Run())
}

// runMainThreadProbe parks the main goroutine behind goroutine churn and a
// collection, repeatedly, then reports whether it stayed on the initial
// thread. Only the init-time lock in main.go keeps it there.
func runMainThreadProbe() int {
	stayed := true
	for range 16 {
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
		stayed = stayed && currentThread() == initialThread
	}
	fmt.Printf("initial_thread=%t\n", stayed)
	return 0
}

// The real binary's init() keeps the main goroutine on the initial thread,
// which AppKit requires for the compose handoff.
func TestMainGoroutineStaysOnTheInitialThread(t *testing.T) {
	command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^$")
	command.Env = append(os.Environ(), mainThreadProbeVariable+"=1")
	output, err := command.Output()
	if err != nil {
		t.Fatalf("probe subprocess: %v, output %s", err, output)
	}
	if got := strings.TrimSpace(string(output)); got != "initial_thread=true" {
		t.Fatalf("main goroutine after churn: %s; want initial_thread=true", got)
	}
}
