package vm

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc      = kernel32.NewProc("VirtualAlloc")
	procVirtualFree       = kernel32.NewProc("VirtualFree")
	procVirtualQuery      = kernel32.NewProc("VirtualQuery")
	procCreateFileMapping = kernel32.NewProc("CreateFileMappingW")
	procCloseHandle       = kernel32.NewProc("CloseHandle")

	// Placeholders (Windows 10 1803 and later).
	kernelbase           = syscall.NewLazyDLL("kernelbase.dll")
	procVirtualAlloc2    = kernelbase.NewProc("VirtualAlloc2")
	procMapViewOfFile3   = kernelbase.NewProc("MapViewOfFile3")
	procUnmapViewOfFile2 = kernelbase.NewProc("UnmapViewOfFile2")
)

const (
	memCommit     = 0x1000
	memReserve    = 0x2000
	memDecommit   = 0x4000
	memRelease    = 0x8000
	memFree       = 0x10000
	memMapped     = 0x40000
	pageNoAccess  = 0x01
	pageReadWrite = 0x04
	pageWriteCopy = 0x08

	memPreservePlaceholder = 0x2
	memReplacePlaceholder  = 0x4000
	memReservePlaceholder  = 0x40000

	currentProcess = ^uintptr(0) // GetCurrentProcess()
)

// Guest RAM is reserved as a placeholder where the system has them. A chunk
// is split off as a placeholder of its own when it first gets memory; that
// can then be replaced by committed memory or by a view of a file
// (hostMapFile), and either turned back into the chunk's placeholder.
// Plain reserved memory could only be committed. All commits and decommits
// are of whole chunks, with the guest RAM's lock held.
var placeholders = procVirtualAlloc2.Find() == nil && procMapViewOfFile3.Find() == nil && procUnmapViewOfFile2.Find() == nil

// memInfo is MEMORY_BASIC_INFORMATION (64-bit).
type memInfo struct {
	BaseAddress       uintptr
	AllocationBase    uintptr
	AllocationProtect uint32
	PartitionID       uint16
	_                 uint16
	RegionSize        uintptr
	State             uint32
	Protect           uint32
	Type              uint32
	_                 uint32
}

func query(addr uintptr) (memInfo, bool) {
	var mi memInfo
	r, _, _ := procVirtualQuery.Call(addr, uintptr(unsafe.Pointer(&mi)), unsafe.Sizeof(mi))
	return mi, r != 0
}

func ptr(h uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&h)) }

// hostReserve reserves address space for guest RAM without memory.
func hostReserve(size uint64) (unsafe.Pointer, error) {
	if !placeholders {
		h, _, err := procVirtualAlloc.Call(0, uintptr(size), memReserve, pageReadWrite)
		if h == 0 {
			return nil, fmt.Errorf("VirtualAlloc(reserve %d): %w", size, err)
		}
		return ptr(h), nil
	}
	h, _, err := procVirtualAlloc2.Call(currentProcess, 0, uintptr(size), memReserve|memReservePlaceholder, pageNoAccess, 0, 0)
	if h == 0 {
		return nil, fmt.Errorf("VirtualAlloc2(reserve %d): %w", size, err)
	}
	return ptr(h), nil
}

// splitPlaceholder makes [addr, addr+size) a placeholder of its own if it is
// part of a larger one. Splitting all chunks up front would cost about 2µs a
// chunk to reserve and as much to release: milliseconds for a gigabyte.
func splitPlaceholder(addr, size uintptr) error {
	mi, ok := query(addr)
	if !ok || mi.State != memReserve {
		return nil // not a placeholder: replacing it fails
	}
	if base := mi.AllocationBase; base < addr {
		if r, _, err := procVirtualFree.Call(base, addr-base, memRelease|memPreservePlaceholder); r == 0 {
			return fmt.Errorf("VirtualFree(split placeholder): %w", err)
		}
	}
	if end := mi.BaseAddress + mi.RegionSize; addr+size < end {
		if r, _, err := procVirtualFree.Call(addr, size, memRelease|memPreservePlaceholder); r == 0 {
			return fmt.Errorf("VirtualFree(split placeholder): %w", err)
		}
	}
	return nil
}

