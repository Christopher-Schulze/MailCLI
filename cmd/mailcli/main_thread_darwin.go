package main

import "runtime"

// init pins the main goroutine to the initial OS thread, which AppKit
// requires; commands that do not need it release the thread early.
func init() {
	runtime.LockOSThread()
}
