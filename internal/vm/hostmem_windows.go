package vm

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc = kernel32.NewProc("VirtualAlloc")
	procVirtualFree  = kernel32.NewProc("VirtualFree")
	procVirtualQuery = kernel32.NewProc("VirtualQuery")
)

const (
	memCommit     = 0x1000
	memReserve    = 0x2000
	memDecommit   = 0x4000
	memRelease    = 0x8000
	pageReadWrite = 0x04
)

// hostReserve reserves address space for guest RAM without memory.
func hostReserve(size uint64) (unsafe.Pointer, error) {
	h, _, err := procVirtualAlloc.Call(0, uintptr(size), memReserve, pageReadWrite)
	if h == 0 {
		return nil, fmt.Errorf("VirtualAlloc(reserve %d): %w", size, err)
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&h)), nil
}

// hostCommit gives reserved [addr, addr+size) zeroed memory.
func hostCommit(addr unsafe.Pointer, size uint64) error {
	if r, _, err := procVirtualAlloc.Call(uintptr(addr), uintptr(size), memCommit, pageReadWrite); r == 0 {
		return fmt.Errorf("VirtualAlloc(commit %d): %w", size, err)
	}
	return nil
}

// hostDecommit gives the memory of [addr, addr+size) back; it stays reserved.
func hostDecommit(addr unsafe.Pointer, size uint64) {
	procVirtualFree.Call(uintptr(addr), uintptr(size), memDecommit)
}

// hostRelease frees what hostReserve returned.
func hostRelease(addr unsafe.Pointer, size uint64) {
	procVirtualFree.Call(uintptr(addr), 0, memRelease)
}

// AllocHost returns committed, zeroed host memory.
func AllocHost(size uint64) (uintptr, error) {
	h, _, err := procVirtualAlloc.Call(0, uintptr(size), memReserve|memCommit, pageReadWrite)
	if h == 0 {
		return 0, err
	}
	return h, nil
}

// FreeHost releases memory from AllocHost.
func FreeHost(h uintptr) { procVirtualFree.Call(h, 0, memRelease) }

// HostRegion returns the size of the host memory region starting at h.
func HostRegion(h uintptr) uint64 {
	var mbi [6]uint64 // MEMORY_BASIC_INFORMATION: RegionSize at 24
	r, _, _ := procVirtualQuery.Call(h, uintptr(unsafe.Pointer(&mbi[0])), unsafe.Sizeof(mbi))
	if r == 0 {
		return 0
	}
	return mbi[3]
}

// hostMapFile would map f at off over guest RAM copy-on-write. Not done on
// Windows yet: it needs the reservation to be made of placeholders
// (VirtualAlloc2 with MEM_RESERVE_PLACEHOLDER) that MapViewOfFile3 can
// replace with PAGE_WRITECOPY views. Load reads instead.
func hostMapFile(addr unsafe.Pointer, size uint64, f *os.File, off int64) error {
	return errors.ErrUnsupported
}
