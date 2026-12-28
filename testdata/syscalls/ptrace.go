package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

func init() {
	checks["ptrace"] = checkPtrace
	helpers["trace-traced"] = func([]string) { os.Exit(traceTarget(3)) }
	helpers["trace-threads"] = func([]string) {
		done := make(chan bool)
		for range 3 {
			go func() {
				runtime.LockOSThread() // ends the thread with the goroutine
				syscall.Getppid()
				done <- true
			}()
		}
		for range 3 {
			<-done
		}
		exec.Command("/proc/self/exe", "-trace-true").Run()
		os.Exit(7)
	}
	helpers["trace-true"] = func([]string) {}
	helpers["trace-sleep"] = func([]string) {
		fmt.Println("ready")
		start := time.Now()
		ts := syscall.Timespec{Nsec: 600e6}
		_, _, e := syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
		d := time.Since(start)
		fmt.Println(e == 0 && d >= 600*time.Millisecond && d < 5*time.Second, e, d)
	}
	helpers["trace-spin"] = func([]string) {
		fmt.Println("ready")
		pause()
		os.Exit(5)
	}
}

//go:noinline
func traceTarget(n int) int {
	if n > 10 {
		return n + 1
	}
	return n + 2
}

func ptrace(req, pid int, addr, data uintptr) error {
	_, _, e := syscall.RawSyscall6(syscall.SYS_PTRACE, uintptr(req), uintptr(pid), addr, data, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

const (
	seize       = 0x4206
	interrupt   = 0x4207
	listen      = 0x4208
	syscallInfo = 0x420e
	wall        = 0x40000000
	eventStop   = 128
)

// stop waits for the next stop of a traced thread, or of any.
func stop(pid int) (int, syscall.WaitStatus) {
	var ws syscall.WaitStatus
	for {
		p, err := syscall.Wait4(pid, &ws, wall, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			check(false, "wait4(%d): %v", pid, err)
			panic(err)
		}
		return p, ws
	}
}

// cont runs pid with req until stopped is true, and passes signals on.
func cont(pid, req int, stopped func(ws syscall.WaitStatus) bool) syscall.WaitStatus {
	sig := 0
	for {
		must(ptrace(req, pid, 0, uintptr(sig)))
		_, ws := stop(pid)
		if ws.Exited() || ws.Signaled() || stopped(ws) {
			return ws
		}
		sig = int(ws.StopSignal())
	}
}

func trapped(ws syscall.WaitStatus) bool { return ws.StopSignal() == syscall.SIGTRAP }

func procStatus(pid int, name string) string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, name+":\t"); ok {
			return v
		}
	}
	return ""
}

func startTraced(name string) int {
	cmd := exec.Command("/proc/self/exe", "-"+name)
	cmd.Stdout = os.Stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	must(cmd.Start())
	_, ws := stop(cmd.Process.Pid)
	check(ws.Stopped() && trapped(ws), "after exec: %#x", ws)
	return cmd.Process.Pid
}

func checkPtrace() {
	runtime.LockOSThread()
	traceBreak()
	traceSyscalls()
	traceThreads()
	traceAttach()
	traceSeize()
	traceOther()
}

// traceBreak sets a breakpoint, looks at what is there, goes on step by step
// and changes an argument.
func traceBreak() {
	pid := startTraced("trace-traced")
	check(procStatus(pid, "TracerPid") == fmt.Sprint(os.Getpid()), "TracerPid %q", procStatus(pid, "TracerPid"))
	check(procStatus(pid, "State") == "t (tracing stop)", "State %q", procStatus(pid, "State"))
	fn := reflect.ValueOf(traceTarget).Pointer()
	old := make([]byte, len(breakInsn))
	n, err := syscall.PtracePeekText(pid, fn, old)
	check(n == len(old) && err == nil, "peek %d %v", n, err)
	check(bytes.Equal(old, unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&fn))), len(old))), "peek read % x", old)
	_, err = syscall.PtracePokeText(pid, fn, breakInsn)
	check(err == nil, "poke: %v", err)

	ws := cont(pid, syscall.PTRACE_CONT, trapped)
	check(ws.Stopped(), "breakpoint: %#x", ws)
	var r syscall.PtraceRegs
	must(syscall.PtraceGetRegs(pid, &r))
	check(r.PC() == uint64(fn)+breakAdvance, "at %#x, not %#x", r.PC(), fn)
	check(*argument(&r) == 3, "argument %d", *argument(&r))
	r.SetPC(uint64(fn))
	*argument(&r) = 40
	must(syscall.PtraceSetRegs(pid, &r))

	mem, err := os.OpenFile(fmt.Sprintf("/proc/%d/mem", pid), os.O_RDWR, 0)
	must(err)
	b := make([]byte, len(old))
	_, err = mem.ReadAt(b, int64(fn))
	check(err == nil && bytes.Equal(b, breakInsn), "mem has % x, %v", b, err)
	_, err = mem.WriteAt(old, int64(fn))
	check(err == nil, "write mem: %v", err)
	_, err = mem.ReadAt(b, 8)
	check(err != nil, "read mem at 8")
	mem.Close()

	last := uint64(fn)
	for range 5 {
		ws = cont(pid, syscall.PTRACE_SINGLESTEP, trapped)
		check(ws.Stopped() && trapped(ws), "step: %#x", ws)
		must(syscall.PtraceGetRegs(pid, &r))
		check(r.PC() != last, "step stays at %#x", last)
		last = r.PC()
	}
	ws = cont(pid, syscall.PTRACE_CONT, trapped)
	check(ws.Exited() && ws.ExitStatus() == 41, "end: %#x", ws)
}

