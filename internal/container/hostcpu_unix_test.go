//go:build unix

package container

import (
	"syscall"
	"time"
)

// hostCPU is the CPU time of this process.
func hostCPU() time.Duration {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
