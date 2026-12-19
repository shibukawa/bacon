package vfs

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// punchHole frees the blocks of off..off+n of f, which then read as zeros
// (F_PUNCHHOLE). The range must be aligned to blocks of the file system.
func punchHole(f *os.File, off, n int64) error {
	arg := struct {
		flags, reserved uint32
		off, n          int64
	}{off: off, n: n}
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), unix.F_PUNCHHOLE, uintptr(unsafe.Pointer(&arg))); e != 0 {
		return e
	}
	return nil
}

// punchBlock is what punchHole needs ranges aligned to. Ranges that are
// not fail with EINVAL; the caller then writes zeros.
const punchBlock = 4096
