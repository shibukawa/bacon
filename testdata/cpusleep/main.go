// Command cpusleep checks clock_nanosleep on CPU clocks: while another
// thread spins, a sleep on the process's clock, relative or absolute, and
// one on the spinning thread's clock last until that clock advanced as
// much; CLOCK_THREAD_CPUTIME_ID is EOPNOTSUPP (Linux has no nsleep for it)
// and the caller's own thread clock by its ID EINVAL. It prints "ok" or what
// went wrong.
package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func now(clock int) time.Duration {
	var ts unix.Timespec
	if _, _, e := syscall.RawSyscall(syscall.SYS_CLOCK_GETTIME, uintptr(clock), uintptr(unsafe.Pointer(&ts)), 0); e != 0 {
		fail("clock_gettime(%d): %v", clock, e)
	}
	return time.Duration(ts.Nano())
}

func sleep(clock, flags int, d time.Duration) syscall.Errno {
	ts := unix.NsecToTimespec(int64(d))
	_, _, e := syscall.Syscall6(syscall.SYS_CLOCK_NANOSLEEP, uintptr(clock), uintptr(flags), uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
	return e
}

// threadClock is the clock ID of a thread's CPU time (CPUCLOCK_SCHED).
func threadClock(tid int) int { return ^tid<<3 | 4 | 2 }

var sink uint64

func main() {
	runtime.LockOSThread()
	tids := make(chan int)
	go func() {
		runtime.LockOSThread()
		tids <- unix.Gettid()
		for {
			sink++
		}
	}()
	spinner := <-tids
	const process, thread = 2, 3

	if e := sleep(thread, 0, time.Millisecond); e != syscall.EOPNOTSUPP {
		fail("CLOCK_THREAD_CPUTIME_ID: %v", e)
	}
	if e := sleep(threadClock(unix.Gettid()), 0, time.Millisecond); e != syscall.EINVAL {
		fail("its own thread clock: %v", e)
	}
	if e := sleep(-1<<3|3, 0, time.Millisecond); e != syscall.EINVAL {
		fail("a bad clock: %v", e)
	}

	start, wall := now(process), time.Now()
	if e := sleep(process, 0, 200*time.Millisecond); e != 0 {
		fail("relative: %v", e)
	}
	if d := now(process) - start; d < 200*time.Millisecond {
		fail("relative: the process clock advanced %v", d)
	}
	if d := time.Since(wall); d > 2*time.Second {
		fail("relative: slept %v", d)
	}

	end := now(process) + 100*time.Millisecond
	if e := sleep(process, 1, end); e != 0 {
		fail("absolute: %v", e)
	}
	if d := now(process); d < end {
		fail("absolute: woke at %v before %v", d, end)
	}
	if e := sleep(process, 1, end/2); e != 0 {
		fail("absolute in the past: %v", e)
	}

	clk := threadClock(spinner)
	start = now(clk)
	if e := sleep(clk, 0, 100*time.Millisecond); e != 0 {
		fail("the spinner's clock: %v", e)
	}
	if d := now(clk) - start; d < 100*time.Millisecond {
		fail("the spinner's clock advanced %v", d)
	}
	fmt.Println("ok")
}
