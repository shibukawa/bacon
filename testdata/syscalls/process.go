package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	checks["pdeathsig"] = checkPdeathsig
	checks["subreaper"] = checkSubreaper
	checks["pidfd"] = checkPidfd
	checks["robust"] = checkRobust
	checks["seccomp"] = checkSeccomp
	// parent starts a grandchild that wants a signal when parent is gone.
	helpers["parent"] = func(a []string) {
		runtime.LockOSThread()
		cmd := exec.Command("/proc/self/exe", append([]string{"-sleeper"}, a...)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stdout
		if len(a) == 0 {
			cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGUSR1}
		}
		r, w, err := os.Pipe() // closed once the sleeper waits for the signal
		must(err)
		cmd.ExtraFiles = []*os.File{w}
		must(cmd.Start())
		w.Close()
		r.Read(make([]byte, 1))
	}
	helpers["sleeper"] = func(a []string) {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGUSR1)
		fmt.Println("pid", os.Getpid())
		unix.Close(3)
		if len(a) == 0 {
			<-c
			fmt.Println("signal")
		}
		time.Sleep(300 * time.Millisecond)
		fmt.Println("parent", os.Getppid())
	}
	helpers["sleep"] = func([]string) {
		fmt.Println("ready")
		pause()
		os.Exit(7)
	}
	helpers["robust"] = func(a []string) {
		f, err := os.OpenFile(a[0], os.O_RDWR, 0)
		must(err)
		m, err := unix.Mmap(int(f.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		must(err)
		runtime.LockOSThread()
		// The head at 64, one lock at 128 whose word is at +32.
		base := uintptr(unsafe.Pointer(&m[0]))
		*(*uintptr)(unsafe.Pointer(&m[64])) = base + 128
		*(*int64)(unsafe.Pointer(&m[72])) = 32
		*(*uintptr)(unsafe.Pointer(&m[80])) = 0
		*(*uintptr)(unsafe.Pointer(&m[128])) = base + 64
		*(*uint32)(unsafe.Pointer(&m[160])) = uint32(unix.Gettid()) | 0x80000000
		_, _, e := unix.RawSyscall(unix.SYS_SET_ROBUST_LIST, base+64, 24, 0)
		fmt.Println("owned", e)
		pause()
		unix.RawSyscall(unix.SYS_EXIT_GROUP, 0, 0, 0)
	}
	helpers["seccomp"] = func(a []string) {
		runtime.LockOSThread()
		must(unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
		ret, _ := strconv.ParseUint(a[0], 0, 32)
		must(install(unix.SYS_GETPRIORITY, uint32(ret), 0))
		st, _ := os.ReadFile("/proc/thread-self/status")
		fmt.Println(strings.Contains(string(st), "Seccomp:\t2\nSeccomp_filters:\t1\n"))
		_, _, e := unix.RawSyscall(unix.SYS_GETPRIORITY, 0, 0, 0)
		fmt.Println(int(e))
		// Children have the filter too.
		if len(a) == 1 {
			out, _ := exec.Command("/proc/self/exe", "-prio").Output()
			fmt.Print(string(out))
		}
	}
	helpers["prio"] = func([]string) {
		_, _, e := unix.RawSyscall(unix.SYS_GETPRIORITY, 0, 0, 0)
		fmt.Println(int(e))
	}
}

func checkPdeathsig() {
	h := start("parent")
	check(strings.HasPrefix(h.line(), "pid"), "grandchild")
	check(h.line() == "signal", "PR_SET_PDEATHSIG")
	check(h.line() == "parent 1", "new parent")
	h.end()
	must(unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGHUP), 0, 0, 0))
	var sig int32
	must(unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&sig)), 0, 0, 0))
	check(sig == int32(unix.SIGHUP), "PR_GET_PDEATHSIG: %d", sig)
}

func checkSubreaper() {
	// This process is 1 already: the reaper has to be another.
	if os.Getpid() == 1 {
		cmd := exec.Command("/proc/self/exe", "subreaper")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
		check(cmd.Run() == nil, "the reaper")
		os.Exit(0)
	}
	must(unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0))
	h := start("parent", "stay")
	var pid int
	fmt.Sscanf(h.line(), "pid %d", &pid)
	h.Wait()
	check(h.line() == fmt.Sprint("parent ", os.Getpid()), "parent of the orphan")
	var ws unix.WaitStatus
	got, err := unix.Wait4(pid, &ws, 0, nil)
	check(got == pid && err == nil, "wait for the orphan: %d %v", got, err)
}

