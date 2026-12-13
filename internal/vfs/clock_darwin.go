package vfs

import "time"

// clockStep is how far file times can be ahead of time.Now: the wall clock
// of processes counts microseconds, APFS stamps files in nanoseconds.
const clockStep = time.Microsecond