// traceSyscalls runs to the getppid of a thread and changes its result.
func traceSyscalls() {
	pid := startTraced("trace-traced")
	must(syscall.PtraceSetOptions(pid, syscall.PTRACE_O_TRACESYSGOOD|syscall.PTRACE_O_TRACEEXIT))
	sys := func(ws syscall.WaitStatus) bool { return ws.StopSignal() == syscall.SIGTRAP|0x80 || ws.TrapCause() > 0 }
	calls, last := 0, uint64(0)
	for {
		ws := cont(pid, syscall.PTRACE_SYSCALL, sys)
		if ws.TrapCause() == syscall.PTRACE_EVENT_EXIT {
			msg, err := syscall.PtraceGetEventMsg(pid)
			check(err == nil && msg == 5<<8, "exit event %#x %v", msg, err)
			break
		}
		if !ws.Stopped() {
			check(false, "syscalls: %#x", ws)
			return
		}
		var info [88]byte
		n, _, e := syscall.RawSyscall6(syscall.SYS_PTRACE, syscallInfo, uintptr(pid), unsafe.Sizeof(info), uintptr(unsafe.Pointer(&info)), 0, 0)
		le := binary.LittleEndian
		if calls%2 == 0 {
			last = le.Uint64(info[24:])
			check(e == 0 && n == 80 && info[0] == 1, "entry info %d %v %d", n, e, info[0])
		} else {
			check(e == 0 && n == 33 && info[0] == 2, "exit info %d %v %d", n, e, info[0])
		}
		calls++
	}
	check(calls > 4 && last == syscall.SYS_EXIT_GROUP, "%d calls, last %d", calls, last)
	ws := cont(pid, syscall.PTRACE_CONT, trapped)
	check(ws.Exited() && ws.ExitStatus() == 5, "end: %#x", ws)
}

// traceThreads follows threads and children.
func traceThreads() {
	pid := startTraced("trace-threads")
	must(syscall.PtraceSetOptions(pid, syscall.PTRACE_O_TRACECLONE|syscall.PTRACE_O_TRACEFORK|syscall.PTRACE_O_TRACEVFORK|
		syscall.PTRACE_O_TRACEVFORKDONE|syscall.PTRACE_O_TRACEEXEC))
	must(ptrace(syscall.PTRACE_CONT, pid, 0, 0))
	events, ended := map[int]int{}, map[int]syscall.WaitStatus{}
	began := map[int]bool{pid: true}
	for {
		p, ws := stop(-1)
		if !ws.Stopped() {
			ended[p] = ws
			if p == pid {
				break
			}
			continue
		}
		sig := 0
		if c := ws.TrapCause(); c > 0 {
			events[c]++
			// os.Exit(7) on one thread kills the others even in an event
			// stop, a runtime thread's clone say: then the message is gone
			// (ESRCH), and the thread's end comes next.
			if msg, err := syscall.PtraceGetEventMsg(p); c != syscall.PTRACE_EVENT_EXEC && err != syscall.ESRCH {
				check(err == nil && msg > 1, "event %d: message %d, %v", c, msg, err)
			}
		} else if ws.StopSignal() == syscall.SIGSTOP && !began[p] {
			began[p] = true
		} else {
			sig = int(ws.StopSignal())
		}
		if err := ptrace(syscall.PTRACE_CONT, p, 0, uintptr(sig)); err != syscall.ESRCH { // another thread may have ended the process
			must(err)
		}
	}
	check(ended[pid].ExitStatus() == 7, "end: %#x", ended[pid])
	check(events[syscall.PTRACE_EVENT_CLONE] >= 3 && events[syscall.PTRACE_EVENT_EXEC] == 1 &&
		events[syscall.PTRACE_EVENT_VFORK] >= 1 && events[syscall.PTRACE_EVENT_VFORK_DONE] == events[syscall.PTRACE_EVENT_VFORK], "events %v", events)
	check(len(ended) >= 5 && len(began) >= 5, "%d began, %d ended", len(began), len(ended))
}

