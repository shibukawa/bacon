package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	checks["sysvmsg"] = checkSysvMsg
	checks["sem"] = checkSem
	checks["mqueue"] = checkMqueue
	checks["splice"] = checkSplice
	checks["processvm"] = checkProcessVM
	checks["cputimers"] = checkCPUTimers
	checks["sched"] = checkSched
	checks["cgroup"] = checkCgroup
	checks["throttle"] = checkThrottle
	helpers["memory"] = func([]string) {
		b := bytes.Clone([]byte("hello from the child"))
		fmt.Println(os.Getpid(), uintptr(unsafe.Pointer(&b[0])))
		pause()
		fmt.Println(string(b))
		runtime.KeepAlive(b)
	}
	helpers["undo"] = func(a []string) {
		var id int
		fmt.Sscan(a[0], &id)
		op := [3]int16{0, 5, 0x1000} // SEM_UNDO
		_, e := sys(unix.SYS_SEMOP, uintptr(id), uintptr(unsafe.Pointer(&op)), 1)
		fmt.Println(e)
		pause()
	}
}

func sys(nr uintptr, a ...uintptr) (uintptr, syscall.Errno) {
	var b [6]uintptr
	copy(b[:], a)
	r, _, e := syscall.Syscall6(nr, b[0], b[1], b[2], b[3], b[4], b[5])
	return r, e
}

type msgbuf struct {
	typ  int64
	data [64]byte
}

func checkSysvMsg() {
	const create, excl, nowait = 0o1000, 0o2000, 0o4000
	id, e := sys(unix.SYS_MSGGET, 0x1234, create|excl|0o600)
	check(e == 0, "msgget: %v", e)
	_, e = sys(unix.SYS_MSGGET, 0x1234, create|excl|0o600)
	check(e == syscall.EEXIST, "a second one: %v", e)
	send := func(typ int64, s string) syscall.Errno {
		m := msgbuf{typ: typ}
		copy(m.data[:], s)
		_, e := sys(unix.SYS_MSGSND, id, uintptr(unsafe.Pointer(&m)), uintptr(len(s)), nowait)
		return e
	}
	recv := func(typ, flags int, size int) (int64, string, syscall.Errno) {
		var m msgbuf
		n, e := sys(unix.SYS_MSGRCV, id, uintptr(unsafe.Pointer(&m)), uintptr(size), uintptr(typ), uintptr(flags))
		for e == syscall.EINTR { // by a signal of Go's scheduler: msgrcv never restarts
			n, e = sys(unix.SYS_MSGRCV, id, uintptr(unsafe.Pointer(&m)), uintptr(size), uintptr(typ), uintptr(flags))
		}
		if e != 0 {
			return 0, "", e
		}
		return m.typ, string(m.data[:n]), 0
	}
	for i, s := range []string{"three", "one", "two"} {
		check(send([]int64{3, 1, 2}[i], s) == 0, "msgsnd")
	}
	_, s, _ := recv(2, 0, 64)
	check(s == "two", "type 2: %q", s)
	_, s, _ = recv(-3, 0, 64)
	check(s == "one", "the lowest type: %q", s)
	_, _, e = recv(0, nowait, 2)
	check(e == syscall.E2BIG, "too long: %v", e)
	_, s, _ = recv(0, 0o10000, 2)
	check(s == "th", "MSG_NOERROR: %q", s)
	_, _, e = recv(0, nowait, 64)
	check(e == syscall.ENOMSG, "empty: %v", e)
	got := make(chan string)
	go func() { _, s, _ := recv(0, 0, 64); got <- s }()
	time.Sleep(50 * time.Millisecond)
	send(1, "late")
	check(<-got == "late", "a waiting reader")
	var ds [120]byte
	_, e = sys(unix.SYS_MSGCTL, id, 2, uintptr(unsafe.Pointer(&ds)))
	check(e == 0 && *(*uint64)(unsafe.Pointer(&ds[88])) == 16384, "IPC_STAT: %v", e)
	errs := make(chan syscall.Errno)
	go func() { _, _, e := recv(0, 0, 64); errs <- e }()
	time.Sleep(300 * time.Millisecond)
	sys(unix.SYS_MSGCTL, id, 0, 0)
	e = <-errs
	check(e == syscall.EIDRM, "removed while waiting: %v", e)
}