func checkPidfd() {
	h := start("sleep")
	check(h.line() == "ready", "helper")
	fd, err := unix.PidfdOpen(h.Process.Pid, 0)
	must(err)
	poll := func(ms int) int {
		p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, _ := unix.Poll(p, ms)
		return n
	}
	check(poll(0) == 0, "readable while the process runs")
	// Its standard output, duplicated from outside.
	out, err := unix.PidfdGetfd(fd, 1, 0)
	must(err)
	unix.Write(out, []byte("from outside\n"))
	check(h.line() == "from outside", "pidfd_getfd")
	unix.Close(out)
	check(unix.PidfdSendSignal(fd, 0, nil, 0) == nil, "signal 0")
	h.next()
	check(poll(5000) == 1, "readable after the exit")
	var si unix.Siginfo
	must(unix.Waitid(unix.P_PIDFD, fd, &si, unix.WEXITED, nil))
	status := *(*int32)(unsafe.Add(unsafe.Pointer(&si), 24))
	check(status == 7, "status %d", status)
	check(unix.PidfdSendSignal(fd, 0, nil, 0) == unix.ESRCH, "signal to a reaped process")
	_, err = unix.PidfdOpen(99999, 0)
	check(err == unix.ESRCH, "pidfd of nobody: %v", err)
	h.end()

	// Go uses CLONE_PIDFD to start processes.
	var pfd int
	cmd := exec.Command("/proc/self/exe", "-sleep")
	cmd.SysProcAttr = &syscall.SysProcAttr{PidFD: &pfd}
	must(cmd.Start())
	check(pfd > 2, "CLONE_PIDFD: %d", pfd)
	must(unix.PidfdSendSignal(pfd, unix.SIGKILL, nil, 0))
	err = cmd.Wait()
	check(strings.Contains(fmt.Sprint(err), "killed"), "after the signal: %v", err)
}

func checkRobust() {
	const p = "/dev/shm/lock"
	must(os.WriteFile(p, make([]byte, 4096), 0o644))
	f, _ := os.OpenFile(p, os.O_RDWR, 0)
	m, err := unix.Mmap(int(f.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	must(err)
	word := (*uint32)(unsafe.Pointer(&m[160]))
	h := start("robust", p)
	check(h.line() == "owned errno 0", "helper")
	old := *word
	woken := make(chan syscall.Errno, 1)
	go func() {
		ts := unix.NsecToTimespec(5e9)
		_, _, e := unix.Syscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(word)), 0, uintptr(old), uintptr(unsafe.Pointer(&ts)), 0, 0)
		woken <- e
	}()
	time.Sleep(50 * time.Millisecond)
	h.next()
	check(<-woken == 0, "the waiter was not woken")
	check(*word == 0xC0000000, "futex word %#x, was %#x", *word, old)
	h.end()
}

func install(nr uint32, ret uint32, flags uintptr) error {
	prog := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: nr, Jf: 1},
		{Code: unix.BPF_RET | unix.BPF_K, K: ret},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	fp := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	_, _, e := unix.RawSyscall(unix.SYS_SECCOMP, 1, flags, uintptr(unsafe.Pointer(&fp)))
	if e != 0 {
		return e
	}
	return nil
}

func checkSeccomp() {
	run := func(ret uint32, args ...string) (string, error) {
		out, err := exec.Command("/proc/self/exe", append([]string{"-seccomp", fmt.Sprint(ret)}, args...)...).Output()
		return string(out), err
	}
	out, err := run(unix.SECCOMP_RET_ERRNO | 42)
	check(out == "true\n42\n42\n" && err == nil, "errno: %q %v", out, err)
	out, err = run(unix.SECCOMP_RET_KILL_PROCESS)
	check(out == "true\n" && strings.Contains(fmt.Sprint(err), "bad system call"), "kill: %q %v", out, err)
	// The Go runtime dies of a SIGSYS from the kernel, with a message.
	out, err = run(unix.SECCOMP_RET_TRAP)
	check(out == "true\n" && err != nil, "trap: %q %v", out, err)
	out, err = run(unix.SECCOMP_RET_TRACE, "x")
	check(out == "true\n38\n" && err == nil, "trace without a tracer: %q %v", out, err)

	// All threads.
	must(install(unix.SYS_GETPRIORITY, unix.SECCOMP_RET_ERRNO|5, unix.SECCOMP_FILTER_FLAG_TSYNC))
	done := make(chan syscall.Errno)
	for range 4 {
		go func() {
			runtime.LockOSThread()
			_, _, e := unix.RawSyscall(unix.SYS_GETPRIORITY, 0, 0, 0)
			time.Sleep(10 * time.Millisecond)
			done <- e
		}()
	}
	for range 4 {
		e := <-done
		check(e == 5, "TSYNC: %d", e)
	}
	bad := []unix.SockFilter{{Code: unix.BPF_JMP | unix.BPF_JA, K: 5}}
	fp := unix.SockFprog{Len: 1, Filter: &bad[0]}
	_, _, e := unix.RawSyscall(unix.SYS_SECCOMP, 1, 0, uintptr(unsafe.Pointer(&fp)))
	check(e == unix.EINVAL, "invalid program: %v", e)
}
