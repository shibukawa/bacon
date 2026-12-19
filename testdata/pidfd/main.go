// Command pidfd checks pidfds: pidfd_open, poll and epoll on them,
// waitid(P_PIDFD) (with PIDFD_NONBLOCK too), pidfd_send_signal,
// pidfd_getfd, clone and clone3 with CLONE_PIDFD, PIDFD_THREAD, and
// os/exec, which uses all of them. It prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	sysPidfdOpen       = 434
	sysPidfdSendSignal = 424
	sysPidfdGetfd      = 438
	sysClone3          = 435
	pPidfd             = 3
	pidfdNonblock      = syscall.O_NONBLOCK
	pidfdThread        = syscall.O_EXCL
	clonePidfd         = 0x1000
)

type siginfo struct {
	Signo, Errno, Code, _ int32
	Pid                   int32
	Uid                   uint32
	Status                int32
	_                     [100]byte
}

func init() { runtime.LockOSThread() }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "sleep" {
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	self()
	waiting()
	signals()
	getfd()
	clones()
	threads()
	osExec()
	fmt.Println("ok")
}

func pidfdOpen(pid, flags int) (int, syscall.Errno) {
	fd, _, e := syscall.Syscall(sysPidfdOpen, uintptr(pid), uintptr(flags), 0)
	return int(fd), e
}

func waitid(fd int, options int) (siginfo, syscall.Errno) {
	var si siginfo
	_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPidfd, uintptr(fd), uintptr(unsafe.Pointer(&si)), uintptr(options), 0, 0)
	return si, e
}

func pollIn(fd int, ms int) int16 {
	type pollfd struct {
		fd             int32
		events, revent int16
	}
	pf := pollfd{fd: int32(fd), events: 1}
	for {
		ts := syscall.NsecToTimespec(int64(ms) * 1e6)
		_, _, e := syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&pf)), 1, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
		if e != syscall.EINTR {
			return pf.revent
		}
	}
}

// fork makes a child that sleeps ms and exits with code, with raw system
// calls only.
func fork(ms int, code int) int {
	ts := syscall.NsecToTimespec(int64(ms) * 1e6)
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		fail("clone: %v", e)
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, uintptr(code), 0, 0)
	}
	return int(pid)
}

func self() {
	fd, e := pidfdOpen(os.Getpid(), 0)
	if e != 0 {
		fail("pidfd_open(self): %v", e)
	}
	if fl, _, _ := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_GETFD, 0); fl&syscall.FD_CLOEXEC == 0 {
		fail("a pidfd without FD_CLOEXEC")
	}
	if _, e := waitid(fd, syscall.WEXITED); e != syscall.ECHILD {
		fail("waitid on itself: %v", e)
	}
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), 0, 0, 0, 0, 0); e != 0 {
		fail("pidfd_send_signal(0): %v", e)
	}
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), 0, 0, 8, 0, 0); e != syscall.EINVAL {
		fail("pidfd_send_signal with bad flags: %v", e)
	}
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil || !strings.Contains(string(info), fmt.Sprintf("Pid:\t%d\n", os.Getpid())) {
		fail("fdinfo: %q %v", info, err)
	}
	if revents := pollIn(fd, 0); revents != 0 {
		fail("a live process's pidfd polls %#x", revents)
	}
	syscall.Close(fd)
	if _, e := pidfdOpen(4000000, 0); e != syscall.ESRCH {
		fail("pidfd_open of nobody: %v", e)
	}
	if _, e := pidfdOpen(os.Getpid(), 1); e != syscall.EINVAL {
		fail("pidfd_open with bad flags: %v", e)
	}
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, 0, 0, 0, 0, 0, 0); e != syscall.EBADF {
		fail("pidfd_send_signal to stdin: %v", e)
	}
}