func checkSem() {
	id, e := sys(unix.SYS_SEMGET, 0, 2, 0o600)
	check(e == 0, "semget: %v", e)
	h := start("undo", fmt.Sprint(id))
	check(h.line() == "errno 0", "semop of the child")
	v, _ := sys(unix.SYS_SEMCTL, id, 0, 12)
	check(v == 5, "while the child runs: %d", v)
	h.end()
	v, _ = sys(unix.SYS_SEMCTL, id, 0, 12)
	check(v == 0, "SEM_UNDO: %d", v)
	_, e = sys(unix.SYS_SEMCTL, id, 9, 12)
	check(e == syscall.EINVAL, "a number out of range: %v", e)
}

func checkMqueue() {
	name := append([]byte("queue"), 0)
	attr := [8]int64{0, 3, 32}
	open := func(flags int) (int, syscall.Errno) {
		fd, e := sys(unix.SYS_MQ_OPEN, uintptr(unsafe.Pointer(&name[0])), uintptr(flags), 0o600, uintptr(unsafe.Pointer(&attr)))
		return int(fd), e
	}
	_, e := open(os.O_RDWR)
	check(e == syscall.ENOENT, "before it exists: %v", e)
	fd, e := open(os.O_RDWR | os.O_CREATE | syscall.O_NONBLOCK)
	check(e == 0, "mq_open: %v", e)
	send := func(s string, prio int) syscall.Errno {
		b := []byte(s)
		_, e := sys(unix.SYS_MQ_TIMEDSEND, uintptr(fd), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(prio), 0)
		return e
	}
	recv := func() (string, uint32, syscall.Errno) {
		var b [32]byte
		var prio uint32
		n, e := sys(unix.SYS_MQ_TIMEDRECEIVE, uintptr(fd), uintptr(unsafe.Pointer(&b)), 32, uintptr(unsafe.Pointer(&prio)), 0)
		if e != 0 {
			return "", 0, e
		}
		return string(b[:n]), prio, 0
	}
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR2)
	ev := struct {
		value       uint64
		signo, kind int32
		pad         [48]byte
	}{signo: int32(syscall.SIGUSR2)}
	_, e = sys(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&ev)))
	check(e == 0, "mq_notify: %v", e)
	check(send("low", 1) == 0 && send("high", 9) == 0 && send("low2", 1) == 0, "mq_send")
	select {
	case <-c:
	case <-time.After(5 * time.Second):
		check(false, "no notification")
	}
	check(send("full", 0) == syscall.EAGAIN, "a full queue")
	check(send(strings.Repeat("x", 33), 0) == syscall.EMSGSIZE, "too long")
	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLOUT}}
	unix.Poll(pfd, 0)
	check(pfd[0].Revents == unix.POLLIN, "poll of a full queue: %#x", pfd[0].Revents)
	for _, want := range []string{"high", "low", "low2"} {
		s, _, e := recv()
		check(s == want, "got %q (%v), want %q", s, e, want)
	}
	_, _, e = recv()
	check(e == syscall.EAGAIN, "an empty queue: %v", e)
	var cur [8]int64
	sys(unix.SYS_MQ_GETSETATTR, uintptr(fd), 0, uintptr(unsafe.Pointer(&cur)))
	check(cur[1] == 3 && cur[2] == 32 && cur[3] == 0, "attributes: %v", cur)
	_, e = sys(unix.SYS_MQ_UNLINK, uintptr(unsafe.Pointer(&name[0])))
	check(e == 0, "mq_unlink: %v", e)
}

