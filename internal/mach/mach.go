//go:build darwin && arm64

// Package mach calls the Mach interfaces of macOS without cgo: ports and
// messages, memory entries and mappings in other tasks, exception ports and
// thread states. It serves the backend that runs guest code in a stub
// process (internal/vm/stub_darwin_arm64.go).
package mach

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Port is a Mach port name.
type Port = uint32

// Error is a kern_return_t.
type Error int32

func (e Error) Error() string {
	load()
	return fmt.Sprintf("mach: %s (%#x)", goString(errorString(int32(e))), int32(e))
}

func check(k int32) error {
	if k != 0 {
		return Error(k)
	}
	return nil
}

// Protections.
const (
	ProtRead  = 1
	ProtWrite = 2
	ProtExec  = 4
	ProtAll   = 7
)

// Flags of VMMap.
const (
	Anywhere  = 0x0001
	Fixed     = 0x0000
	Overwrite = 0x4000
)

// Port rights and message bits.
const (
	RightReceive        = 1
	msgTypeMakeSend     = 20
	msgTypeCopySend     = 19
	msgTypeMoveSendOnce = 18
	sendMsg             = 1
	rcvMsg              = 2
	rcvLarge            = 4
	rcvTimeout          = 0x100
	sendTimeout         = 0x10
)

// Exception types, masks and behaviors.
const (
	ExcBadAccess      = 1
	ExcBadInstruction = 2
	ExcArithmetic     = 3
	ExcSoftware       = 5
	ExcBreakpoint     = 6

	MaskBadAccess      = 1 << ExcBadAccess
	MaskBadInstruction = 1 << ExcBadInstruction
	MaskArithmetic     = 1 << ExcArithmetic
	MaskSoftware       = 1 << ExcSoftware
	MaskBreakpoint     = 1 << ExcBreakpoint

	BehaviorState = 2
	CodesBit      = 0x80000000 // MACH_EXCEPTION_CODES
)

// Thread state flavors.
const (
	FlavorThread    = 6  // ARM_THREAD_STATE64
	FlavorException = 7  // ARM_EXCEPTION_STATE64
	FlavorNEON      = 17 // ARM_NEON_STATE64
)

// ThreadState is arm_thread_state64_t.
type ThreadState struct {
	X    [29]uint64
	FP   uint64
	LR   uint64
	SP   uint64
	PC   uint64
	CPSR uint32
	Pad  uint32
}

const threadStateCount = uint32(unsafe.Sizeof(ThreadState{}) / 4)

// NEONState is arm_neon_state64_t (16-byte aligned in C, hence the pad).
type NEONState struct {
	V    [32][2]uint64
	FPSR uint32
	FPCR uint32
	_    [2]uint32
}

const neonStateCount = uint32(unsafe.Sizeof(NEONState{}) / 4)

// ExceptionState is arm_exception_state64_t.
type ExceptionState struct {
	FAR       uint64
	ESR       uint32
	Exception uint32
}

const exceptionStateCount = uint32(unsafe.Sizeof(ExceptionState{}) / 4)

var (
	loadOnce sync.Once
	taskSelf Port

	errorString         func(int32) *byte
	portAllocate        func(task Port, right uint32, name *Port) int32
	portInsertRight     func(task, name, poly Port, polyType uint32) int32
	portDeallocate      func(task, name Port) int32
	portModRefs         func(task, name Port, right uint32, delta int32) int32
	portType            func(task, name Port, ptype *uint32) int32
	makeMemoryEntry     func(task Port, size *uint64, off uint64, perm int32, handle *Port, parent Port) int32
	vmMap               func(task Port, addr *uint64, size, mask uint64, flags int32, obj Port, off uint64, copy int32, cur, max int32, inh uint32) int32
	vmMapLocal          func(task Port, addr *unsafe.Pointer, size, mask uint64, flags int32, obj Port, off uint64, copy int32, cur, max int32, inh uint32) int32
	vmDeallocate        func(task Port, addr, size uint64) int32
	vmProtect           func(task Port, addr, size uint64, setMax int32, prot int32) int32
	vmRead              func(task Port, addr, size uint64, data unsafe.Pointer, outSize *uint64) int32
	taskSetExcPorts     func(task Port, mask uint32, port Port, behavior uint32, flavor int32) int32
	threadSetExcPorts   func(thread Port, mask uint32, port Port, behavior uint32, flavor int32) int32
	threadCreateRunning func(task Port, flavor int32, state unsafe.Pointer, count uint32, thread *Port) int32
	threadGetState      func(thread Port, flavor int32, state unsafe.Pointer, count *uint32) int32
	threadSetState      func(thread Port, flavor int32, state unsafe.Pointer, count uint32) int32
	threadSuspend       func(thread Port) int32
	threadResume        func(thread Port) int32
	threadAbort         func(thread Port) int32
	threadTerminate     func(thread Port) int32
	threadInfo          func(thread Port, flavor int32, info unsafe.Pointer, count *uint32) int32
	machMsg             func(msg unsafe.Pointer, option int32, sendSize, rcvSize uint32, rcvName Port, timeout uint32, notify Port) int32
	machMsgDestroy      func(msg unsafe.Pointer)
	spawnattrInit       func(attr *uintptr) int32
	spawnattrDestroy    func(attr *uintptr) int32
	spawnattrSetPort    func(attr *uintptr, port Port, which int32) int32
	posixSpawn          func(pid *int32, path *byte, actions unsafe.Pointer, attr *uintptr, argv, envp unsafe.Pointer) int32
	ulockWake           func(op uint32, addr unsafe.Pointer, value uint64) int32
	icacheInvalidate    func(start unsafe.Pointer, size uintptr)
)

