// Command robust checks robust futexes: a thread registers a robust list
// (by hand, as glibc and musl do for robust mutexes) and exits holding the
// locks on it. The kernel must mark them FUTEX_OWNER_DIED and wake a waiter,
// for a plain lock, for the one in list_op_pending and for a PI lock, and
// leave a lock of another thread alone. It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	futexWait      = 0
	futexLockPI    = 6
	futexUnlockPI  = 7
	futexWaiters   = 0x80000000
	futexOwnerDied = 0x40000000
)

// The memory: the list head, then entries of 16 bytes: next, then the word
// at futex_offset 8.
type entry struct {
	next uint64
	word uint32
	_    uint32
}

type head struct {
	next    uint64
	offset  int64
	pending uint64
}

// Keep main on the first thread: a goroutine that ends locked to that one
// does not end the thread.
func init() { runtime.LockOSThread() }

func main() {
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	h := (*head)(unsafe.Pointer(&mem[0]))
	e := func(i int) *entry { return (*entry)(unsafe.Pointer(&mem[64+16*i])) }
	addr := func(p unsafe.Pointer) uint64 { return uint64(uintptr(p)) }

	tidc := make(chan uint32)
	exit := make(chan struct{})
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		tid := uint32(syscall.Gettid())
		// 0: held, with a waiter. 1: held, nobody waits. 2: another thread's.
		// 3: in list_op_pending, held. 4: PI, held, PI waiter.
		e(0).word = tid | futexWaiters
		e(1).word = tid
		e(2).word = tid + 1
		e(3).word = tid
		e(4).word = tid
		h.offset = 8
		h.next = addr(unsafe.Pointer(e(0)))
		e(0).next = addr(unsafe.Pointer(e(1)))
		e(1).next = addr(unsafe.Pointer(e(2)))
		e(2).next = addr(unsafe.Pointer(e(4))) | 1 // PI
		e(4).next = addr(unsafe.Pointer(h))
		h.pending = addr(unsafe.Pointer(e(3)))
		if _, _, errno := syscall.RawSyscall(syscall.SYS_SET_ROBUST_LIST, uintptr(unsafe.Pointer(h)), 24, 0); errno != 0 {
			fail("set_robust_list: %v", errno)
		}
		if _, _, errno := syscall.RawSyscall(syscall.SYS_SET_ROBUST_LIST, uintptr(unsafe.Pointer(h)), 23, 0); errno != syscall.EINVAL {
			fail("set_robust_list with a wrong size: %v", errno)
		}
		var got, size uint64
		if _, _, errno := syscall.RawSyscall(syscall.SYS_GET_ROBUST_LIST, 0, uintptr(unsafe.Pointer(&got)), uintptr(unsafe.Pointer(&size))); errno != 0 || got != addr(unsafe.Pointer(h)) || size != 24 {
			fail("get_robust_list: %#x %d %v", got, size, errno)
		}
		tidc <- tid
		<-exit
	}()
	tid := <-tidc

	woken := make(chan syscall.Errno, 1)
	go func() {
		ts := syscall.NsecToTimespec(int64(5 * time.Second))
		_, _, errno := syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(&e(0).word)), futexWait, uintptr(tid|futexWaiters), uintptr(unsafe.Pointer(&ts)), 0, 0)
		woken <- errno
	}()
	piDone := make(chan syscall.Errno, 1)
	go func() {
		runtime.LockOSThread()
		_, _, errno := syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(&e(4).word)), futexLockPI, 0, 0, 0, 0)
		if errno == 0 {
			if w := atomic.LoadUint32(&e(4).word); w&0x3fffffff != uint32(syscall.Gettid()) || w&futexOwnerDied == 0 {
				fail("the PI lock taken after its owner died: %#x", w)
			}
			// It is ours now: unlock it through the kernel.
			if _, _, errno := syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(&e(4).word)), futexUnlockPI, 0, 0, 0, 0); errno != 0 {
				fail("unlock PI: %v", errno)
			}
		}
		piDone <- errno
	}()
	time.Sleep(200 * time.Millisecond) // let them wait
	close(exit)

	if errno := <-woken; errno != 0 && errno != syscall.EAGAIN {
		fail("the waiter was not woken: %v (%#x %#x %#x %#x %#x)", errno, e(0).word, e(1).word, e(2).word, e(3).word, e(4).word)
	}
	select {
	case errno := <-piDone:
		if errno != 0 {
			fail("FUTEX_LOCK_PI: %v", errno)
		}
	case <-time.After(5 * time.Second):
		fail("the PI waiter was not woken")
	}
	for i, want := range []uint32{futexWaiters | futexOwnerDied, futexOwnerDied, tid + 1, futexOwnerDied, 0} {
		if got := atomic.LoadUint32(&e(i).word); got != want {
			fail("lock %d: %#x, want %#x", i, got, want)
		}
	}
	fmt.Println("ok")
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