func checkSplice() {
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KB
	must(os.WriteFile("/in", data, 0o600))
	in, err := os.Open("/in")
	must(err)
	out, err := os.Create("/out")
	must(err)
	var p, q [2]int
	must(unix.Pipe2(p[:], 0))
	must(unix.Pipe2(q[:], 0))
	var offIn, offOut int64 = 16, 0
	total := 0
	for total < len(data)-16 {
		n, err := unix.Splice(int(in.Fd()), &offIn, p[1], nil, 1<<20, 0)
		must(err)
		for n > 0 {
			m, err := unix.Splice(p[0], nil, int(out.Fd()), &offOut, int(n), unix.SPLICE_F_MOVE)
			must(err)
			n -= m
			total += int(m)
		}
	}
	got, _ := os.ReadFile("/out")
	check(bytes.Equal(got, data[16:]), "the copy differs: %d bytes", len(got))
	_, err = unix.Splice(p[0], nil, int(out.Fd()), nil, 1, unix.SPLICE_F_NONBLOCK)
	check(err == syscall.EAGAIN, "an empty pipe: %v", err)
	_, err = unix.Splice(int(in.Fd()), nil, int(out.Fd()), nil, 1, 0)
	check(err == syscall.EINVAL, "without a pipe: %v", err)

	unix.Write(p[1], []byte("both"))
	n, err := unix.Tee(p[0], q[1], 100, 0)
	check(n == 4 && err == nil, "tee: %d %v", n, err)
	b := make([]byte, 10)
	for _, fd := range []int{p[0], q[0]} {
		n, _ := unix.Read(fd, b)
		check(string(b[:n]) == "both", "after tee: %q", b[:n])
	}
	msg := []byte("from memory")
	v := []unix.Iovec{{Base: &msg[0], Len: uint64(len(msg))}}
	n2, err := unix.Vmsplice(p[1], v, 0)
	check(n2 == len(msg) && err == nil, "vmsplice: %d %v", n2, err)
	b = make([]byte, 100)
	n, _ = func() (int64, error) { n, err := unix.Read(p[0], b); return int64(n), err }()
	check(string(b[:n]) == "from memory", "what vmsplice wrote: %q", b[:n])

	// Through a socket, and the end of it.
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	unix.Write(sv[0], []byte("socket"))
	unix.Close(sv[0])
	n, err = unix.Splice(sv[1], nil, p[1], nil, 4096, 0)
	check(n == 6 && err == nil, "from a socket: %d %v", n, err)
	n, err = unix.Splice(sv[1], nil, p[1], nil, 4096, 0)
	check(n == 0 && err == nil, "its end: %d %v", n, err)

	size, err := unix.FcntlInt(uintptr(p[1]), unix.F_SETPIPE_SZ, 100000)
	check(size == 131072 && err == nil, "F_SETPIPE_SZ: %d %v", size, err)
	size, _ = unix.FcntlInt(uintptr(p[0]), unix.F_GETPIPE_SZ, 0)
	check(size == 131072, "F_GETPIPE_SZ: %d", size)
}

func checkProcessVM() {
	h := start("memory")
	defer h.end()
	var pid int
	var addr uintptr
	fmt.Sscan(h.line(), &pid, &addr)
	b := make([]byte, 5)
	local := []unix.Iovec{{Base: &b[0], Len: 5}}
	n, err := unix.ProcessVMReadv(pid, local, []unix.RemoteIovec{{Base: addr, Len: 5}}, 0)
	check(n == 5 && err == nil && string(b) == "hello", "process_vm_readv: %d %v %q", n, err, b)
	copy(b, "HELLO")
	n, err = unix.ProcessVMWritev(pid, local, []unix.RemoteIovec{{Base: addr, Len: 5}}, 0)
	check(n == 5 && err == nil, "process_vm_writev: %d %v", n, err)
	h.next()
	check(h.line() == "HELLO from the child", "what the child sees")
	_, err = unix.ProcessVMReadv(pid, local, []unix.RemoteIovec{{Base: 8, Len: 5}}, 0)
	check(err != nil, "a bad address")
}

