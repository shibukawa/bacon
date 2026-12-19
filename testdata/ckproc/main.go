// Command ckproc sets up process state that a checkpoint must keep: a
// seccomp filter, a pidfd of a child, ITIMER_VIRTUAL, a POSIX timer on the
// process's CPU clock, a parent-death signal, the subreaper flag and the
// CPU affinity of its main thread (only CPU 1). Then
// it counts in /tmp/n and on its output, checking all of them each time,
// and prints "bad: ..." and exits if one is lost.
package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const magic = 0x5eccdeed

func init() { runtime.LockOSThread() }

type insn struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

func main() {
	// A child that sleeps, and its pidfd.
	ts := syscall.NsecToTimespec(int64(1000 * time.Second))
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		bad("clone: %v", e)
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}
	pidfd, _, e := syscall.Syscall(434, pid, 0, 0)
	if e != 0 {
		bad("pidfd_open: %v", e)
	}
	syscall.RawSyscall6(syscall.SYS_PRCTL, 36, 1, 0, 0, 0, 0)                       // PR_SET_CHILD_SUBREAPER
	syscall.RawSyscall6(syscall.SYS_PRCTL, 1, uintptr(syscall.SIGUSR1), 0, 0, 0, 0) // PR_SET_PDEATHSIG
	v := [4]int64{0, 0, 100, 0}                                                     // ITIMER_VIRTUAL: 100 s
	if _, _, e := syscall.Syscall(syscall.SYS_SETITIMER, 1, uintptr(unsafe.Pointer(&v)), 0); e != 0 {
		bad("setitimer: %v", e)
	}
	ev := struct {
		value         uint64
		signo, notify int32
		_             [48]byte
	}{notify: 1} // SIGEV_NONE
	var tid int32
	if _, _, e := syscall.Syscall(syscall.SYS_TIMER_CREATE, 2, uintptr(unsafe.Pointer(&ev)), uintptr(unsafe.Pointer(&tid))); e != 0 {
		bad("timer_create: %v", e)
	}
	spec := [4]int64{0, 0, 100, 0}
	if _, _, e := syscall.Syscall6(syscall.SYS_TIMER_SETTIME, uintptr(tid), 0, uintptr(unsafe.Pointer(&spec)), 0, 0, 0); e != 0 {
		bad("timer_settime: %v", e)
	}
	prog := []insn{
		{0x20, 0, 0, 0}, {0x15, 0, 3, syscall.SYS_GETPPID},
		{0x20, 0, 0, 24}, {0x15, 0, 1, magic},
		{0x06, 0, 0, 0x00050000 | uint32(syscall.EIO)},
		{0x06, 0, 0, 0x7fff0000},
	}
	fprog := struct {
		n   uint16
		_   [6]byte
		ptr *insn
	}{n: uint16(len(prog)), ptr: &prog[0]}
	one := uint64(1 << 1)
	if _, _, e := syscall.RawSyscall(syscall.SYS_SCHED_SETAFFINITY, 0, 8, uintptr(unsafe.Pointer(&one))); e != 0 {
		bad("sched_setaffinity: %v", e)
	}
	syscall.RawSyscall6(syscall.SYS_PRCTL, 38, 1, 0, 0, 0, 0) // PR_SET_NO_NEW_PRIVS
	if _, _, e := syscall.RawSyscall(277, 1, 1, uintptr(unsafe.Pointer(&fprog))); e != 0 {
		bad("seccomp: %v", e)
	}

	for i := 1; ; i++ {
		check(int(pid), int(pidfd), int(tid))
		os.WriteFile("/tmp/n", []byte(strconv.Itoa(i)), 0o644)
		fmt.Printf("n=%d\n", i)
		time.Sleep(50 * time.Millisecond)
	}
}

func check(pid, pidfd, tid int) {
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPPID, 0, magic, 0); e != syscall.EIO {
		bad("the seccomp filter: %v", e)
	}
	var sig int32
	syscall.RawSyscall6(syscall.SYS_PRCTL, 2, uintptr(unsafe.Pointer(&sig)), 0, 0, 0, 0)
	if sig != int32(syscall.SIGUSR1) {
		bad("PR_GET_PDEATHSIG: %d", sig)
	}
	var sub int32
	syscall.RawSyscall6(syscall.SYS_PRCTL, 37, uintptr(unsafe.Pointer(&sub)), 0, 0, 0, 0)
	if sub != 1 {
		bad("PR_GET_CHILD_SUBREAPER: %d", sub)
	}
	if _, _, e := syscall.Syscall6(424, uintptr(pidfd), 0, 0, 0, 0, 0); e != 0 {
		bad("pidfd_send_signal: %v", e)
	}
	info, _ := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", pidfd))
	if !strings.Contains(string(info), fmt.Sprintf("Pid:\t%d\n", pid)) {
		bad("pidfd fdinfo: %q", info)
	}
	var it [4]int64
	syscall.Syscall(syscall.SYS_GETITIMER, 1, uintptr(unsafe.Pointer(&it)), 0)
	if left := time.Duration(it[2])*time.Second + time.Duration(it[3])*time.Microsecond; left <= 0 || left > 100*time.Second {
		bad("ITIMER_VIRTUAL: %v", left)
	}
	var cur [4]int64
	syscall.Syscall(syscall.SYS_TIMER_GETTIME, uintptr(tid), uintptr(unsafe.Pointer(&cur)), 0)
	if left := time.Duration(cur[2])*time.Second + time.Duration(cur[3]); left <= 0 || left > 100*time.Second {
		bad("the CPU timer: %v", left)
	}
	var mask [16]uint64
	if n, _, e := syscall.RawSyscall(syscall.SYS_SCHED_GETAFFINITY, 0, 128, uintptr(unsafe.Pointer(&mask))); e != 0 || n == 0 || mask != [16]uint64{2} {
		bad("sched_getaffinity: %v %#x", e, mask)
	}
	st, _ := os.ReadFile("/proc/self/status")
	if !strings.Contains(string(st), "Seccomp:\t2\n") {
		bad("/proc/self/status without its filter")
	}
}

func bad(format string, args ...any) {
	fmt.Printf("bad: "+format+"\n", args...)
	os.Exit(1)
}
