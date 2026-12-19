package vfs

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// changeTime is the time that f has after a change. Linux takes file times
// from a clock that can be many milliseconds behind time.Now on a busy
// machine, so a change by somebody else soon after would look like an
// earlier one; or from a precise clock, if somebody has asked for the time
// since the last change, as this does.
func changeTime(f *os.File) int64 {
	var st unix.Stat_t
	if c, err := f.SyscallConn(); err == nil {
		c.Control(func(fd uintptr) { err = unix.Fstat(int(fd), &st) })
		if err == nil {
			return st.Mtim.Nano()
		}
	}
	return time.Now().UnixNano()
}
