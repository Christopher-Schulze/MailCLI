package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"mailcli/internal/mail"
)

const signalChildVariable = "MAILCLI_TEST_SIGNAL_CHILD"

// runSignalChild installs the command signal context for a store-backed
// command, reports readiness and then either returns through the canceled
// path or keeps running like a path that does not honor cancellation.
func runSignalChild(mode string) int {
	ctx, stop := commandSignalContext(context.Background(), []string{"messages", "list"})
	defer stop()
	fmt.Println("ready")
	<-ctx.Done()
	if mode == "honor" {
		fmt.Println(mail.ContextErrorCode(ctx.Err()))
		return 1
	}
	fmt.Println("ignoring")
	time.Sleep(time.Minute)
	return 0
}

func TestSecondSignalTerminatesTheProcess(t *testing.T) {
	if mode := os.Getenv(signalChildVariable); mode != "" {
		os.Exit(runSignalChild(mode))
	}
	for _, test := range []struct {
		mode    string
		signals int
	}{
		{mode: "honor", signals: 1},
		{mode: "ignore", signals: 2},
	} {
		t.Run(test.mode, func(t *testing.T) {
			command := exec.Command(os.Args[0], "-test.run=^TestSecondSignalTerminatesTheProcess$")
			command.Env = append(os.Environ(), signalChildVariable+"="+test.mode)
			stdout, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if command.ProcessState == nil {
					_ = command.Process.Kill()
					_ = command.Wait()
				}
			})
			lines := bufio.NewScanner(stdout)
			readLine := func() string {
				if !lines.Scan() {
					t.Fatalf("child output ended: %v", lines.Err())
				}
				return lines.Text()
			}
			if line := readLine(); line != "ready" {
				t.Fatalf("child announced %q", line)
			}
			if err := command.Process.Signal(syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
			if test.mode == "ignore" {
				if line := readLine(); line != "ignoring" {
					t.Fatalf("first SIGINT gave %q, want the canceled context", line)
				}
				if err := command.Process.Signal(syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
			} else if line := readLine(); line != "operation_canceled" {
				t.Fatalf("canceled path reported %q", line)
			}
			done := make(chan error, 1)
			go func() { done <- command.Wait() }()
			select {
			case err = <-done:
			case <-time.After(time.Second):
				t.Fatalf("child still running one second after %d SIGINT", test.signals)
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("child wait = %v, want a non-zero end", err)
			}
			status, ok := exit.Sys().(syscall.WaitStatus)
			if !ok {
				t.Fatalf("no wait status: %v", exit)
			}
			if test.mode == "ignore" && (!status.Signaled() || status.Signal() != syscall.SIGINT) {
				t.Fatalf("second SIGINT ended the child with %v, want termination by SIGINT", status)
			}
			if test.mode == "honor" && (status.Signaled() || status.ExitStatus() != 1) {
				t.Fatalf("one SIGINT ended the child with %v, want the canceled exit 1", status)
			}
		})
	}
}
