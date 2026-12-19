//go:build unix

package main

import (
	"os"
	"syscall"
)

// reloadSignals make bacon serve read daemon.json and certs.d again, as
// SIGHUP does for dockerd.
var reloadSignals = []os.Signal{syscall.SIGHUP}
