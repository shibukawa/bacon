// Command futexcow checks that a futex wake-up is not lost when the futex's
// page is copy-on-write after fork and the waker's store copies it. glibc's
// pthread_join waits on the thread ID without FUTEX_PRIVATE_FLAG, and
// llama.cpp's vulkan-shaders-gen (threads + fork) hung on that. It prints
// "ok" or what went wrong.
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
	futexWait = 0
	futexWake = 1
)

func main() {
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	word := (*uint32)(unsafe.Pointer(&mem[0]))
	atomic.StoreUint32(word, 1)

	// A child shares the page copy-on-write while it lives.
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		fail("clone: %v", e)
	}
	if pid == 0 {
		ts := syscall.NsecToTimespec(int64(time.Second))
		syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}

	done := make(chan syscall.Errno, 1)
	go func() {
		runtime.LockOSThread()
		ts := syscall.NsecToTimespec(int64(2 * time.Second))
		// Not private: keyed like a shared futex unless the kernel knows better.
		_, _, e := syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(word)), futexWait, 1, uintptr(unsafe.Pointer(&ts)), 0, 0)
		done <- e
	}()
	time.Sleep(200 * time.Millisecond) // let it wait
	atomic.StoreUint32(word, 0)        // copies the page
	syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(word)), futexWake, 1, 0, 0, 0)
	e = <-done
	var ws syscall.WaitStatus
	syscall.Wait4(int(pid), &ws, 0, nil)
	if e == syscall.ETIMEDOUT {
		fail("the wake-up was lost")
	}
	if e != 0 && e != syscall.EAGAIN {
		fail("futex wait: %v", e)
	}
	fmt.Println("ok")
}

func fail(f string, a ...any) {
	fmt.Printf(f+"\n", a...)
	os.Exit(1)
}
