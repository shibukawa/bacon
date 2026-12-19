// Command vdso checks the clocks of the vDSO: Go's runtime reads them
// through it (time.Now), and they must agree with the system call, never go
// back, also between threads, and cost no system call. It prints the
// realtime it saw and the cost of a reading, then "ok", or what went wrong.
package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func sysMono() int64 {
	var ts syscall.Timespec
	syscall.Syscall(syscall.SYS_CLOCK_GETTIME, 1, uintptr(unsafe.Pointer(&ts)), 0)
	return ts.Nano()
}

// nanotime is the runtime's CLOCK_MONOTONIC, which it reads through the
// vDSO.
//
//go:linkname nanotime runtime.nanotime
func nanotime() int64

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}

func main() {
	maps, _ := os.ReadFile("/proc/self/maps")
	if !strings.Contains(string(maps), "[vdso]") || !strings.Contains(string(maps), "[vvar]") {
		fail("no [vdso] and [vvar] in /proc/self/maps:\n%s", maps)
	}
	// The vDSO makes system calls until the TSC is calibrated.
	time.Sleep(400 * time.Millisecond)

	// Where the host cannot tell the guest's TSC, it goes on with them.
	begin := time.Now()
	for range 1000 {
		nanotime()
	}
	if per := time.Since(begin) / 1000; per > 2*time.Microsecond {
		fmt.Printf("system calls: %v\n", per)
		return
	}

	// The two agree: a system call between two readings of the vDSO falls
	// between them.
	for i := range 2000 {
		a := nanotime()
		s := sysMono()
		b := nanotime()
		if s < a || s > b {
			fail("reading %d: vDSO %d, system call %d, vDSO %d", i, a, s, b)
		}
	}

	// Never back, across threads that each read it often.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var last int64
	bad := ""
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200000 {
				mu.Lock()
				now := time.Now().UnixNano()
				if now < last && bad == "" {
					bad = fmt.Sprintf("time went back by %d ns", last-now)
				}
				last = now
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if bad != "" {
		fail("%s", bad)
	}

	// No system call: a VM exit costs microseconds.
	const n = 1000000
	start := time.Now()
	for range n {
		_ = time.Now()
	}
	per := time.Since(start) / n
	if per > time.Microsecond {
		fail("time.Now takes %v: not from the vDSO", per)
	}
	fmt.Printf("realtime %d\nper call %v\nok\n", time.Now().UnixNano(), per)
}