// hostCommit gives the reserved chunk [addr, addr+size) zeroed memory.
func hostCommit(addr unsafe.Pointer, size uint64) error {
	if !placeholders {
		if r, _, err := procVirtualAlloc.Call(uintptr(addr), uintptr(size), memCommit, pageReadWrite); r == 0 {
			return fmt.Errorf("VirtualAlloc(commit %d): %w", size, err)
		}
		return nil
	}
	if err := splitPlaceholder(uintptr(addr), uintptr(size)); err != nil {
		return err
	}
	r, _, err := procVirtualAlloc2.Call(currentProcess, uintptr(addr), uintptr(size), memReserve|memCommit|memReplacePlaceholder, pageReadWrite, 0, 0)
	if r == 0 {
		// A decommit that failed left the memory there.
		if mi, ok := query(uintptr(addr)); ok && mi.State == memCommit && uint64(mi.RegionSize) >= size {
			return nil
		}
		return fmt.Errorf("VirtualAlloc2(commit %d): %w", size, err)
	}
	return nil
}

// hostDecommit gives the memory of the chunk [addr, addr+size) back; it stays
// reserved. If it fails, the memory stays as it was.
func hostDecommit(addr unsafe.Pointer, size uint64) error {
	if !placeholders {
		if r, _, err := procVirtualFree.Call(uintptr(addr), uintptr(size), memDecommit); r == 0 {
			return fmt.Errorf("VirtualFree(decommit %d): %w", size, err)
		}
		return nil
	}
	switch mi, ok := query(uintptr(addr)); {
	case !ok || mi.State != memCommit:
	case mi.Type == memMapped:
		if r, _, err := procUnmapViewOfFile2.Call(currentProcess, uintptr(addr), memPreservePlaceholder); r == 0 {
			return fmt.Errorf("UnmapViewOfFile2: %w", err)
		}
	default:
		if r, _, err := procVirtualFree.Call(uintptr(addr), uintptr(size), memRelease|memPreservePlaceholder); r == 0 {
			return fmt.Errorf("VirtualFree(decommit %d): %w", size, err)
		}
	}
	return nil
}

// hostRelease frees what hostReserve returned.
func hostRelease(addr unsafe.Pointer, size uint64) {
	if !placeholders {
		procVirtualFree.Call(uintptr(addr), 0, memRelease)
		return
	}
	// Each chunk that had memory is an allocation of its own: a
	// placeholder, committed memory or a view of a file; the rest are
	// placeholders.
	for a, end := uintptr(addr), uintptr(addr)+uintptr(size); a < end; {
		mi, ok := query(a)
		if !ok || mi.RegionSize == 0 {
			return
		}
		switch {
		case mi.State == memFree:
		case mi.Type == memMapped:
			procUnmapViewOfFile2.Call(currentProcess, mi.AllocationBase, 0)
		default:
			procVirtualFree.Call(mi.AllocationBase, 0, memRelease)
		}
		a = mi.BaseAddress + mi.RegionSize
	}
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
	mi, ok := query(h)
	if !ok {
		return 0
	}
	return uint64(mi.RegionSize)
}

// hostMapFile maps size bytes of f at off over the chunk at addr, a
// placeholder, copy-on-write (PAGE_WRITECOPY): what is written there stays in
// this process. The view keeps the file's data; f may be closed after.
func hostMapFile(addr unsafe.Pointer, size uint64, f *os.File, off int64) error {
	if !placeholders || off%(64<<10) != 0 {
		return errors.ErrUnsupported
	}
	if err := splitPlaceholder(uintptr(addr), uintptr(size)); err != nil {
		return err
	}
	sec, _, err := procCreateFileMapping.Call(f.Fd(), 0, pageWriteCopy, 0, 0, 0)
	if sec == 0 {
		return fmt.Errorf("CreateFileMapping: %w", err)
	}
	defer procCloseHandle.Call(sec)
	if r, _, err := procMapViewOfFile3.Call(sec, currentProcess, uintptr(addr), uintptr(off), uintptr(size),
		memReplacePlaceholder, pageWriteCopy, 0, 0); r == 0 {
		return fmt.Errorf("MapViewOfFile3(%d at %d): %w", size, off, err)
	}
	return nil
}
