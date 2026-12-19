package container

import (
	"time"

	"golang.org/x/sys/windows"
)

// hostCPU is the CPU time of this process.
func hostCPU() time.Duration {
	var c, e, k, u windows.Filetime
	if windows.GetProcessTimes(windows.CurrentProcess(), &c, &e, &k, &u) != nil {
		return 0
	}
	// Filetimes count 100 ns.
	return time.Duration((int64(k.HighDateTime)<<32|int64(k.LowDateTime))+(int64(u.HighDateTime)<<32|int64(u.LowDateTime))) * 100
}
