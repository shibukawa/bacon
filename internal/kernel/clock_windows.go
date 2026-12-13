package kernel

import (
	"math/bits"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Go's clocks move in steps of 0.5 to 1 ms on Windows. That is too coarse for
// programs that measure short times, such as traces. The functions below have
// the resolution of the performance counter, mostly 100 ns.

var (
	queryCounter = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryPerformanceCounter")
	counterFreq  = func() (f uint64) {
		windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryPerformanceFrequency").Call(uintptr(unsafe.Pointer(&f)))
		return max(f, 1)
	}()
	counterBoot = counter()
)

func counter() (c uint64) {
	syscall.SyscallN(queryCounter.Addr(), uintptr(unsafe.Pointer(&c)))
	return c
}

// monotonicNow is the time since this process started, plus some uptime.
func monotonicNow() time.Duration {
	hi, lo := bits.Mul64(counter()-counterBoot, 1e9)
	ns, _ := bits.Div64(hi, lo, counterFreq)
	return time.Duration(ns) + 1000*time.Second
}

// preciseNow is the wall clock in Unix nanoseconds.
func preciseNow() int64 {
	var f windows.Filetime
	windows.GetSystemTimePreciseAsFileTime(&f)
	return f.Nanoseconds()
}