func load() {
	loadOnce.Do(func() {
		lib := uintptr(purego.RTLD_DEFAULT)
		reg := func(fn any, name string) { purego.RegisterLibFunc(fn, lib, name) }
		var selfTrap func() Port
		reg(&selfTrap, "task_self_trap")
		taskSelf = selfTrap()
		reg(&errorString, "mach_error_string")
		reg(&portAllocate, "mach_port_allocate")
		reg(&portInsertRight, "mach_port_insert_right")
		reg(&portDeallocate, "mach_port_deallocate")
		reg(&portModRefs, "mach_port_mod_refs")
		reg(&portType, "mach_port_type")
		reg(&makeMemoryEntry, "mach_make_memory_entry_64")
		reg(&vmMap, "mach_vm_map")
		reg(&vmMapLocal, "mach_vm_map")
		reg(&vmDeallocate, "mach_vm_deallocate")
		reg(&vmProtect, "mach_vm_protect")
		reg(&vmRead, "mach_vm_read_overwrite")
		reg(&taskSetExcPorts, "task_set_exception_ports")
		reg(&threadSetExcPorts, "thread_set_exception_ports")
		reg(&threadCreateRunning, "thread_create_running")
		reg(&threadGetState, "thread_get_state")
		reg(&threadSetState, "thread_set_state")
		reg(&threadSuspend, "thread_suspend")
		reg(&threadResume, "thread_resume")
		reg(&threadAbort, "thread_abort")
		reg(&threadTerminate, "thread_terminate")
		reg(&threadInfo, "thread_info")
		reg(&machMsg, "mach_msg")
		reg(&machMsgDestroy, "mach_msg_destroy")
		reg(&spawnattrInit, "posix_spawnattr_init")
		reg(&spawnattrDestroy, "posix_spawnattr_destroy")
		reg(&spawnattrSetPort, "posix_spawnattr_setspecialport_np")
		reg(&posixSpawn, "posix_spawn")
		reg(&ulockWake, "__ulock_wake")
		reg(&icacheInvalidate, "sys_icache_invalidate")
	})
}

func goString(p *byte) string {
	if p == nil {
		return ""
	}
	var n int
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

// TaskSelf returns this task's port.
func TaskSelf() Port {
	load()
	return taskSelf
}

// NewReceivePort makes a port with a receive right and a send right.
func NewReceivePort() (Port, error) {
	load()
	var p Port
	if err := check(portAllocate(taskSelf, RightReceive, &p)); err != nil {
		return 0, err
	}
	if err := check(portInsertRight(taskSelf, p, p, msgTypeMakeSend)); err != nil {
		portModRefs(taskSelf, p, RightReceive, -1)
		return 0, err
	}
	return p, nil
}

// DestroyPort removes the receive right and the send right of a port made
// by NewReceivePort.
func DestroyPort(p Port) {
	load()
	portDeallocate(taskSelf, p)
	portModRefs(taskSelf, p, RightReceive, -1)
}

// Deallocate releases a send right (such as a task or thread port).
func Deallocate(p Port) {
	load()
	portDeallocate(taskSelf, p)
}

// NewMemoryEntry makes a named memory entry of size bytes (zero filled)
// that can be mapped into several tasks.
func NewMemoryEntry(size uint64) (Port, error) {
	load()
	var h Port
	const namedCreate = 0x20000 // MAP_MEM_NAMED_CREATE
	sz := size
	if err := check(makeMemoryEntry(taskSelf, &sz, 0, namedCreate|ProtAll, &h, 0)); err != nil {
		return 0, err
	}
	return h, nil
}

// MemoryEntryOf makes a memory entry of [addr, addr+size) of this
// process's memory, as it is mapped (shared memory stays shared), that other
// tasks can map with at most prot.
func MemoryEntryOf(addr, size uint64, prot int32) (Port, error) {
	load()
	var h Port
	sz := size
	if err := check(makeMemoryEntry(taskSelf, &sz, addr, prot, &h, 0)); err != nil {
		return 0, err
	}
	if sz < size {
		Deallocate(h)
		return 0, fmt.Errorf("mach: memory entry of %d bytes, not %d", sz, size)
	}
	return h, nil
}

// Map maps [off, off+size) of a memory entry into task at addr (Fixed, with
// Overwrite) or anywhere, and returns the address.
func Map(task Port, addr, size uint64, flags int32, entry Port, off uint64, cur, max int32) (uint64, error) {
	load()
	a := addr
	if err := check(vmMap(task, &a, size, 0, flags, entry, off, 0, cur, max, 0)); err != nil {
		return 0, err
	}
	return a, nil
}

// MapLocal maps [off, off+size) of a memory entry into this process,
// readable and writable, and returns it.
func MapLocal(entry Port, off, size uint64) ([]byte, error) {
	load()
	var p unsafe.Pointer
	if err := check(vmMapLocal(taskSelf, &p, size, 0, Anywhere, entry, off, 0, ProtRead|ProtWrite, ProtAll, 0)); err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(p), size), nil
}

