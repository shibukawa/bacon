//go:build unix

package main

import (
	"os"
	"syscall"
)

// reloadSignals make bacon serve read the registry settings of settings.json
// and certs.d again, as SIGHUP makes dockerd read daemon.json.
var reloadSignals = []os.Signal{syscall.SIGHUP}
