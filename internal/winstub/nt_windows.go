// Package winstub runs guest code in stub processes on Windows: processes
// that bacon debugs, whose memory it maps and whose threads it drives with
// the debug API, without the Windows Hypervisor Platform. It is to Windows
// what internal/mach is to macOS (see docs/windows-without-whp.md).
package winstub

import (
	"errors"
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ntdll      = windows.NewLazySystemDLL("ntdll.dll")
	kernel32   = windows.NewLazySystemDLL("kernel32.dll")
	kernelbase = windows.NewLazySystemDLL("kernelbase.dll")

	procNtCreateDebugObject  = ntdll.NewProc("NtCreateDebugObject")
	procNtDebugActiveProcess = ntdll.NewProc("NtDebugActiveProcess")
	procNtWaitForDebugEvent  = ntdll.NewProc("NtWaitForDebugEvent")
	procNtDebugContinue      = ntdll.NewProc("NtDebugContinue")
	procNtSuspendThread      = ntdll.NewProc("NtSuspendThread")
	procNtResumeThread       = ntdll.NewProc("NtResumeThread")

	procGetThreadContext      = kernel32.NewProc("GetThreadContext")
	procSetThreadContext      = kernel32.NewProc("SetThreadContext")
	procVirtualFreeEx         = kernel32.NewProc("VirtualFreeEx")
	procVirtualProtectEx      = kernel32.NewProc("VirtualProtectEx")
	procFlushInstructionCache = kernel32.NewProc("FlushInstructionCache")
	procWaitForMultipleObjs   = kernel32.NewProc("WaitForMultipleObjects")

	procVirtualAlloc2    = kernelbase.NewProc("VirtualAlloc2")
	procMapViewOfFile3   = kernelbase.NewProc("MapViewOfFile3")
	procUnmapViewOfFile2 = kernelbase.NewProc("UnmapViewOfFile2")
)

const (
	memReservePlaceholder   = 0x00040000
	memReplacePlaceholder   = 0x00004000
	memPreservePlaceholder  = 0x00000002
	memCoalescePlaceholders = 0x00000001

	debugKillOnClose = 0x1
	debugAllAccess   = 0x1F000F
	dbgContinue      = 0x00010002
	dbgNotHandled    = 0x80010001

	statusTimeout     = 0x00000102
	statusAlerted     = 0x00000101
	statusUserAPC     = 0x000000C0
	statusPending     = 0x00000103
	waitObject0       = 0
	waitObjectTimeout = 0x102
)

// Exception codes.
const (
	StatusBreakpoint    = 0x80000003
	StatusSingleStep    = 0x80000004
	StatusAccessViol    = 0xC0000005
	StatusInPageError   = 0xC0000006
	StatusIllegalInsn   = 0xC000001D
	StatusPrivInsn      = 0xC0000096
	StatusDatatypeMis   = 0x80000002
	StatusIntDivZero    = 0xC0000094
	StatusStackOverflow = 0xC00000FD
)

// NTError is a failed NT call.
type NTError struct {
	Op     string
	Status uint32
}

func (e *NTError) Error() string {
	return fmt.Sprintf("%s: %v (status %#x)", e.Op, windows.NTStatus(e.Status), e.Status)
}

func ntCheck(op string, st uintptr) error {
	if uint32(st)&0x80000000 == 0 {
		return nil
	}
	return &NTError{Op: op, Status: uint32(st)}
}

// Debug states of DBGUI_WAIT_STATE_CHANGE.NewState.
const (
	stateCreateThread = 2
	stateCreateProc   = 3
	stateExitThread   = 4
	stateExitProc     = 5
	stateException    = 6
	stateBreakpoint   = 7
	stateSingleStep   = 8
	stateLoadDll      = 9
	stateUnloadDll    = 10
)

// Event is a debug event of a stub (DBGUI_WAIT_STATE_CHANGE, the parts that
// matter).
type Event struct {
	State uint32
	PID   uint32
	TID   uint32
	// For exceptions: the code, the address, and the first parameters
	// (for an access violation, the kind of access, 0 read, 1 write, 8
	// execute, and the address).
	Code        uint32
	Addr        uint64
	Info        [2]uint64
	FirstChance bool
}

// IsException reports whether the event is an exception (which leaves the
// thread stopped until Continue).
func (e *Event) IsException() bool {
	return e.State == stateException || e.State == stateBreakpoint || e.State == stateSingleStep
}

// Exited reports whether the process exited.
func (e *Event) Exited() bool { return e.State == stateExitProc }

const waitStateSize = 1024 // DBGUI_WAIT_STATE_CHANGE is smaller