// traceAttach stops a process in a system call, which goes on afterwards.
func traceAttach() {
	os.Setenv("GODEBUG", "asyncpreemptoff=1") // whose signals end the sleep, too
	h := start("trace-sleep")
	os.Unsetenv("GODEBUG")
	check(h.line() == "ready", "sleep does not start")
	pid := h.Process.Pid
	time.Sleep(50 * time.Millisecond)
	must(syscall.PtraceAttach(pid))
	_, ws := stop(pid)
	check(ws.Stopped() && ws.StopSignal() == syscall.SIGSTOP, "attach: %#x", ws)
	check(syscall.PtraceAttach(pid) == syscall.EPERM, "attached twice")
	var r syscall.PtraceRegs
	must(syscall.PtraceGetRegs(pid, &r))
	must(syscall.PtraceSetRegs(pid, &r))
	must(syscall.PtraceDetach(pid))
	s := h.line()
	check(strings.HasPrefix(s, "true"), "sleep after attach: %s", s)
	check(procStatus(pid, "TracerPid") != fmt.Sprint(os.Getpid()), "still traced")
	h.end()
}

// traceSeize interrupts a process, and sees it stop and continue.
func traceSeize() {
	h := start("trace-spin")
	check(h.line() == "ready", "spin does not start")
	pid := h.Process.Pid
	check(ptrace(seize, pid, 0, 1<<31) == syscall.EIO, "bad option")
	must(ptrace(seize, pid, 0, syscall.PTRACE_O_TRACESYSGOOD))
	check(ptrace(syscall.PTRACE_CONT, pid, 0, 0) == syscall.ESRCH, "cont while it runs")
	must(ptrace(interrupt, pid, 0, 0))
	_, ws := stop(pid)
	check(ws>>8 == syscall.WaitStatus(syscall.SIGTRAP)|eventStop<<8, "interrupt: %#x", ws)
	must(ptrace(syscall.PTRACE_CONT, pid, 0, 0))

	// To the thread: any other, which is not traced, could take that for the
	// process.
	syscall.Tgkill(pid, pid, syscall.SIGSTOP)
	_, ws = stop(pid)
	check(ws>>8 == syscall.WaitStatus(syscall.SIGSTOP), "SIGSTOP: %#x", ws)
	must(ptrace(syscall.PTRACE_CONT, pid, 0, uintptr(syscall.SIGSTOP)))
	_, ws = stop(pid)
	check(ws>>8 == syscall.WaitStatus(syscall.SIGSTOP)|eventStop<<8, "group stop: %#x", ws)
	must(ptrace(listen, pid, 0, 0))
	time.Sleep(20 * time.Millisecond)
	var none syscall.WaitStatus
	p, err := syscall.Wait4(pid, &none, wall|syscall.WNOHANG, nil)
	check(p == 0 && err == nil, "listening: %d %v %#x", p, err, none)
	syscall.Tgkill(pid, pid, syscall.SIGCONT)
	for again := true; again; {
		_, ws = stop(pid)
		sig := 0
		if again = ws.StopSignal() == syscall.SIGCONT; again {
			sig = int(syscall.SIGCONT)
		} else {
			check(ws>>8 == syscall.WaitStatus(syscall.SIGTRAP)|eventStop<<8, "after SIGCONT: %#x", ws)
		}
		must(ptrace(syscall.PTRACE_CONT, pid, 0, uintptr(sig)))
	}
	h.next()
	for {
		if _, ws = stop(pid); !ws.Stopped() {
			break
		}
		// os.Exit may run on another thread, which is not traced: its
		// exit_group kills this one even in a stop (one for the runtime's
		// SIGURG, say), and then there is nothing to continue. Its end
		// comes next.
		if err := ptrace(syscall.PTRACE_CONT, pid, 0, uintptr(ws.StopSignal())); err != syscall.ESRCH {
			must(err)
		}
	}
	check(ws.Exited() && ws.ExitStatus() == 5, "end: %#x", ws)
}

// traceOther traces a process that is not a child: the parent hears of its
// end after the tracer.
func traceOther() {
	parent := start("trace-parent")
	var pid int
	fmt.Sscan(parent.line(), &pid)
	must(ptrace(seize, pid, 0, 0))
	parent.next() // it kills the child and waits for it
	_, ws := stop(pid)
	check(ws.Signaled() && ws.Signal() == syscall.SIGKILL, "grandchild: %#x", ws)
	s := parent.line()
	check(s == "signal: killed", "parent saw %q", s)
	parent.end()
}

func init() {
	helpers["trace-parent"] = func([]string) {
		c := start("trace-spin")
		c.line()
		fmt.Println(c.Process.Pid)
		pause()
		c.Process.Kill()
		fmt.Println(c.Wait())
		pause()
	}
}
