package lockdown

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// allThreads makes a system call on every thread of the process. Go does
// that only where it knows all threads: not in programs with cgo, and one
// with purego (which package video links) counts as such.
func allThreads(nr, a1, a2, a3 uintptr) error {
	if !noGoThreads {
		_, _, e := syscall.AllThreadsSyscall(nr, a1, a2, a3)
		if e == 0 {
			return nil
		}
		if e != unix.ENOTSUP {
			return e
		}
	}
	return signalThreads(nr, a1, a2, a3)
}

// noGoThreads makes allThreads do it itself (tests).
var noGoThreads bool

// What threadHandler (threads_linux_*.s) does in each thread, and its
// answer: threadDone, and threadErr if it failed. threadNew says that the
// thread had not made it before, nor come from one that had: a thread that
// did it bears threadMark, its timer slack in nanoseconds (50000 usually),
// which the threads that it makes inherit.
var (
	threadMu   sync.Mutex
	threadCall [4]uintptr
	threadMark uintptr = 50000
	threadDone uint32
	threadNew  uint32
	threadErr  uintptr
)

// threadHandlers returns the addresses of threadHandler and of what it
// returns to.
func threadHandlers() (handler, restorer uintptr)

// threadSignal is the last real-time signal. Nothing uses it: Go has its
// handler for it as for all signals, which comes back afterwards.
const threadSignal = 64

const (
	saSiginfo  = 0x4
	saRestorer = 0x04000000
	saOnStack  = 0x08000000
	saRestart  = 0x10000000
)

// sigaction is the kernel's struct sigaction (x86-64 and arm64).
type sigaction struct {
	handler, flags, restorer uintptr
	mask                     uint64
}

func setAction(sig unix.Signal, act, old *sigaction) error {
	if _, _, e := unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), 8, 0, 0); e != 0 {
		return e
	}
	return nil
}

// signalThreads interrupts one thread after the other with a signal whose
// handler makes the system call. It goes on until it finds none that has not
// made it or comes from one that has (those inherit what it set), twice. The
// calling thread comes last: Landlock may forbid it to signal those that are not
// confined yet.
func signalThreads(nr, a1, a2, a3 uintptr) error {
	threadMu.Lock()
	defer threadMu.Unlock()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	tasks, err := os.Open("/proc/self/task") // now, while it can be
	if err != nil {
		return err
	}
	defer tasks.Close()

	threadCall = [4]uintptr{nr, a1, a2, a3}
	threadMark++
	atomic.StoreUintptr(&threadErr, 0)
	h, r := threadHandlers()
	var old sigaction
	if err := setAction(threadSignal, &sigaction{handler: h, flags: saSiginfo | saRestorer | saOnStack | saRestart, restorer: r, mask: ^uint64(0)}, &old); err != nil {
		return fmt.Errorf("rt_sigaction: %w", err)
	}
	defer setAction(threadSignal, &old, nil)

	pid, self := unix.Getpid(), unix.Gettid()
	end := time.Now().Add(30 * time.Second)
	for clean := 0; clean < 2; clean++ {
		if time.Now().After(end) {
			return errors.New("new threads all the time")
		}
		if _, err := tasks.Seek(0, 0); err != nil {
			return err
		}
		names, err := tasks.Readdirnames(-1)
		if err != nil {
			return err
		}
		for _, n := range names {
			tid, err := strconv.Atoi(n)
			if err != nil || tid == self {
				continue
			}
			if err := signalThread(pid, tid); err != nil {
				return err
			}
			if atomic.SwapUint32(&threadNew, 0) != 0 {
				clean = -1
			}
		}
	}
	if _, _, e := unix.RawSyscall6(nr, a1, a2, a3, 0, 0, 0); e != 0 {
		return e
	}
	return nil
}

// signalThread has thread tid make threadCall, unless it is gone.
func signalThread(pid, tid int) error {
	atomic.StoreUint32(&threadDone, 0)
	err := unix.Tgkill(pid, tid, threadSignal)
	for start := time.Now(); err == nil; {
		if atomic.LoadUint32(&threadDone) != 0 {
			if e := atomic.LoadUintptr(&threadErr); e != 0 {
				return syscall.Errno(-e)
			}
			return nil
		}
		if d := time.Since(start); d > 10*time.Second {
			return fmt.Errorf("thread %d does not answer", tid)
		} else if d > time.Millisecond {
			time.Sleep(100 * time.Microsecond)
			err = unix.Tgkill(pid, tid, 0)
		} else {
			runtime.Gosched()
		}
	}
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return fmt.Errorf("thread %d: %w", tid, err)
}