// UnmapLocal removes a mapping made by MapLocal.
func UnmapLocal(b []byte) {
	load()
	vmDeallocate(taskSelf, uint64(uintptr(unsafe.Pointer(&b[0]))), uint64(len(b)))
}

// Unmap removes [addr, addr+size) from task.
func Unmap(task Port, addr, size uint64) error {
	load()
	return check(vmDeallocate(task, addr, size))
}

// Protect changes the protection of [addr, addr+size) in task.
func Protect(task Port, addr, size uint64, prot int32) error {
	load()
	return check(vmProtect(task, addr, size, 0, prot))
}

// SetTaskExceptionPorts sends the task's exceptions of mask to port.
func SetTaskExceptionPorts(task Port, mask uint32, port Port, behavior uint32, flavor int32) error {
	load()
	return check(taskSetExcPorts(task, mask, port, behavior, flavor))
}

// SetThreadExceptionPorts sends the thread's exceptions of mask to port.
func SetThreadExceptionPorts(thread Port, mask uint32, port Port, behavior uint32, flavor int32) error {
	load()
	return check(threadSetExcPorts(thread, mask, port, behavior, flavor))
}

// CreateThread makes a thread in task that starts with st.
func CreateThread(task Port, st *ThreadState) (Port, error) {
	load()
	var t Port
	if err := check(threadCreateRunning(task, FlavorThread, unsafe.Pointer(st), threadStateCount, &t)); err != nil {
		return 0, err
	}
	return t, nil
}

func GetThreadState(t Port, st *ThreadState) error {
	load()
	n := threadStateCount
	return check(threadGetState(t, FlavorThread, unsafe.Pointer(st), &n))
}

func SetThreadState(t Port, st *ThreadState) error {
	load()
	return check(threadSetState(t, FlavorThread, unsafe.Pointer(st), threadStateCount))
}

func GetNEONState(t Port, st *NEONState) error {
	load()
	n := neonStateCount
	return check(threadGetState(t, FlavorNEON, unsafe.Pointer(st), &n))
}

func SetNEONState(t Port, st *NEONState) error {
	load()
	return check(threadSetState(t, FlavorNEON, unsafe.Pointer(st), neonStateCount))
}

func GetExceptionState(t Port, st *ExceptionState) error {
	load()
	n := exceptionStateCount
	return check(threadGetState(t, FlavorException, unsafe.Pointer(st), &n))
}

func SuspendThread(t Port) error { load(); return check(threadSuspend(t)) }
func ResumeThread(t Port) error  { load(); return check(threadResume(t)) }
func AbortThread(t Port) error   { load(); return check(threadAbort(t)) }

// TerminateThread ends a thread. It takes the send right t (thread_terminate
// moves it: thread_act_consume_ref_t), also when the thread could not be
// ended, unless the request was not sent at all; then it releases t here.
// Either way the caller must not use or release the name t again: the
// name may already be another right's, of any thread of bacon.
func TerminateThread(t Port) error {
	load()
	err := check(threadTerminate(t))
	if err != nil && isSendError(err) {
		portDeallocate(taskSelf, t)
	}
	return err
}

// isSendError reports a MACH_SEND_* error: the message was not sent, and
// the rights it was to move are still the sender's.
func isSendError(err error) bool {
	e, ok := err.(Error)
	return ok && uint32(e)&^0x3FFF == 0x10000000
}

// Thread run states (thread_basic_info.run_state).
const (
	ThreadRunning  = 1
	ThreadStopped  = 2
	ThreadWaiting  = 3
	ThreadUninterr = 4
	ThreadHalted   = 5
)

