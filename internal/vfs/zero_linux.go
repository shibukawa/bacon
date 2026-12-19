package vfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// punchHost makes a range of a host file zeros without keeping space for it.
func punchHost(f *os.File, off, n int64) error {
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n)
}
