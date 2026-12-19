//go:build !darwin && !linux

package vfs

import (
	"os"
	"time"
)

// changeTime is the time that f has after a change right now, at most: file
// times come from the clock of time.Now or a coarser one.
func changeTime(*os.File) int64 { return time.Now().UnixNano() }
