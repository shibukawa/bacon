package vm

import (
	"syscall"
	"unsafe"
)

// On macOS the free pages of guest RAM are given MADV_FREE: the system may
// take them whenever it needs memory, without writing them anywhere, and
// until then they stay. (MADV_FREE_REUSABLE, and mapping fresh memory over
// a page of the host, gave nothing back while the guest maps the chunk:
// the memory is shared with the guest's address space, after remapRAM.)
// A page given MADV_FREE that is written again is kept: allocPage clears
// what it takes that is not known to be zero, from this process, before
// the guest gets it.
const hostCanDiscard = true

const madvFree = 5

func hostDiscard(addr unsafe.Pointer, size uint64) (zeroed bool, err error) {
	if _, _, e := syscall.Syscall(syscall.SYS_MADVISE, uintptr(addr), uintptr(size), madvFree); e != 0 {
		return false, e
	}
	return false, nil
}
