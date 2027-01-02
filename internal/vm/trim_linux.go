package vm

import (
	"syscall"
	"unsafe"
)

// On Linux the free pages of guest RAM, private anonymous memory that KVM
// follows through its MMU notifiers, are given MADV_DONTNEED: they go at
// once, and read as zero when they are used again.
const hostCanDiscard = true

func hostDiscard(addr unsafe.Pointer, size uint64) (zeroed bool, err error) {
	if err := syscall.Madvise(unsafe.Slice((*byte)(addr), size), syscall.MADV_DONTNEED); err != nil {
		return false, err
	}
	return true, nil
}