var sink int

func burn(d time.Duration) {
	var a, b syscall.Rusage
	syscall.Getrusage(0, &a)
	for {
		for i := range 100000 {
			sink += i
		}
		syscall.Getrusage(0, &b)
		if time.Duration(b.Utime.Nano()-a.Utime.Nano()) > d {
			return
		}
	}
}

func checkCPUTimers() {
	c := make(chan os.Signal, 100)
	signal.Notify(c, syscall.SIGVTALRM)
	ms10 := unix.Itimerval{Interval: unix.Timeval{Usec: 10000}, Value: unix.Timeval{Usec: 10000}}
	_, err := unix.Setitimer(unix.ITIMER_VIRTUAL, ms10)
	must(err)
	time.Sleep(200 * time.Millisecond)
	idle := len(c)
	check(idle <= 3, "%d signals while idle", idle)
	cur, err := unix.Getitimer(unix.ITIMER_VIRTUAL)
	check(err == nil && cur.Interval.Usec == 10000 && cur.Value.Usec > 0, "getitimer: %v %v", cur, err)
	burn(300 * time.Millisecond)
	n := len(c) - idle // fewer on a busy host, where some of them merge
	check(n >= 5 && n <= 40, "%d signals in 300 ms of CPU time", n)
	unix.Setitimer(unix.ITIMER_VIRTUAL, unix.Itimerval{})
	signal.Reset(syscall.SIGVTALRM)
	time.Sleep(20 * time.Millisecond)
	for len(c) > 0 {
		<-c
	}

	// The profiler of Go: SIGPROF from ITIMER_PROF and a timer on the clock
	// of each thread.
	var prof bytes.Buffer
	must(pprof.StartCPUProfile(&prof))
	burn(500 * time.Millisecond)
	pprof.StopCPUProfile()
	z, err := gzip.NewReader(&prof)
	must(err)
	raw, _ := io.ReadAll(z)
	check(bytes.Contains(raw, []byte("main.burn")), "the profile does not have burn")

	// A timer on the clock of the process does not run while it sleeps.
	ev := struct {
		value       uint64
		signo, kind int32
		pad         [48]byte
	}{signo: int32(syscall.SIGUSR1)}
	signal.Notify(c, syscall.SIGUSR1)
	var id int32
	_, e := sys(unix.SYS_TIMER_CREATE, 2, uintptr(unsafe.Pointer(&ev)), uintptr(unsafe.Pointer(&id)))
	check(e == 0, "timer_create: %v", e)
	spec := [4]int64{0, 0, 0, 100e6}
	sys(unix.SYS_TIMER_SETTIME, uintptr(id), 0, uintptr(unsafe.Pointer(&spec)), 0)
	time.Sleep(250 * time.Millisecond)
	check(len(c) == 0, "it went off while the process slept")
	burn(200 * time.Millisecond)
	check(within(time.Second, func() bool { return len(c) == 1 }), "%d signals after that", len(c))
	sys(unix.SYS_TIMER_DELETE, uintptr(id))

	must(unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: 1, Max: 1000}))
	signal.Notify(c, syscall.SIGXCPU)
	for len(c) > 0 {
		<-c
	}
	burn(1100 * time.Millisecond)
	check(within(time.Second, func() bool { return len(c) > 0 }), "no SIGXCPU")
}

