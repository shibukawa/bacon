package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Checks of what the Linux Test Project's syscalls tests found.
func init() {
	checks["ltp"] = checkLTP
	helpers["tinytimer"] = func([]string) {
		// An interval timer of 1 ns that has missed many periods: the
		// process must still be able to exit.
		var id int32
		sev := make([]byte, 64)
		*(*int32)(unsafe.Pointer(&sev[12])) = 1 // SIGEV_NONE
		_, _, e := unix.RawSyscall(unix.SYS_TIMER_CREATE, unix.CLOCK_MONOTONIC, uintptr(unsafe.Pointer(&sev[0])), uintptr(unsafe.Pointer(&id)))
		must(errnoErr(e))
		its := [4]int64{0, 1, 0, 1} // interval, value: 1 ns each
		_, _, e = unix.RawSyscall6(unix.SYS_TIMER_SETTIME, uintptr(id), 0, uintptr(unsafe.Pointer(&its[0])), 0, 0, 0)
		must(errnoErr(e))
		time.Sleep(20 * time.Millisecond)
	}
}

func errnoErr(e unix.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

func checkLTP() {
	// clone3 checks exit_signal and the size; an exit signal above 64 from
	// clone, which Linux does not send, must not take the kernel down.
	args := make([]byte, 64)
	*(*uint64)(unsafe.Pointer(&args[32])) = 65 // exit_signal
	_, _, e := unix.RawSyscall(unix.SYS_CLONE3, uintptr(unsafe.Pointer(&args[0])), 64, 0)
	check(e == unix.EINVAL, "clone3 with exit signal 65: %v", e)
	big := make([]byte, 96)
	big[90] = 1
	_, _, e = unix.RawSyscall(unix.SYS_CLONE3, uintptr(unsafe.Pointer(&big[0])), 96, 0)
	check(e == unix.E2BIG, "clone3 with unknown fields set: %v", e)
	_, _, e = unix.RawSyscall(unix.SYS_CLONE3, uintptr(unsafe.Pointer(&args[0])), 8192, 0)
	check(e == unix.E2BIG, "clone3 larger than a page: %v", e)
	*(*uint64)(unsafe.Pointer(&args[32])) = 0
	*(*uint64)(unsafe.Pointer(&args[0])) = unix.CLONE_SIGHAND // without CLONE_VM
	_, _, e = unix.RawSyscall(unix.SYS_CLONE3, uintptr(unsafe.Pointer(&args[0])), 64, 0)
	check(e == unix.EINVAL, "clone3 CLONE_SIGHAND without CLONE_VM: %v", e)

	// A child of clone whose exit signal is 65 exits: the parent gets no
	// signal and still reaps it. The child only exits, as Go's own fork does.
	pid, _, e := unix.RawSyscall6(unix.SYS_CLONE, 65, 0, 0, 0, 0, 0)
	if pid == 0 {
		unix.RawSyscall(unix.SYS_EXIT_GROUP, 7, 0, 0)
	}
	check(e == 0, "clone with exit signal 65: %v", e)
	if e == 0 {
		var ws unix.WaitStatus
		_, err := unix.Wait4(int(pid), &ws, unix.WALL, nil)
		check(err == nil && ws.Exited() && ws.ExitStatus() == 7, "wait for the child of exit signal 65: %v %v", err, ws)
	}

	// A process with an interval timer of 1 ns exits.
	cmd := exec.Command("/proc/self/exe", "-tinytimer")
	done := make(chan error, 1)
	must(cmd.Start())
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		check(err == nil, "process with a 1 ns interval timer: %v", err)
	case <-time.After(10 * time.Second):
		check(false, "process with a 1 ns interval timer does not exit")
		cmd.Process.Kill()
	}

	// /proc/self/oom_score_adj keeps what is written, in range.
	const oom = "/proc/self/oom_score_adj"
	must(os.WriteFile(oom, []byte("-1000\n"), 0))
	b, _ := os.ReadFile(oom)
	check(strings.TrimSpace(string(b)) == "-1000", "oom_score_adj: %q", b)
	check(os.WriteFile(oom, []byte("1001"), 0) != nil, "oom_score_adj 1001 accepted")

	// /proc/config.gz is there, gzip.
	cfg, err := os.ReadFile("/proc/config.gz")
	check(err == nil && len(cfg) > 2 && cfg[0] == 0x1f && cfg[1] == 0x8b, "/proc/config.gz: %v", err)

	// F_GETLK (here F_OFD_GETLK) reports the conflicting lock that starts
	// first, not the one set first.
	const lk = "/getlk"
	must(os.WriteFile(lk, make([]byte, 100), 0o644))
	l1, _ := os.OpenFile(lk, os.O_RDWR, 0)
	l2, _ := os.OpenFile(lk, os.O_RDWR, 0)
	must(unix.FcntlFlock(l1.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK, Start: 10, Len: 5}))
	must(unix.FcntlFlock(l1.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_RDLCK, Start: 1, Len: 5}))
	q := unix.Flock_t{Type: unix.F_WRLCK}
	must(unix.FcntlFlock(l2.Fd(), unix.F_OFD_GETLK, &q))
	check(q.Type == unix.F_RDLCK && q.Start == 1 && q.Len == 5, "F_OFD_GETLK: %+v", q)
	l1.Close()
	l2.Close()

	// timer slack: set, reset with 0.
	must(unix.Prctl(unix.PR_SET_TIMERSLACK, 70000, 0, 0, 0))
	r, _ := unix.PrctlRetInt(unix.PR_GET_TIMERSLACK, 0, 0, 0, 0)
	check(r == 70000, "PR_GET_TIMERSLACK after setting 70000: %d", r)
	must(unix.Prctl(unix.PR_SET_TIMERSLACK, 0, 0, 0, 0))
	r, _ = unix.PrctlRetInt(unix.PR_GET_TIMERSLACK, 0, 0, 0, 0)
	check(r == 50000, "PR_GET_TIMERSLACK after reset: %d", r)

	// O_PATH descriptors: no fchmod, fchown, ioctl, mmap.
	const p = "/opath"
	must(os.WriteFile(p, make([]byte, 4096), 0o644))
	fd, err := unix.Open(p, unix.O_PATH, 0)
	must(err)
	check(unix.Fchmod(fd, 0o600) == unix.EBADF, "fchmod of an O_PATH descriptor")
	check(unix.Fchown(fd, 0, 0) == unix.EBADF, "fchown of an O_PATH descriptor")
	_, err = unix.IoctlGetInt(fd, unix.TIOCINQ) // FIONREAD
	check(err == unix.EBADF, "ioctl of an O_PATH descriptor: %v", err)
	_, err = unix.Mmap(fd, 0, 4096, unix.PROT_READ, unix.MAP_SHARED)
	check(err == unix.EBADF, "mmap of an O_PATH descriptor: %v", err)
	var st unix.Stat_t
	check(unix.Fstat(fd, &st) == nil, "fstat of an O_PATH descriptor")
	unix.Close(fd)

	// What fchmod of an O_PATH descriptor does in its stead, as bionic's
	// fchmodat with AT_SYMLINK_NOFOLLOW (Android's init so makes its
	// sockets 0666): chmod of /proc/self/fd/N changes the file itself,
	// a socket's too.
	const sp = "/opath.sock"
	sock, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	must(unix.Bind(sock, &unix.SockaddrUnix{Name: sp}))
	for _, name := range []string{p, sp} {
		fd, err := unix.Open(name, unix.O_PATH|unix.O_NOFOLLOW, 0)
		must(err)
		must(unix.Chmod("/proc/self/fd/"+strconv.Itoa(fd), 0o604))
		must(unix.Stat(name, &st))
		check(st.Mode&0o7777 == 0o604, "chmod of /proc/self/fd/N of an O_PATH descriptor of %s: mode %o", name, st.Mode&0o7777)
		unix.Close(fd)
	}
	unix.Close(sock)
	os.Remove(sp)

	// Arguments that Linux refuses.
	check(unix.Madvise(make([]byte, 1), 1212) == unix.EINVAL, "madvise with unknown advice")
	check(unix.Msync(make([]byte, 1), unix.MS_ASYNC|unix.MS_SYNC) == unix.EINVAL, "msync MS_ASYNC|MS_SYNC")
	f, _ := os.Open(p)
	check(unix.Fadvise(int(f.Fd()), 0, 0, 99) == unix.EINVAL, "fadvise with unknown advice")
	f.Close()
	rp, wp, _ := os.Pipe()
	check(unix.Fadvise(int(rp.Fd()), 0, 0, unix.FADV_NORMAL) == unix.ESPIPE, "fadvise of a pipe")
	rp.Close()
	wp.Close()
	var ts unix.Timespec
	check(unix.ClockGetres(-1, &ts) == unix.EINVAL, "clock_getres(-1)")
	check(unix.ClockGetres(unix.CLOCK_MONOTONIC, &ts) == nil, "clock_getres(CLOCK_MONOTONIC)")
	tfd, err := unix.TimerfdCreate(unix.CLOCK_MONOTONIC, 0)
	must(err)
	bad := unix.ItimerSpec{Value: unix.Timespec{Nsec: 1e9}}
	check(unix.TimerfdSettime(tfd, 0, &bad, nil) == unix.EINVAL, "timerfd_settime with tv_nsec of a second")
	check(unix.TimerfdSettime(tfd, -1, &unix.ItimerSpec{}, nil) == unix.EINVAL, "timerfd_settime with flags -1")
	unix.Close(tfd)
	_, err = unix.TimerfdCreate(unix.CLOCK_MONOTONIC, -1)
	check(err == unix.EINVAL, "timerfd_create with flags -1: %v", err)

	checkLTPFiles()
}