func waiting() {
	pid := fork(300, 5)
	fd, e := pidfdOpen(pid, 0)
	if e != 0 {
		fail("pidfd_open: %v", e)
	}
	defer syscall.Close(fd)
	nb, e := pidfdOpen(pid, pidfdNonblock)
	if e != 0 {
		fail("pidfd_open(PIDFD_NONBLOCK): %v", e)
	}
	defer syscall.Close(nb)
	if _, e := waitid(nb, syscall.WEXITED); e != syscall.EAGAIN {
		fail("waitid on a PIDFD_NONBLOCK pidfd: %v", e)
	}
	if si, e := waitid(fd, syscall.WEXITED|syscall.WNOHANG); e != 0 || si.Pid != 0 {
		fail("waitid(WNOHANG) of a live child: %v %d", e, si.Pid)
	}
	ep, err := syscall.EpollCreate1(0)
	if err != nil {
		fail("epoll_create1: %v", err)
	}
	defer syscall.Close(ep)
	if err := syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}); err != nil {
		fail("epoll_ctl: %v", err)
	}
	evs := make([]syscall.EpollEvent, 1)
	start := time.Now()
	n, err := syscall.EpollWait(ep, evs, 5000)
	for err == syscall.EINTR { // SIGCHLD, or Go's preemption
		n, err = syscall.EpollWait(ep, evs, 5000)
	}
	if err != nil || n != 1 || evs[0].Events&syscall.EPOLLIN == 0 {
		fail("epoll_wait: %d %v %#x", n, err, evs[0].Events)
	}
	if d := time.Since(start); d < 150*time.Millisecond {
		fail("readable after %v, before the child exited", d)
	}
	// Exited, not reaped: readable, no hang-up; a signal still goes.
	if r := pollIn(fd, 0); r != 1 {
		fail("an exited child's pidfd polls %#x", r)
	}
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), 0, 0, 0, 0, 0); e != 0 {
		fail("pidfd_send_signal to a zombie: %v", e)
	}
	si, e := waitid(fd, syscall.WEXITED)
	if e != 0 || si.Pid != int32(pid) || si.Code != 1 /* CLD_EXITED */ || si.Status != 5 {
		fail("waitid(P_PIDFD): %v %+v", e, si)
	}
	if r := pollIn(fd, 0); r != 1|0x10 {
		fail("a reaped child's pidfd polls %#x", r)
	}
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), 0, 0, 0, 0, 0); e != syscall.ESRCH {
		fail("pidfd_send_signal to a reaped child: %v", e)
	}
	if _, e := pidfdOpen(pid, 0); e != syscall.ESRCH {
		fail("pidfd_open of a reaped child: %v", e)
	}
}

func signals() {
	pid := fork(10000, 0)
	fd, e := pidfdOpen(pid, 0)
	if e != 0 {
		fail("pidfd_open: %v", e)
	}
	defer syscall.Close(fd)
	if _, _, e := syscall.Syscall6(sysPidfdSendSignal, uintptr(fd), uintptr(syscall.SIGKILL), 0, 0, 0, 0); e != 0 {
		fail("pidfd_send_signal(SIGKILL): %v", e)
	}
	si, e := waitid(fd, syscall.WEXITED)
	if e != 0 || si.Code != 2 /* CLD_KILLED */ || si.Status != int32(syscall.SIGKILL) {
		fail("waitid after SIGKILL: %v %+v", e, si)
	}
}

func getfd() {
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		fail("pipe: %v", err)
	}
	self, e := pidfdOpen(os.Getpid(), 0)
	if e != 0 {
		fail("pidfd_open: %v", e)
	}
	defer syscall.Close(self)
	w, _, e := syscall.Syscall(sysPidfdGetfd, uintptr(self), uintptr(p[1]), 0)
	if e != 0 {
		fail("pidfd_getfd: %v", e)
	}
	syscall.Close(p[1])
	if _, err := syscall.Write(int(w), []byte("x")); err != nil {
		fail("write to the copy: %v", err)
	}
	var b [1]byte
	if n, err := syscall.Read(p[0], b[:]); n != 1 || err != nil || b[0] != 'x' {
		fail("read: %d %v", n, err)
	}
	if fl, _, _ := syscall.Syscall(syscall.SYS_FCNTL, w, syscall.F_GETFD, 0); fl&syscall.FD_CLOEXEC == 0 {
		fail("pidfd_getfd without FD_CLOEXEC")
	}
	if _, _, e := syscall.Syscall(sysPidfdGetfd, uintptr(self), 999, 0); e != syscall.EBADF {
		fail("pidfd_getfd of a closed descriptor: %v", e)
	}
	if _, _, e := syscall.Syscall(sysPidfdGetfd, uintptr(self), uintptr(p[0]), 1); e != syscall.EINVAL {
		fail("pidfd_getfd with flags: %v", e)
	}
	syscall.Close(int(w))
	syscall.Close(p[0])
}

