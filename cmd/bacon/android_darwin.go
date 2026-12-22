package main

import (
	"os"
	"runtime"
)

// AppKit runs on the main thread: bacon android view keeps the main
// goroutine there.
func init() {
	if len(os.Args) > 2 && os.Args[1] == "android" && os.Args[2] == "view" {
		runtime.LockOSThread()
	}
}
