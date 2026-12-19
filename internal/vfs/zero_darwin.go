package vfs

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// punchBlock is what F_PUNCHHOLE needs ranges aligned to (APFS's blocks).
const punchBlock = 4096

// punchHost makes a range of a host file zeros without keeping space for it.
// F_PUNCHHOLE frees the whole blocks inside the range; the parts of blocks
// at its ends are written with zeros. If the punch itself fails, nothing
// has changed.
func punchHost(f *os.File, off, n int64) error {
	end := off + n
	a := (off + punchBlock - 1) / punchBlock * punchBlock
	b := end / punchBlock * punchBlock
	if b > a {
		arg := struct {
			flags, reserved uint32
			off, n          int64
		}{off: a, n: b - a}
		if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), unix.F_PUNCHHOLE, uintptr(unsafe.Pointer(&arg))); e != 0 {
			return e
		}
		if err := writeZeros(f, off, a); err != nil {
			return err
		}
		return writeZeros(f, b, end)
	}
	return writeZeros(f, off, end)
}

// writeZeros writes zeros to off..end of f.
func writeZeros(f *os.File, off, end int64) error {
	if off >= end {
		return nil
	}
	buf := make([]byte, min(end-off, 1<<20))
	for off < end {
		k := min(int64(len(buf)), end-off)
		if _, err := f.WriteAt(buf[:k], off); err != nil {
			return err
		}
		off += k
	}
	return nil
}
