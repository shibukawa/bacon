package pcache

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	k32                  = syscall.NewLazyDLL("kernel32.dll")
	pCreateFileMapping   = k32.NewProc("CreateFileMappingW")
	pMapViewOfFile       = k32.NewProc("MapViewOfFile")
	pCreateMutex         = k32.NewProc("CreateMutexW")
	pReleaseMutex        = k32.NewProc("ReleaseMutex")
	pOpenProcess         = k32.NewProc("OpenProcess")
	pGetProcessTimes     = k32.NewProc("GetProcessTimes")
	pGetCurrentProcessID = k32.NewProc("GetCurrentProcessId")
)

// Supported reports whether the cache works on this OS.
const Supported = true

// osLock is a named mutex; it guards the metadata of the section.
type osLock syscall.Handle

func newLock(name string) (osLock, error) {
	mname, _ := syscall.UTF16PtrFromString(`Local\` + name)
	mh, _, err := pCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(mname)))
	if mh == 0 {
		return 0, fmt.Errorf("pcache: CreateMutex: %w", err)
	}
	return osLock(mh), nil
}

func (l osLock) close() { syscall.CloseHandle(syscall.Handle(l)) }

// sharedPersists is false: a section goes with the last process that has it
// open, so a new one is always zero.
const sharedPersists = false

func recreateShared(name string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	return old, nil
}

// mapShared maps the named section of total bytes, creating it if needed;
// a new one is zeroed. It lasts while some process has it open.
func mapShared(name string, total uint64) (unsafe.Pointer, error) {
	sname, _ := syscall.UTF16PtrFromString(`Local\` + name)
	const pageReadWrite = 0x04
	sh, _, err := pCreateFileMapping.Call(uintptr(syscall.InvalidHandle), 0, pageReadWrite,
		uintptr(total>>32), uintptr(total&0xFFFFFFFF), uintptr(unsafe.Pointer(sname)))
	if sh == 0 {
		return nil, fmt.Errorf("pcache: CreateFileMapping: %w", err)
	}
	const fileMapAllAccess = 0xF001F
	v, _, err := pMapViewOfFile.Call(sh, fileMapAllAccess, 0, 0, 0)
	if v == 0 {
		syscall.CloseHandle(syscall.Handle(sh))
		return nil, fmt.Errorf("pcache: MapViewOfFile: %w", err)
	}
	return *(*unsafe.Pointer)(unsafe.Pointer(&v)), nil
}

// lock takes the cross-process mutex. A Windows mutex belongs to the thread
// that took it, and only that thread can release it, so the goroutine stays
// on its thread until unlock: released from another thread, the mutex would
// stay taken and block every process using the cache.
func (c *Cache) lock() {
	runtime.LockOSThread()
	syscall.WaitForSingleObject(syscall.Handle(c.mutex), syscall.INFINITE) // also WAIT_ABANDONED: ours now
}

func (c *Cache) unlock() {
	pReleaseMutex.Call(uintptr(c.mutex))
	runtime.UnlockOSThread()
}

// processAlive reports whether pid is still the process that created slot
// (same creation time).
func processAlive(pid uint32, created uint64) bool {
	const queryLimited = 0x1000
	h, _, _ := pOpenProcess.Call(queryLimited|syscall.SYNCHRONIZE, 0, uintptr(pid))
	if h == 0 {
		return false
	}
	defer syscall.CloseHandle(syscall.Handle(h))
	if ev, _ := syscall.WaitForSingleObject(syscall.Handle(h), 0); ev == syscall.WAIT_OBJECT_0 {
		return false
	}
	return processCreated(uintptr(h)) == created
}

func processCreated(h uintptr) uint64 {
	var ct, et, kt, ut syscall.Filetime
	pGetProcessTimes.Call(h, uintptr(unsafe.Pointer(&ct)), uintptr(unsafe.Pointer(&et)), uintptr(unsafe.Pointer(&kt)), uintptr(unsafe.Pointer(&ut)))
	return uint64(ct.HighDateTime)<<32 | uint64(ct.LowDateTime)
}

// self returns this process's ID and creation time.
func self() (uint32, uint64) {
	pid, _, _ := pGetCurrentProcessID.Call()
	h, _ := syscall.GetCurrentProcess()
	return uint32(pid), processCreated(uintptr(h))
}