func parseEvent(b *[waitStateSize]byte) Event {
	u32 := func(o int) uint32 { return *(*uint32)(unsafe.Pointer(&b[o])) }
	u64 := func(o int) uint64 { return *(*uint64)(unsafe.Pointer(&b[o])) }
	ev := Event{State: u32(0), PID: uint32(u64(8)), TID: uint32(u64(16))}
	switch ev.State {
	case stateException, stateBreakpoint, stateSingleStep:
		ev.Code = u32(24)
		ev.Addr = u64(40)
		ev.Info = [2]uint64{u64(56), u64(64)}
		ev.FirstChance = u32(176) != 0
	case stateCreateProc:
		// The wait opened handles to the process, its thread and its image
		// file for us.
		closeHandles(u64(24), u64(32), u64(48))
	case stateCreateThread, stateLoadDll:
		closeHandles(u64(24))
	}
	return ev
}

func closeHandles(hs ...uint64) {
	for _, h := range hs {
		if h != 0 {
			windows.CloseHandle(windows.Handle(h))
		}
	}
}

// DebugObject receives the debug events of the processes attached to it.
// Closing it kills them.
type DebugObject windows.Handle

func NewDebugObject() (DebugObject, error) {
	var h windows.Handle
	st, _, _ := procNtCreateDebugObject.Call(uintptr(unsafe.Pointer(&h)), debugAllAccess, 0, debugKillOnClose)
	if err := ntCheck("NtCreateDebugObject", st); err != nil {
		return 0, err
	}
	return DebugObject(h), nil
}

func (d DebugObject) Close() { windows.CloseHandle(windows.Handle(d)) }

// Handle returns the object's handle, which is signaled while events wait.
func (d DebugObject) Handle() windows.Handle { return windows.Handle(d) }

// Attach makes proc report its debug events to d.
func (d DebugObject) Attach(proc windows.Handle) error {
	st, _, _ := procNtDebugActiveProcess.Call(uintptr(proc), uintptr(d))
	return ntCheck("NtDebugActiveProcess", st)
}

// Wait waits up to timeout (negative: forever) for the next event; ok is
// false if none came.
func (d DebugObject) Wait(timeout time.Duration) (ev Event, ok bool, err error) {
	var b [waitStateSize]byte
	var t *int64 // forever
	if timeout >= 0 {
		t = new(-int64(timeout / 100)) // relative, in 100 ns
	}
	// The pointers are converted in the call itself: only then does what
	// they point to stay where it is (a stack moves as it grows).
	st, _, _ := procNtWaitForDebugEvent.Call(uintptr(d), 0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(&b)))
	switch uint32(st) {
	case 0:
		return parseEvent(&b), true, nil
	case statusTimeout, statusAlerted, statusUserAPC:
		return Event{}, false, nil
	}
	return Event{}, false, ntCheck("NtWaitForDebugEvent", st)
}

// Continue lets the process of ev go on after the event.
func (d DebugObject) Continue(ev *Event) error { return d.cont(ev, dbgContinue) }

// PassOn lets the process of ev, an exception, deal with it: the kernel
// puts the thread's context on its stack and runs KiUserExceptionDispatcher
// (or, the second time, ends the process).
func (d DebugObject) PassOn(ev *Event) error { return d.cont(ev, dbgNotHandled) }

func (d DebugObject) cont(ev *Event, how uintptr) error {
	cid := [2]uint64{uint64(ev.PID), uint64(ev.TID)}
	st, _, _ := procNtDebugContinue.Call(uintptr(d), uintptr(unsafe.Pointer(&cid[0])), how)
	return ntCheck("NtDebugContinue", st)
}

// WaitAny waits for one of hs to be signaled, up to timeout (negative:
// forever), and returns its index, or -1 on a timeout.
func WaitAny(hs []windows.Handle, timeout time.Duration) (int, error) {
	ms := uint32(windows.INFINITE)
	if timeout >= 0 {
		ms = uint32(timeout / time.Millisecond)
	}
	// Not windows.WaitForMultipleObjects: it hands the address of hs on as a
	// uintptr, and if the stack grows on the way, hs moves with it, and the
	// kernel reads the handles from where they were.
	r1, _, err := procWaitForMultipleObjs.Call(uintptr(len(hs)), uintptr(unsafe.Pointer(unsafe.SliceData(hs))), 0, uintptr(ms))
	r := uint32(r1)
	switch {
	case r == waitObjectTimeout:
		return -1, nil
	case r < uint32(len(hs)):
		return int(r), nil
	}
	return 0, fmt.Errorf("WaitForMultipleObjects: %w", err)
}

func SuspendThread(h windows.Handle) error {
	var prev uint32
	st, _, _ := procNtSuspendThread.Call(uintptr(h), uintptr(unsafe.Pointer(&prev)))
	return ntCheck("NtSuspendThread", st)
}

