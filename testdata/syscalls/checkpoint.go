package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	checks["checkpoint"] = checkCheckpoint
	helpers["deathsig"] = func(a []string) {
		must(unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGTERM), 0, 0, 0))
		fmt.Println("ready")
		pause()
		var sig int32
		unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&sig)), 0, 0, 0)
		fmt.Println(sig)
		pause()
	}
}

// checkCheckpoint prepares something of everything that a checkpoint has to
// carry over, then makes /ready. The test restores a copy and makes /go
// there; the rest runs in it.
func checkCheckpoint() {
	runtime.LockOSThread()
	must(os.WriteFile("/lock", make([]byte, 100), 0o644))
	must(os.WriteFile("/lock2", make([]byte, 100), 0o644))
	flocker := start("flock", "/lock")
	flocker.line()
	ranger := start("range", "/lock2")
	ranger.line()
	flocked, _ := os.Open("/lock")
	lock2, _ := os.OpenFile("/lock2", os.O_RDWR, 0)
	must(setlk(lock2, unix.F_OFD_SETLK, unix.F_WRLCK, 50, 5))
	waiter := make(chan error)
	go func() { waiter <- unix.Flock(int(flocked.Fd()), unix.LOCK_EX) }()

	msgid, e := sys(unix.SYS_MSGGET, 0x77, 0o1600)
	check(e == 0, "msgget: %v", e)
	m := msgbuf{typ: 5}
	copy(m.data[:], "kept")
	sys(unix.SYS_MSGSND, msgid, uintptr(unsafe.Pointer(&m)), 4, 0)

	semid, _ := sys(unix.SYS_SEMGET, 0, 2, 0o600)
	undo := start("undo", fmt.Sprint(semid))
	undo.line()

	name := append([]byte("queue"), 0)
	attr := [8]int64{0, 3, 32}
	mq, e := sys(unix.SYS_MQ_OPEN, uintptr(unsafe.Pointer(&name[0])), uintptr(os.O_RDWR|os.O_CREATE|syscall.O_NONBLOCK), 0o600, uintptr(unsafe.Pointer(&attr)))
	check(e == 0, "mq_open: %v", e)
	text := []byte("queued")
	sys(unix.SYS_MQ_TIMEDSEND, mq, uintptr(unsafe.Pointer(&text[0])), 6, 7, 0)

	must(unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	must(unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0))
	dying := start("deathsig")
	dying.line()
	pidfd, err := unix.PidfdOpen(dying.Process.Pid, 0)
	must(err)

	var p [2]int
	must(unix.Pipe2(p[:], 0))
	unix.FcntlInt(uintptr(p[0]), unix.F_SETPIPE_SZ, 1<<17)
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	must(err)
	for _, s := range []string{"one", "second"} {
		unix.Write(sv[0], []byte(s))
	}
	must(unix.SetsockoptTimeval(sv[1], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 50000}))
	must(unix.Setpriority(unix.PRIO_PROCESS, 0, 5))
	cpus, err := unix.Open("/sys/fs/cgroup/cgroup.controllers", unix.O_RDONLY, 0)
	must(err)
	self, err := os.Open("/proc/self/mem")
	must(err)

	sigs := make(chan os.Signal, 100)
	signal.Notify(sigs, syscall.SIGVTALRM, syscall.SIGUSR1)
	// Two timers that go off after cpuTimerAfter: one by the user time of the
	// process, one by its CPU clock. Where those stood before is kept, to tell
	// in the copy whether a timer was due.
	user0, all0 := cpuClocks()
	unix.Setitimer(unix.ITIMER_VIRTUAL, unix.Itimerval{Value: unix.Timeval{Sec: 2, Usec: 500000}})
	ev := struct {
		value       uint64
		signo, kind int32
		pad         [48]byte
	}{signo: int32(syscall.SIGUSR1)}
	var timer int32
	_, e = sys(unix.SYS_TIMER_CREATE, 2, uintptr(unsafe.Pointer(&ev)), uintptr(unsafe.Pointer(&timer)))
	check(e == 0, "timer_create: %v", e)
	spec := [4]int64{0, 0, 2, 500e6}
	sys(unix.SYS_TIMER_SETTIME, uintptr(timer), 0, uintptr(unsafe.Pointer(&spec)), 0)

	// A sleep of which a part passes in the source.
	slept := make(chan time.Duration)
	go func() {
		runtime.LockOSThread()
		t := time.Now()
		unix.Nanosleep(&unix.Timespec{Sec: 1}, nil)
		slept <- time.Since(t)
	}()
	var cpu [2]syscall.Rusage
	syscall.Getrusage(1, &cpu[0]) // RUSAGE_THREAD
	must(install(unix.SYS_GETPRIORITY, unix.SECCOMP_RET_ERRNO|5, unix.SECCOMP_FILTER_FLAG_TSYNC))
	time.Sleep(500 * time.Millisecond)

	must(os.WriteFile("/ready", nil, 0o644))
	for {
		if _, err := os.Stat("/go"); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	d := <-slept
	check(d >= time.Second && d < 1400*time.Millisecond, "a sleep of 1s took %v", d)
	syscall.Getrusage(1, &cpu[1])
	check(cpu[1].Utime.Nano() >= cpu[0].Utime.Nano(), "the CPU time of the thread: %v, was %v", cpu[1].Utime, cpu[0].Utime)
	_, _, e = unix.RawSyscall(unix.SYS_GETPRIORITY, 0, 0, 0)
	check(e == 5, "seccomp: %v", e)
	a, err := unix.SchedGetAttr(0, 0)
	check(err == nil && a.Nice == 5, "the nice value: %v %v", a, err)

	again, _ := os.Open("/lock")
	check(unix.Flock(int(again.Fd()), unix.LOCK_EX|unix.LOCK_NB) == unix.EWOULDBLOCK, "flock of another process")
	select {
	case err := <-waiter:
		check(false, "flock did not wait: %v", err)
	default:
	}
	flocker.next()
	check(<-waiter == nil, "flock after waiting")
	probe, _ := os.OpenFile("/lock2", os.O_RDWR, 0)
	check(setlk(probe, unix.F_SETLK, unix.F_WRLCK, 15, 1) == unix.EAGAIN, "the range of another process")
	check(setlk(probe, unix.F_OFD_SETLK, unix.F_WRLCK, 50, 1) == unix.EAGAIN, "the OFD range")
	check(strings.Count(read("/proc/locks"), "ADVISORY") == 3, "/proc/locks: %s", read("/proc/locks"))
	ranger.next()
	check(ranger.line() == "closed", "the helper goes on")
	check(setlk(probe, unix.F_SETLK, unix.F_WRLCK, 15, 1) == nil, "after the close")

	var got msgbuf
	n, e := sys(unix.SYS_MSGRCV, msgid, uintptr(unsafe.Pointer(&got)), 64, 0, 0o4000)
	check(e == 0 && got.typ == 5 && string(got.data[:n]) == "kept", "msgrcv: %v %d %q", e, got.typ, got.data[:n])
	v, _ := sys(unix.SYS_SEMCTL, semid, 0, 12)
	check(v == 5, "the semaphore: %d", v)
	undo.end()
	v, _ = sys(unix.SYS_SEMCTL, semid, 0, 12)
	check(v == 0, "SEM_UNDO: %d", v)
	var buf [32]byte
	var prio uint32
	n, e = sys(unix.SYS_MQ_TIMEDRECEIVE, mq, uintptr(unsafe.Pointer(&buf)), 32, uintptr(unsafe.Pointer(&prio)), 0)
	check(e == 0 && prio == 7 && string(buf[:n]) == "queued", "mq_receive: %v %d %q", e, prio, buf[:n])
	_, e = sys(unix.SYS_MQ_UNLINK, uintptr(unsafe.Pointer(&name[0])))
	check(e == 0, "mq_unlink: %v", e)

	var reaper int32
	unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&reaper)), 0, 0, 0)
	check(reaper == 1, "subreaper")
	dump, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	check(dump == 0 && err == nil, "dumpable: %d %v", dump, err)
	dying.next()
	check(dying.line() == "15", "the signal for the parent's death")
	check(unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0) == nil, "pidfd_send_signal")
	pfd := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for {
		if n, err = unix0(unix.Poll(pfd, 5000)); err != unix.EINTR {
			break
		}
	}
	check(n == 1, "the pidfd after the end: %d %v", n, err)

	size, _ := unix.FcntlInt(uintptr(p[1]), unix.F_GETPIPE_SZ, 0)
	check(size == 1<<17, "the pipe's size: %d", size)
	b := make([]byte, 64)
	k, _ := unix.Read(sv[1], b)
	check(string(b[:k]) == "one", "the first packet: %q", b[:k])
	k, _ = unix.Read(sv[1], b)
	check(string(b[:k]) == "second", "the second packet: %q", b[:k])
	for err = unix.EINTR; err == unix.EINTR; { // a signal of Go's scheduler: not restarted with a timeout
		_, err = unix.Read(sv[1], b)
	}
	check(err == unix.EAGAIN, "SO_RCVTIMEO: %v", err)
	k, err = unix.Pread(cpus, b, 0)
	check(strings.HasPrefix(string(b[:max(k, 0)]), "cpuset cpu"), "the open cgroup file: %q %v", b[:max(k, 0)], err)
	check(strings.HasPrefix(read("/sys/fs/cgroup/cgroup.controllers"), "cpuset cpu"), "cgroup: %q", read("/sys/fs/cgroup/cgroup.controllers"))
	_, err = self.ReadAt(b[:6], int64(uintptr(unsafe.Pointer(&text[0]))))
	check(string(b[:6]) == "queued", "/proc/self/mem: %q %v", b[:6], err)

	// On a busy host all of the above takes CPU time too (which is wall time
	// here, see internal/kernel/cputime.go), and the timers may be due
	// already. Early is only before their own clocks got there. The signals
	// are taken first and the clocks read after, so a timer that goes off in
	// between is not held against a clock read before it.
	fired := map[os.Signal]int{}
	take := func() {
		for {
			select {
			case s := <-sigs:
				fired[s]++
			default:
				return
			}
		}
	}
	take()
	user, all := cpuClocks()
	const due = cpuTimerAfter - time.Millisecond // the clocks are read in microseconds
	check(fired[syscall.SIGVTALRM] == 0 || user-user0 >= due, "ITIMER_VIRTUAL went off early, after %v of user time", user-user0)
	check(fired[syscall.SIGUSR1] == 0 || all-all0 >= due, "the timer of the CPU clock went off early, after %v of CPU time", all-all0)
	burn(cpuTimerAfter + 100*time.Millisecond)
	check(within(time.Second, func() bool {
		take()
		return fired[syscall.SIGVTALRM] == 1 && fired[syscall.SIGUSR1] == 1
	}), "signals of the CPU timers: %v", fired)
	flocker.end()
	ranger.end()
}

func unix0(n int, err error) (uintptr, error) { return uintptr(n), err }

// cpuTimerAfter is the CPU time after which the timers of checkCheckpoint
// go off.
const cpuTimerAfter = 2500 * time.Millisecond

// cpuClocks returns the user time of the process, by which ITIMER_VIRTUAL
// goes, and its CPU clock, by which a timer on CLOCK_PROCESS_CPUTIME_ID goes.
func cpuClocks() (user, all time.Duration) {
	var ru syscall.Rusage
	syscall.Getrusage(0, &ru)
	var ts unix.Timespec
	unix.ClockGettime(unix.CLOCK_PROCESS_CPUTIME_ID, &ts)
	return time.Duration(ru.Utime.Nano()), time.Duration(ts.Nano())
}