// checkLTPFiles checks what the second round of LTP fixes changed: eventfd,
// epoll, flags of dup3, close_range and faccessat2, ETXTBSY, F_CREATED_QUERY
// and leases.
func checkLTPFiles() {
	// eventfd: a write that would reach UINT64_MAX waits (EAGAIN here).
	efd, err := unix.Eventfd(0, unix.EFD_NONBLOCK)
	must(err)
	var b8 [8]byte
	*(*uint64)(unsafe.Pointer(&b8[0])) = 1<<64 - 2
	_, err = unix.Write(efd, b8[:])
	check(err == nil, "eventfd write of UINT64_MAX-1: %v", err)
	*(*uint64)(unsafe.Pointer(&b8[0])) = 1
	_, err = unix.Write(efd, b8[:])
	check(err == unix.EAGAIN, "eventfd write past UINT64_MAX-1: %v", err)
	unix.Close(efd)

	// epoll: flags, files without poll, O_PATH, loops.
	_, err = unix.EpollCreate1(-1)
	check(err == unix.EINVAL, "epoll_create1(-1): %v", err)
	ep, err := unix.EpollCreate1(0)
	must(err)
	ev := unix.EpollEvent{Events: unix.EPOLLIN}
	dir, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	must(err)
	check(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, dir, &ev) == unix.EPERM, "epoll_ctl on a directory")
	unix.Close(dir)
	opath, err := unix.Open("/", unix.O_PATH, 0)
	must(err)
	check(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, opath, &ev) == unix.EBADF, "epoll_ctl on O_PATH")
	unix.Close(opath)
	ep2, err := unix.EpollCreate1(0)
	must(err)
	must(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, ep2, &ev))
	check(unix.EpollCtl(ep2, unix.EPOLL_CTL_ADD, ep, &ev) == unix.ELOOP, "epoll_ctl closing a loop")
	unix.Close(ep2)

	// Edge-triggered: reading part of a pipe is no new edge for its read end.
	var pfd [2]int
	must(unix.Pipe2(pfd[:], unix.O_NONBLOCK))
	ev = unix.EpollEvent{Events: unix.EPOLLIN | unix.EPOLLET, Fd: int32(pfd[0])}
	must(unix.EpollCtl(ep, unix.EPOLL_CTL_ADD, pfd[0], &ev))
	unix.Write(pfd[1], make([]byte, 100))
	evs := make([]unix.EpollEvent, 2)
	n, _ := unix.EpollWait(ep, evs, 0)
	check(n == 1, "epoll_wait after a write: %d", n)
	unix.Read(pfd[0], make([]byte, 50))
	n, _ = unix.EpollWait(ep, evs, 0)
	check(n == 0, "epoll_wait after reading half, edge-triggered: %d", n)
	unix.Close(pfd[0])
	unix.Close(pfd[1])
	unix.Close(ep)

	// Flags that do not exist.
	check(unix.Dup3(0, 5, -1) == unix.EINVAL, "dup3 with flags -1")
	check(unix.CloseRange(4, 3, 0) == unix.EINVAL, "close_range(4, 3)")
	check(unix.Faccessat2(unix.AT_FDCWD, "/", unix.F_OK, -1) == unix.EINVAL, "faccessat2 with flags -1")

	// The program that runs may not be opened to write.
	_, err = unix.Open("/proc/self/exe", unix.O_WRONLY, 0)
	check(err == unix.ETXTBSY, "open of the running program to write: %v", err)

	// F_CREATED_QUERY: 1 for the open that made the file only.
	const F_CREATED_QUERY = 1028
	const cq = "/created"
	unix.Unlink(cq)
	fd, err := unix.Open(cq, unix.O_CREAT|unix.O_RDONLY|unix.O_CLOEXEC, 0o600)
	must(err)
	r, _ := unix.FcntlInt(uintptr(fd), F_CREATED_QUERY, 0)
	check(r == 1, "F_CREATED_QUERY of a new file: %d", r)
	unix.Close(fd)
	fd, err = unix.Open(cq, unix.O_RDONLY, 0)
	must(err)
	r, _ = unix.FcntlInt(uintptr(fd), F_CREATED_QUERY, 0)
	check(r == 0, "F_CREATED_QUERY of a file opened again: %d", r)

	// Leases: a read lease on a file open to read alone.
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETLEASE, unix.F_RDLCK)
	check(err == nil, "F_SETLEASE F_RDLCK: %v", err)
	r, _ = unix.FcntlInt(uintptr(fd), unix.F_GETLEASE, 0)
	check(r == unix.F_RDLCK, "F_GETLEASE: %d", r)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETLEASE, unix.F_UNLCK)
	check(err == nil, "F_SETLEASE F_UNLCK: %v", err)
	unix.Close(fd)
	fd, err = unix.Open(cq, unix.O_RDWR, 0)
	must(err)
	_, err = unix.FcntlInt(uintptr(fd), unix.F_SETLEASE, unix.F_RDLCK)
	check(err == unix.EAGAIN, "F_SETLEASE F_RDLCK on a file open to write: %v", err)
	unix.Close(fd)
}
