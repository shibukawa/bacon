//go:build unix

package vm

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// Reserved address space is mapped PROT_NONE; committing maps fresh
// anonymous memory over it and decommitting maps PROT_NONE again, which
// drops the pages. The kernel allocates the pages on first touch.

func mmapFixed(addr unsafe.Pointer, size uint64, prot int) error {
	flags := syscall.MAP_ANON | syscall.MAP_PRIVATE
	if addr != nil {
		flags |= syscall.MAP_FIXED
	}
	r, _, e := syscall.Syscall6(syscall.SYS_MMAP, uintptr(addr), uintptr(size), uintptr(prot), uintptr(flags), ^uintptr(0), 0)
	if e != 0 {
		return e
	}
	if addr != nil && r != uintptr(addr) {
		return fmt.Errorf("mmap moved %#x to %#x", addr, r)
	}
	return nil
}

func hostReserve(size uint64) (unsafe.Pointer, error) {
	r, _, e := syscall.Syscall6(syscall.SYS_MMAP, 0, uintptr(size), syscall.PROT_NONE, syscall.MAP_ANON|syscall.MAP_PRIVATE, ^uintptr(0), 0)
	if e != 0 {
		return nil, fmt.Errorf("mmap(reserve %d): %w", size, e)
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&r)), nil
}

func hostCommit(addr unsafe.Pointer, size uint64) error {
	if err := mmapFixed(addr, size, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		return fmt.Errorf("mmap(commit %d): %w", size, err)
	}
	return nil
}

func hostDecommit(addr unsafe.Pointer, size uint64) error {
	return mmapFixed(addr, size, syscall.PROT_NONE)
}

func hostRelease(addr unsafe.Pointer, size uint64) {
	syscall.Syscall(syscall.SYS_MUNMAP, uintptr(addr), uintptr(size), 0)
}

var hostAllocs sync.Map // address -> size, for FreeHost and HostRegion

// AllocHost returns committed, zeroed host memory.
func AllocHost(size uint64) (uintptr, error) {
	r, _, e := syscall.Syscall6(syscall.SYS_MMAP, 0, uintptr(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE, ^uintptr(0), 0)
	if e != 0 {
		return 0, e
	}
	hostAllocs.Store(r, size)
	return r, nil
}

// FreeHost releases memory from AllocHost.
func FreeHost(h uintptr) {
	if size, ok := hostAllocs.LoadAndDelete(h); ok {
		syscall.Syscall(syscall.SYS_MUNMAP, h, uintptr(size.(uint64)), 0)
	}
}

// HostRegion returns the size of the memory AllocHost returned at h.
func HostRegion(h uintptr) uint64 {
	if size, ok := hostAllocs.Load(h); ok {
		return size.(uint64)
	}
	return 0
}

// hostMapFile maps size bytes of f at off over committed or reserved memory
// at addr, copy-on-write (MAP_PRIVATE): what is written there stays in this
// process.
func hostMapFile(addr unsafe.Pointer, size uint64, f *os.File, off int64) error {
	if ps := int64(os.Getpagesize()); off%ps != 0 || int64(size)%ps != 0 {
		return errors.ErrUnsupported
	}
	r, _, e := syscall.Syscall6(syscall.SYS_MMAP, uintptr(addr), uintptr(size), syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_PRIVATE|syscall.MAP_FIXED, f.Fd(), uintptr(off))
	if e != 0 {
		return fmt.Errorf("mmap(file %d at %d): %w", size, off, e)
	}
	if r != uintptr(addr) {
		return fmt.Errorf("mmap moved %#x to %#x", addr, r)
	}
	return nil
}