func ResumeThread(h windows.Handle) error {
	var prev uint32
	st, _, _ := procNtResumeThread.Call(uintptr(h), uintptr(unsafe.Pointer(&prev)))
	return ntCheck("NtResumeThread", st)
}

// Memory of another process.

// Reserve reserves [addr, addr+size) of proc as one placeholder.
func Reserve(proc windows.Handle, addr, size uint64) error {
	r, _, e := procVirtualAlloc2.Call(uintptr(proc), uintptr(addr), uintptr(size), windows.MEM_RESERVE|memReservePlaceholder, windows.PAGE_NOACCESS, 0, 0)
	if r == 0 {
		return fmt.Errorf("VirtualAlloc2(placeholder %#x+%#x): %w", addr, size, e)
	}
	if uint64(r) != addr {
		return fmt.Errorf("VirtualAlloc2(placeholder %#x+%#x) returned %#x", addr, size, r)
	}
	return nil
}

// Split makes [addr, addr+size), part of a placeholder, a placeholder of its
// own.
func Split(proc windows.Handle, addr, size uint64) error {
	r, _, e := procVirtualFreeEx.Call(uintptr(proc), uintptr(addr), uintptr(size), windows.MEM_RELEASE|memPreservePlaceholder)
	if r == 0 {
		return fmt.Errorf("VirtualFreeEx(split %#x+%#x): %w", addr, size, e)
	}
	return nil
}

// Coalesce merges the placeholders that tile [addr, addr+size).
func Coalesce(proc windows.Handle, addr, size uint64) error {
	r, _, e := procVirtualFreeEx.Call(uintptr(proc), uintptr(addr), uintptr(size), windows.MEM_RELEASE|memCoalescePlaceholders)
	if r == 0 {
		return fmt.Errorf("VirtualFreeEx(coalesce %#x+%#x): %w", addr, size, e)
	}
	return nil
}

// MapView replaces the placeholder [addr, addr+size) of proc with a view of
// section at off.
func MapView(section, proc windows.Handle, addr, size, off uint64, prot uint32) error {
	r, _, e := procMapViewOfFile3.Call(uintptr(section), uintptr(proc), uintptr(addr), uintptr(off), uintptr(size), memReplacePlaceholder, uintptr(prot), 0, 0)
	if r == 0 {
		return fmt.Errorf("MapViewOfFile3(%#x+%#x at %#x, prot %#x): %w", addr, size, off, prot, e)
	}
	return nil
}

// UnmapView turns the view at addr (its start) back into a placeholder.
func UnmapView(proc windows.Handle, addr uint64) error {
	r, _, e := procUnmapViewOfFile2.Call(uintptr(proc), uintptr(addr), memPreservePlaceholder)
	if r == 0 {
		return fmt.Errorf("UnmapViewOfFile2(%#x): %w", addr, e)
	}
	return nil
}

// Protect changes the protection of [addr, addr+size), in a view, to prot.
func Protect(proc windows.Handle, addr, size uint64, prot uint32) error {
	var old uint32
	r, _, e := procVirtualProtectEx.Call(uintptr(proc), uintptr(addr), uintptr(size), uintptr(prot), uintptr(unsafe.Pointer(&old)))
	if r == 0 {
		return fmt.Errorf("VirtualProtectEx(%#x+%#x, %#x): %w", addr, size, prot, e)
	}
	return nil
}

// FlushICache makes proc fetch [addr, addr+size) anew.
func FlushICache(proc windows.Handle, addr, size uint64) {
	procFlushInstructionCache.Call(uintptr(proc), uintptr(addr), uintptr(size))
}

// NewSection makes a section of size bytes backed by the paging file, which
// views may map readable, writable and executable.
func NewSection(size uint64) (windows.Handle, error) {
	h, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_EXECUTE_READWRITE, uint32(size>>32), uint32(size), nil)
	if err != nil {
		return 0, fmt.Errorf("CreateFileMapping(%d): %w", size, err)
	}
	return h, nil
}

var errShort = errors.New("winstub: short read")

// Query describes the region of proc's memory at addr (for diagnosis).
func Query(proc windows.Handle, addr uint64) string {
	var mi windows.MemoryBasicInformation
	if err := windows.VirtualQueryEx(proc, uintptr(addr), &mi, unsafe.Sizeof(mi)); err != nil {
		return err.Error()
	}
	return fmt.Sprintf("base %#x alloc %#x size %#x state %#x type %#x prot %#x", mi.BaseAddress, mi.AllocationBase, mi.RegionSize, mi.State, mi.Type, mi.Protect)
}