func clones() {
	// clone: the pidfd goes where the parent's TID would.
	pidfd := int32(-1)
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD|clonePidfd), 0, uintptr(unsafe.Pointer(&pidfd)), 0, 0, 0)
	if e != 0 {
		fail("clone(CLONE_PIDFD): %v", e)
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 3, 0, 0)
	}
	if si, e := waitid(int(pidfd), syscall.WEXITED); e != 0 || si.Pid != int32(pid) || si.Status != 3 {
		fail("waitid on clone's pidfd %d: %v %+v", pidfd, e, si)
	}
	syscall.Close(int(pidfd))
	if _, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD|clonePidfd|syscall.CLONE_PARENT_SETTID), 0, uintptr(unsafe.Pointer(&pidfd)), 0, 0, 0); e != syscall.EINVAL {
		fail("clone(CLONE_PIDFD|CLONE_PARENT_SETTID): %v", e)
	}

	// clone3: in its field.
	var args struct {
		flags, pidfd, childTID, parentTID, exitSignal, stack, stackSize, tls uint64
	}
	pidfd = -1
	args.flags = clonePidfd
	args.pidfd = uint64(uintptr(unsafe.Pointer(&pidfd)))
	args.exitSignal = uint64(syscall.SIGCHLD)
	pid, _, e = syscall.RawSyscall(sysClone3, uintptr(unsafe.Pointer(&args)), unsafe.Sizeof(args), 0)
	if e != 0 {
		fail("clone3(CLONE_PIDFD): %v", e)
	}
	if pid == 0 {
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 4, 0, 0)
	}
	if si, e := waitid(int(pidfd), syscall.WEXITED); e != 0 || si.Pid != int32(pid) || si.Status != 4 {
		fail("waitid on clone3's pidfd %d: %v %+v", pidfd, e, si)
	}
	syscall.Close(int(pidfd))
}

// threads: PIDFD_THREAD refers to a thread; without it, only a process's
// leader has a pidfd.
func threads() {
	tidc := make(chan int)
	stop := make(chan struct{})
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		tidc <- syscall.Gettid()
		<-stop
	}()
	tid := <-tidc
	if _, e := pidfdOpen(tid, 0); e != syscall.EINVAL {
		fail("pidfd_open of a thread: %v", e)
	}
	fd, e := pidfdOpen(tid, pidfdThread)
	if e != 0 {
		fail("pidfd_open(PIDFD_THREAD): %v", e)
	}
	defer syscall.Close(fd)
	if r := pollIn(fd, 0); r != 0 {
		fail("a live thread's pidfd polls %#x", r)
	}
	close(stop)
	if r := pollIn(fd, 5000); r&1 == 0 {
		fail("the pidfd of a thread that ended polls %#x", r)
	}
}

func osExec() {
	if err := exec.Command("/proc/self/exe", "sleep").Start(); err != nil {
		fail("start: %v", err)
	}
	cmd := exec.Command("/proc/self/exe", "sleep")
	if err := cmd.Start(); err != nil {
		fail("start: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		fail("signal: %v", err)
	}
	err := cmd.Wait()
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if err == nil || !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		fail("wait: %v %v", err, cmd.ProcessState)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != os.ErrProcessDone {
		fail("signal after wait: %v", err)
	}
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
