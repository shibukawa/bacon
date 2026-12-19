package vfs

import (
	"os"
	"time"
)

// changeTime is the time that f has after a change right now. The wall clock
// of processes counts microseconds, APFS stamps files in nanoseconds.
func changeTime(*os.File) int64 { return time.Now().Add(time.Microsecond).UnixNano() }