// ThreadRunState returns the thread's run state and suspend count.
func ThreadRunState(t Port) (state, suspends int32, err error) {
	load()
	var info [10]int32 // thread_basic_info
	n := uint32(len(info))
	const basicInfo = 3
	if err := check(threadInfo(t, basicInfo, unsafe.Pointer(&info[0]), &n)); err != nil {
		return 0, 0, err
	}
	return info[6], info[8], nil
}

// Spawn starts path with argv and an empty environment, its bootstrap port
// set to bootstrap, and returns its PID.
func Spawn(path string, argv []string, bootstrap Port) (int, error) {
	load()
	var attr uintptr
	if r := spawnattrInit(&attr); r != 0 {
		return 0, fmt.Errorf("posix_spawnattr_init: errno %d", r)
	}
	defer spawnattrDestroy(&attr)
	const taskBootstrapPort = 4
	if r := spawnattrSetPort(&attr, bootstrap, taskBootstrapPort); r != 0 {
		return 0, fmt.Errorf("posix_spawnattr_setspecialport_np: errno %d", r)
	}
	cstr := func(s string) *byte { b := append([]byte(s), 0); return &b[0] }
	args := make([]*byte, 0, len(argv)+1)
	for _, a := range argv {
		args = append(args, cstr(a))
	}
	args = append(args, nil)
	env := []*byte{nil}
	var pid int32
	if r := posixSpawn(&pid, cstr(path), nil, &attr, unsafe.Pointer(&args[0]), unsafe.Pointer(&env[0])); r != 0 {
		return 0, fmt.Errorf("posix_spawn %s: errno %d", path, r)
	}
	return int(pid), nil
}

// Header is mach_msg_header_t.
type Header struct {
	Bits    uint32
	Size    uint32
	Remote  Port
	Local   Port
	Voucher Port
	ID      int32
}

// Receive receives a message on port into buf. timeoutMS < 0 waits
// forever. It returns the message's size.
func Receive(buf []byte, port Port, timeoutMS int) (int, error) {
	load()
	opt := int32(rcvMsg | rcvLarge)
	to := uint32(0)
	if timeoutMS >= 0 {
		opt |= rcvTimeout
		to = uint32(timeoutMS)
	}
	if err := check(machMsg(unsafe.Pointer(&buf[0]), opt, 0, uint32(len(buf)), port, to, 0)); err != nil {
		return 0, err
	}
	h := (*Header)(unsafe.Pointer(&buf[0]))
	return int(h.Size), nil
}

// Destroy releases the rights a received message in buf carries. A
// sender waiting for a reply gets an error at once.
func Destroy(buf []byte) {
	load()
	machMsgDestroy(unsafe.Pointer(&buf[0]))
}

// Send sends the message in buf (its header's Size bytes).
func Send(buf []byte) error {
	load()
	h := (*Header)(unsafe.Pointer(&buf[0]))
	return check(machMsg(unsafe.Pointer(&buf[0]), sendMsg, h.Size, 0, 0, 0, 0))
}

// SendEmpty sends a message with no body and the given ID to port, if
// that can be done without waiting (a full queue drops it).
func SendEmpty(port Port, id int32) error {
	load()
	var buf [24]byte
	h := (*Header)(unsafe.Pointer(&buf[0]))
	*h = Header{Bits: msgTypeCopySend, Size: 24, Remote: port, ID: id}
	return check(machMsg(unsafe.Pointer(&buf[0]), sendMsg|sendTimeout, 24, 0, 0, 0, 0))
}

// ErrTimedOut is MACH_RCV_TIMED_OUT.
const ErrTimedOut = Error(0x10004003)

// InsertSendRight gives task a send right to port (ours, with a receive
// right) under name.
func InsertSendRight(task, name, port Port) error {
	load()
	return check(portInsertRight(task, name, port, msgTypeMakeSend))
}

// ThreadID returns the system-wide ID of a thread (what thread_selfid
// returns to the thread itself).
func ThreadID(t Port) (uint64, error) {
	load()
	var info [3]uint64 // thread_identifier_info
	n := uint32(len(info) * 2)
	const identifierInfo = 4
	if err := check(threadInfo(t, identifierInfo, unsafe.Pointer(&info[0]), &n)); err != nil {
		return 0, err
	}
	return info[0], nil
}

// ULockShared is UL_COMPARE_AND_WAIT_SHARED: a wait on a 32-bit word in
// memory shared between processes.
const ULockShared = 3

// ULockWake wakes the threads (of any process) that wait on the shared
// word at addr.
func ULockWake(addr unsafe.Pointer) {
	load()
	const wakeAll = 0x100 // ULF_WAKE_ALL
	ulockWake(ULockShared|wakeAll, addr, 0)
}

// ICacheInvalidate makes code written at [p, p+n) visible to instruction
// fetches, through any mapping.
func ICacheInvalidate(p unsafe.Pointer, n int) {
	load()
	icacheInvalidate(p, uintptr(n))
}
