package main

import (
	"os"
	"os/exec"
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
}
