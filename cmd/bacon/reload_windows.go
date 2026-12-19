package main

import "os"

// reloadSignals: Windows has no SIGHUP, so bacon serve reads daemon.json and
// certs.d only when it starts.
var reloadSignals []os.Signal
