//go:build !windows

package kernel

import "time"

var processStart = time.Now()

// monotonicNow is the time since this process started, plus some uptime.
func monotonicNow() time.Duration { return time.Since(processStart) + 1000*time.Second }

// preciseNow is the wall clock in Unix nanoseconds.
func preciseNow() int64 { return time.Now().UnixNano() }
