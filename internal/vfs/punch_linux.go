package vfs

import (
	"os"

	"golang.org/x/sys/unix"
)

// punchHole frees the blocks of off..off+n of f, which then read as zeros.
func punchHole(f *os.File, off, n int64) error {
	return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n)
}

// punchBlock is what punchHole needs ranges aligned to.
const punchBlock = 1
