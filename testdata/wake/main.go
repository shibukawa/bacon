// Command wake checks that a wake-up left over from a signal does not end a
// later sleep or futex wait early. It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	wait        = 300 * time.Millisecond
	futexWait   = 0
	privateFlag = 128
)

func main() {
	runtime.LockOSThread()
	// A blocked signal sent to this thread wakes it but interrupts nothing.
	set := uint64(1) << (syscall.SIGUSR1 - 1)
	if _, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, 0, uintptr(unsafe.Pointer(&set)), 0, 8, 0, 0); e != 0 {
		fail("rt_sigprocmask: %v", e)
	}
	ts := syscall.NsecToTimespec(int64(wait))

	leaveWake()
	start := time.Now()
	_, _, e := syscall.Syscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
	if d := time.Since(start); e != 0 || d < wait {
		fail("nanosleep(%v) = %v after %v", wait, e, d)
	}

	leaveWake()
	var word uint32
	start = time.Now()
	_, _, e = syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(&word)), futexWait|privateFlag, 0, uintptr(unsafe.Pointer(&ts)), 0, 0)
	if d := time.Since(start); e != syscall.ETIMEDOUT || d < wait {
		fail("futex wait of %v = %v after %v", wait, e, d)
	}
	fmt.Println("ok")
}

func leaveWake() {
	if _, _, e := syscall.RawSyscall(syscall.SYS_TGKILL, uintptr(os.Getpid()), uintptr(syscall.Gettid()), uintptr(syscall.SIGUSR1)); e != 0 {
		fail("tgkill: %v", e)
	}
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
