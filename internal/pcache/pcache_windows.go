package pcache

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/lockdown"
)

var (
	ntdll                = windows.NewLazySystemDLL("ntdll.dll")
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

func newLock(name, root string) (osLock, error) {
	mname, _ := syscall.UTF16PtrFromString(`Local\` + name)
	if lockdown.Confined() {
		// It may not make named objects, only open those of the server,
		// which has the cache open as long as it runs.
		const mutexAllAccess = 0x1F0001
		mh, err := openNamed("NtOpenMutant", name, mutexAllAccess)
		return osLock(mh), err
	}
	sa, err := lockdown.SharedSecurity(root)
	if err != nil {
		return 0, fmt.Errorf("pcache: %w", err)
	}
	mh, _, err := pCreateMutex.Call(uintptr(unsafe.Pointer(sa)), 0, uintptr(unsafe.Pointer(mname)))
	if mh == 0 {
		return 0, fmt.Errorf("pcache: CreateMutex: %w", err)
	}
	return osLock(mh), nil
}

// openNamed opens the object Local\name with an NT function. OpenMutex and the
// like look for the names of a process with a restricted token elsewhere, in
// the directory Restricted, where that of "Local" is out of reach.
func openNamed(function, name string, access uint32) (uintptr, error) {
	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		return 0, fmt.Errorf("pcache: %w", err)
	}
	dir := `\BaseNamedObjects\`
	if session != 0 {
		dir = fmt.Sprintf(`\Sessions\%d\BaseNamedObjects\`, session)
	}
	path, err := windows.NewNTUnicodeString(dir + name)
	if err != nil {
		return 0, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{ObjectName: path}
	oa.Length = uint32(unsafe.Sizeof(*oa))
	var h uintptr
	if st, _, _ := ntdll.NewProc(function).Call(uintptr(unsafe.Pointer(&h)), uintptr(access), uintptr(unsafe.Pointer(oa))); uint32(st) != 0 {
		return 0, fmt.Errorf("pcache: %s: %w", function, windows.NTStatus(uint32(st)))
	}
	return h, nil
}

func (l osLock) close() { syscall.CloseHandle(syscall.Handle(l)) }

// sharedPersists is false: a section goes with the last process that has it
// open, so a new one is always zero.
const osDefaultMB = 1024 // see DefaultMB

const sharedPersists = false

func recreateShared(name, root string, total uint64, old unsafe.Pointer) (unsafe.Pointer, error) {
	return old, nil
}

// mapShared maps the named section of total bytes, creating it if needed;
// a new one is zeroed. It lasts while some process has it open.
func mapShared(name, root string, total uint64) (unsafe.Pointer, error) {
	sname, _ := syscall.UTF16PtrFromString(`Local\` + name)
	const pageReadWrite, fileMapAllAccess = 0x04, 0xF001F
	var sh uintptr
	if lockdown.Confined() { // see newLock
		var err error
		if sh, err = openNamed("NtOpenSection", name, fileMapAllAccess); err != nil {
			return nil, err
		}
	} else {
		sa, err := lockdown.SharedSecurity(root)
		if err != nil {
			return nil, fmt.Errorf("pcache: %w", err)
		}
		if sh, _, err = pCreateFileMapping.Call(uintptr(syscall.InvalidHandle), uintptr(unsafe.Pointer(sa)), pageReadWrite,
			uintptr(total>>32), uintptr(total&0xFFFFFFFF), uintptr(unsafe.Pointer(sname))); sh == 0 {
			return nil, fmt.Errorf("pcache: CreateFileMapping: %w", err)
		}
	}
	v, _, err := pMapViewOfFile.Call(sh, fileMapAllAccess, 0, 0, 0)
	if v == 0 {
		syscall.CloseHandle(syscall.Handle(sh))
		return nil, fmt.Errorf("pcache: MapViewOfFile: %w", err)
	}
	sections.Store(v, windows.Handle(sh))
	return *(*unsafe.Pointer)(unsafe.Pointer(&v)), nil
}

// sections has the handle of each mapped section, by its address.
var sections sync.Map

// Section returns the section of the cache, and where the data pages
// (DataHost) are in it, for the processes that run guest code without WHP
// (package vm's stubs).
func (c *Cache) Section() (h windows.Handle, off uint64, ok bool) {
	v, ok := sections.Load(uintptr(c.base))
	if !ok {
		return 0, 0, false
	}
	return v.(windows.Handle), c.u64(hDataOff), true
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
	h, _, err := pOpenProcess.Call(queryLimited|syscall.SYNCHRONIZE, 0, uintptr(pid))
	if h == 0 {
		// A confined process (package lockdown) may not open others than
		// confined ones. Better to keep the pages of a process that has
		// ended than to take away those of one that uses them.
		return err == syscall.ERROR_ACCESS_DENIED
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