func checkSched() {
	runtime.LockOSThread()
	var set unix.CPUSet
	must(unix.SchedGetaffinity(0, &set))
	all := set.Count()
	set.Zero()
	set.Set(0)
	must(unix.SchedSetaffinity(0, &set))
	set.Zero()
	must(unix.SchedGetaffinity(0, &set))
	check(set.Count() == 1 && set.IsSet(0), "the affinity: %d processors of %d", set.Count(), all)
	must(unix.Setpriority(unix.PRIO_PROCESS, 0, 5))
	prio, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
	check(prio == 15 && err == nil, "getpriority: %d %v", prio, err)
	err = unix.Setpriority(unix.PRIO_PROCESS, 0, -5)
	check(err == syscall.EACCES, "a higher priority: %v", err)
	a, err := unix.SchedGetAttr(0, 0)
	check(err == nil && a.Nice == 5 && a.Policy == 0, "sched_getattr: %v %v", a, err)
	r, _ := sys(unix.SYS_SCHED_GET_PRIORITY_MAX, 1)
	check(r == 99, "the highest FIFO priority: %d", r)
	param := int32(10)
	_, e := sys(unix.SYS_SCHED_SETSCHEDULER, 0, 1, uintptr(unsafe.Pointer(&param)))
	check(e == syscall.EPERM, "SCHED_FIFO: %v", e)
}

func read(name string) string {
	b, err := os.ReadFile(name)
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(string(b))
}

func checkCgroup() {
	const dir = "/sys/fs/cgroup/"
	for name, want := range map[string]string{
		"memory.max": "268435456", "cpu.max": "150000 100000", "pids.max": "40",
		"cgroup.controllers": "cpuset cpu io memory pids",
	} {
		check(read(dir+name) == want, "%s is %q", name, read(dir+name))
	}
	check(strings.Contains(read("/proc/self/mountinfo"), " /sys/fs/cgroup "), "mountinfo: %s", read("/proc/self/mountinfo"))
	check(strings.Contains(read(dir+"cgroup.procs"), fmt.Sprint(os.Getpid())), "cgroup.procs: %s", read(dir+"cgroup.procs"))
	check(strings.Contains(read("/proc/self/limits"), "Max stack size"), "limits: %s", read("/proc/self/limits"))
	check(os.WriteFile(dir+"memory.max", []byte("1"), 0) != nil, "memory.max can be written")
	// Up to the limit. The children do nothing but wait: Go would want more
	// threads for them.
	var pids []int
	for range 50 {
		pid, _, e := syscall.RawSyscall6(unix.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
		if pid == 0 && e == 0 {
			for {
				syscall.RawSyscall6(unix.SYS_PPOLL, 0, 0, 0, 0, 0, 0)
			}
		}
		if e != 0 {
			check(e == syscall.EAGAIN, "beyond the limit: %v", e)
			break
		}
		pids = append(pids, int(pid))
	}
	check(len(pids) > 20 && len(pids) < 40, "%d processes were made", len(pids))
	check(read(dir+"pids.current") == "40", "pids.current: %s", read(dir+"pids.current"))
	check(read(dir+"pids.events") == "max 1", "pids.events: %s", read(dir+"pids.events"))
	for _, pid := range pids {
		syscall.Kill(pid, syscall.SIGKILL)
		syscall.Wait4(pid, nil, 0, nil)
	}
}

func checkThrottle() {
	// Two threads with half a processor.
	var before, after syscall.Rusage
	syscall.Getrusage(0, &before)
	start := time.Now()
	for range 2 {
		go func() {
			for {
				for i := range 1000 {
					sink += i
				}
			}
		}()
	}
	time.Sleep(1500 * time.Millisecond)
	syscall.Getrusage(0, &after)
	cpu := time.Duration(after.Utime.Nano() - before.Utime.Nano() + after.Stime.Nano() - before.Stime.Nano())
	share := float64(cpu) / float64(time.Since(start))
	check(share > 0.35 && share < 0.65, "%.2f processors", share)
	check(!strings.Contains(read("/sys/fs/cgroup/cpu.stat"), "nr_throttled 0"), "cpu.stat: %s", read("/sys/fs/cgroup/cpu.stat"))
}
