// Command seccomp checks seccomp filters with hand-written BPF: the
// permission check, actions (ERRNO, TRAP with its siginfo, TRACE and
// USER_NOTIF without a listener, LOG, KILL_THREAD, KILL_PROCESS), stacked
// filters, TSYNC, inheritance over fork and execve, strict mode,
// SECCOMP_GET_ACTION_AVAIL and /proc/PID/status. Filters go into children
// (this program run again), so that the first process stays as it was. It
// prints "ok" or what went wrong.
//
// It runs on arm64 only: the SIGSYS handler is machine code.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
)

const (
	sysSeccomp = 277

	setModeStrict  = 0
	setModeFilter  = 1
	getActionAvail = 2

	flagTsync      = 1
	flagTsyncEsrch = 16
	flagListener   = 8

	retKillProcess = 0x80000000
	retKillThread  = 0x00000000
	retTrap        = 0x00030000
	retErrno       = 0x00050000
	retUserNotif   = 0x7fc00000
	retTrace       = 0x7ff00000
	retLog         = 0x7ffc0000
	retAllow       = 0x7fff0000

	auditArchAarch64 = 0xC00000B7

	prSetNoNewPrivs = 38
	prGetNoNewPrivs = 39
	prGetSeccomp    = 21

	magic = 0x5eccdeed // in an argument that the calls below do not have
)

type insn struct {
	code   uint16
	jt, jf uint8
	k      uint32
}

func stmt(code uint16, k uint32) insn        { return insn{code: code, k: k} }
func jeq(k uint32, jt, jf uint8) insn        { return insn{code: 0x15, jt: jt, jf: jf, k: k} }
func ld(off uint32) insn                     { return stmt(0x20, off) }
func ret(k uint32) insn                      { return stmt(0x06, k) }
func onCall(nr uint32, action uint32) []insn { return []insn{ld(0), jeq(nr, 0, 1), ret(action)} }
func onCallArg(nr, arg, k, action uint32) []insn {
	return []insn{ld(0), jeq(nr, 0, 3), ld(16 + 8*arg), jeq(k, 0, 1), ret(action)}
}

func prog(parts ...[]insn) []insn {
	var p []insn
	for _, x := range parts {
		p = append(p, x...)
	}
	return append(p, ret(retAllow))
}

func install(p []insn, flags uintptr) (uintptr, syscall.Errno) {
	fprog := struct {
		n   uint16
		_   [6]byte
		ptr *insn
	}{n: uint16(len(p)), ptr: &p[0]}
	r, _, e := syscall.RawSyscall(sysSeccomp, setModeFilter, flags, uintptr(unsafe.Pointer(&fprog)))
	runtime.KeepAlive(p)
	return r, e
}

func noNewPrivs() {
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); e != 0 {
		fail("PR_SET_NO_NEW_PRIVS: %v", e)
	}
}

func init() { runtime.LockOSThread() }

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "filters":
			filters()
		case "inherit":
			inherit()
		case "killprocess":
			killProcess()
		case "killthread":
			killThread()
		}
		return
	}
	checks()
	for f, want := range map[string]string{
		"actions_avail":  "kill_process kill_thread trap errno trace log allow\n",
		"actions_logged": "kill_process kill_thread trap errno user_notif trace log\n",
	} {
		if b, err := os.ReadFile("/proc/sys/kernel/seccomp/" + f); err != nil || string(b) != want {
			fail("%s: %q %v", f, b, err)
		}
	}
	// Each one dies of its filter or prints ok.
	for _, c := range []struct {
		mode string
		sig  syscall.Signal // 0: exits with 0 and prints ok
	}{
		{"filters", 0},
		{"killprocess", syscall.SIGSYS},
		{"killthread", 0},
	} {
		cmd := exec.Command("/proc/self/exe", c.mode)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		cmd.Run()
		ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
		switch {
		case c.sig == 0 && (!ws.Exited() || ws.ExitStatus() != 0 || out.String() != "ok\n"):
			fail("%s: %v: %s", c.mode, cmd.ProcessState, out.String())
		case c.sig != 0 && (!ws.Signaled() || ws.Signal() != c.sig):
			fail("%s: %v, want death by %v: %s", c.mode, cmd.ProcessState, c.sig, out.String())
		}
	}
	strict()
	alone()
	fmt.Println("ok")
}

// checks are what refuses filters, in the first process.
func checks() {
	if s := status("Seccomp"); s != "0" {
		fail("Seccomp: %q", s)
	}
	nnp, _, _ := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetNoNewPrivs, 0, 0, 0, 0, 0)
	if nnp == 0 {
		// Without no_new_privs and CAP_SYS_ADMIN (not in Docker's set).
		if _, e := install(prog(), 0); e != syscall.EACCES {
			fail("a filter without no_new_privs: %v", e)
		}
	}
	for _, c := range []struct {
		name string
		p    []insn
	}{
		{"no return", []insn{ld(0)}},
		{"a load past seccomp_data", []insn{ld(64), ret(retAllow)}},
		{"a half-word load", []insn{stmt(0x28, 0), ret(retAllow)}},
		{"a jump out", []insn{jeq(0, 5, 0), ret(retAllow)}},
	} {
		noNewPrivs()
		if _, e := install(c.p, 0); e != syscall.EINVAL {
			fail("a filter with %s: %v", c.name, e)
		}
	}
	if _, e := install(prog(), flagListener); e == 0 {
		fail("a listener without support for one")
	}
	if _, e := install(prog(), 1<<20); e != syscall.EINVAL {
		fail("unknown flags: %v", e)
	}
	for _, c := range []struct {
		action uint32
		want   syscall.Errno
	}{
		{retAllow, 0}, {retKillProcess, 0}, {retKillThread, 0}, {retTrap, 0}, {retErrno, 0},
		{retTrace, 0}, {retLog, 0}, {retUserNotif, syscall.EOPNOTSUPP}, {0x12340000, syscall.EOPNOTSUPP},
	} {
		a := c.action
		if _, _, e := syscall.RawSyscall(sysSeccomp, getActionAvail, 0, uintptr(unsafe.Pointer(&a))); e != c.want {
			fail("SECCOMP_GET_ACTION_AVAIL %#x: %v", c.action, e)
		}
	}
	if s := status("Seccomp"); s != "0" {
		fail("Seccomp after refused filters: %q", s)
	}
}

// The SIGSYS handler, machine code: it copies si_syscall, si_arch,
// si_call_addr, si_errno, si_code and the PC and x0 of the context to
// trapped, and makes the call return 0x5151.
var trapped struct {
	syscall, arch uint32
	callAddr      uint64
	errno, code   int32
	pc, x0        uint64
}

func handler() (handler, restorer uintptr) {
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	ldrW := func(t, n, off int) uint32 { return 0xB9400000 | uint32(off/4)<<10 | uint32(n)<<5 | uint32(t) }
	strW := func(t, n, off int) uint32 { return 0xB9000000 | uint32(off/4)<<10 | uint32(n)<<5 | uint32(t) }
	ldrX := func(t, n, off int) uint32 { return 0xF9400000 | uint32(off/8)<<10 | uint32(n)<<5 | uint32(t) }
	strX := func(t, n, off int) uint32 { return 0xF9000000 | uint32(off/8)<<10 | uint32(n)<<5 | uint32(t) }
	buf := uint64(uintptr(unsafe.Pointer(&trapped)))
	const ucPC, ucX0 = 176 + 264, 176 + 8 // in struct ucontext
	code := []uint32{
		arm64.MOVZ(3, uint16(buf), 0), arm64.MOVK(3, uint16(buf>>16), 16),
		arm64.MOVK(3, uint16(buf>>32), 32), arm64.MOVK(3, uint16(buf>>48), 48),
		ldrW(4, 1, 24), strW(4, 3, 0), // si_syscall
		ldrW(4, 1, 28), strW(4, 3, 4), // si_arch
		ldrX(4, 1, 16), strX(4, 3, 8), // si_call_addr
		ldrW(4, 1, 4), strW(4, 3, 16), // si_errno
		ldrW(4, 1, 8), strW(4, 3, 20), // si_code
		ldrX(4, 2, ucPC), strX(4, 3, 24),
		ldrX(4, 2, ucX0), strX(4, 3, 32),
		arm64.MOVZ(4, 0x5151, 0), strX(4, 2, ucX0),
		0xD65F03C0, // ret
		// The restorer.
		arm64.MOVZ(8, uint16(syscall.SYS_RT_SIGRETURN), 0), arm64.SVC(0),
	}
	for i, w := range code {
		binary.LittleEndian.PutUint32(mem[4*i:], w)
	}
	if err := syscall.Mprotect(mem, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		fail("mprotect: %v", err)
	}
	base := uintptr(unsafe.Pointer(&mem[0]))
	return base, base + uintptr(4*(len(code)-2))
}

// filters runs as a child and installs filters on all its threads.
func filters() {
	// A thread with a filter of its own: TSYNC cannot replace it.
	tidc, stop := make(chan int), make(chan struct{})
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		noNewPrivs()
		if _, e := install(prog(), 0); e != 0 {
			fail("a filter of one thread: %v", e)
		}
		tidc <- syscall.Gettid()
		<-stop
	}()
	tid := <-tidc
	noNewPrivs()
	if r, e := install(prog(), flagTsync); e != 0 || int(r) != tid {
		fail("TSYNC with a thread under another filter: %d %v, want %d", r, e, tid)
	}
	if _, e := install(prog(), flagTsync|flagTsyncEsrch); e != syscall.ESRCH {
		fail("TSYNC_ESRCH: %v", e)
	}
	close(stop)
	time.Sleep(100 * time.Millisecond) // it ends

	first := prog(
		[]insn{ld(4), jeq(auditArchAarch64, 1, 0), ret(retKillProcess)},
		onCall(syscall.SYS_GETPID, retErrno|uint32(syscall.EPERM)),
		onCallArg(syscall.SYS_UNAME, 1, magic, retTrap|0x42),
		onCallArg(syscall.SYS_CLOSE, 0, 0x7777, retErrno|uint32(syscall.ENOTSUP)),
		onCallArg(syscall.SYS_GETPGID, 1, magic, retTrace),
		onCallArg(syscall.SYS_GETSID, 1, magic, retUserNotif),
		onCallArg(syscall.SYS_GETPRIORITY, 2, magic, retErrno|5000),
		onCallArg(syscall.SYS_GETEGID, 1, magic, retLog),
		onCallArg(syscall.SYS_GETPPID, 1, magic, retErrno|uint32(syscall.EIO)),
	)
	// A thread that is there before the filters (new ones come from any
	// thread, maybe this one with both).
	other, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		<-other
		if m, _, _ := syscall.RawSyscall6(syscall.SYS_PRCTL, prGetSeccomp, 0, 0, 0, 0, 0); m != 2 {
			fail("PR_GET_SECCOMP of another thread: %d", m)
		}
		if s := threadStatus("Seccomp_filters"); s != "1" {
			fail("Seccomp_filters of another thread: %q", s)
		}
		if _, _, e := syscall.RawSyscall(syscall.SYS_GETPPID, 0, magic, 0); e != syscall.EIO {
			fail("getppid on another thread: %v", e)
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if r, e := install(first, flagTsync); r != 0 || e != 0 {
		fail("TSYNC: %d %v", r, e)
	}
	// The newer filter wins between equal actions.
	if _, e := install(prog(onCall(syscall.SYS_GETPPID, retErrno|uint32(syscall.EACCES))), 0); e != 0 {
		fail("a second filter: %v", e)
	}

	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPID, 0, 0, 0); e != syscall.EPERM {
		fail("getpid: %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_CLOSE, 0x7777, 0, 0); e != syscall.ENOTSUP {
		fail("close(0x7777): %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_CLOSE, 0x7778, 0, 0); e != syscall.EBADF {
		fail("close(0x7778): %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPGID, 0, magic, 0); e != syscall.ENOSYS {
		fail("SECCOMP_RET_TRACE without a tracer: %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETSID, 0, magic, 0); e != syscall.ENOSYS {
		fail("SECCOMP_RET_USER_NOTIF without a listener: %v", e)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPRIORITY, 0, 0, magic); e != 4095 {
		fail("SECCOMP_RET_ERRNO|5000: %v", e)
	}
	if r, _, e := syscall.RawSyscall(syscall.SYS_GETEGID, 0, magic, 0); e != 0 || int(r) != os.Getegid() {
		fail("SECCOMP_RET_LOG: %d %v", r, e)
	}
	// This thread only, the second filter: it is there.
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPPID, 0, magic, 0); e != syscall.EACCES {
		fail("getppid under both: %v", e)
	}

	// The other thread got the first by TSYNC, not the second.
	close(other)
	<-done
	if s := threadStatus("Seccomp"); s != "2" {
		fail("Seccomp: %q", s)
	}
	if s := threadStatus("Seccomp_filters"); s != "2" {
		fail("Seccomp_filters: %q", s)
	}

	// SECCOMP_RET_TRAP: SIGSYS instead of the call.
	h, restorer := handler()
	act := struct{ handler, flags, restorer, mask uint64 }{
		uint64(h), 0x4 | 0x04000000 | 0x08000000, uint64(restorer), 0, // SA_SIGINFO|SA_RESTORER|SA_ONSTACK
	}
	if _, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(syscall.SIGSYS), uintptr(unsafe.Pointer(&act)), 0, 8, 0, 0); e != 0 {
		fail("rt_sigaction: %v", e)
	}
	var uts [390]byte
	r, _, e := syscall.RawSyscall(syscall.SYS_UNAME, uintptr(unsafe.Pointer(&uts)), magic, 0)
	if e != 0 || r != 0x5151 {
		fail("uname under SECCOMP_RET_TRAP: %#x %v", r, e)
	}
	if uts != [390]byte{} {
		fail("uname ran: %q", uts[:20])
	}
	tr := trapped
	if tr.syscall != syscall.SYS_UNAME || tr.arch != auditArchAarch64 || tr.errno != 0x42 || tr.code != 1 /* SYS_SECCOMP */ {
		fail("SIGSYS siginfo: %+v", tr)
	}
	if tr.callAddr == 0 || tr.callAddr != tr.pc {
		fail("si_call_addr %#x, PC %#x: both are after the svc", tr.callAddr, tr.pc)
	}
	if tr.x0 != uint64(uintptr(unsafe.Pointer(&uts))) {
		fail("x0 of a skipped call %#x: its first argument stays", tr.x0)
	}

	// Children and programs keep the filters.
	cmd := exec.Command("/proc/self/exe", "inherit")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok\n" {
		fail("inherit: %v: %s", err, out)
	}
	fmt.Println("ok")
}

func inherit() {
	if s := status("Seccomp"); s != "2" {
		fail("Seccomp after execve: %q", s)
	}
	if _, _, e := syscall.RawSyscall(syscall.SYS_GETPID, 0, 0, 0); e != syscall.EPERM {
		fail("getpid after execve: %v", e)
	}
	fmt.Println("ok")
}

func killProcess() {
	noNewPrivs()
	if _, e := install(prog(onCallArg(syscall.SYS_GETPPID, 1, magic, retKillProcess)), flagTsync); e != 0 {
		fail("install: %v", e)
	}
	syscall.RawSyscall(syscall.SYS_GETPPID, 0, magic, 0)
	fail("alive after SECCOMP_RET_KILL_PROCESS")
}

// killThread: the thread dies, the process lives.
func killThread() {
	noNewPrivs()
	if _, e := install(prog(onCallArg(syscall.SYS_GETPPID, 1, magic, retKillThread)), flagTsync); e != 0 {
		fail("install: %v", e)
	}
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		syscall.RawSyscall(syscall.SYS_GETPPID, 0, magic, 0)
		close(done)
	}()
	select {
	case <-done:
		fail("the thread lives after SECCOMP_RET_KILL_THREAD")
	case <-time.After(300 * time.Millisecond):
	}
	fmt.Println("ok")
}

// strict: a forked child (one thread, raw system calls) may only read,
// write and exit.
func strict() {
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		fail("pipe: %v", err)
	}
	one := [1]byte{1}
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		fail("clone: %v", e)
	}
	if pid == 0 {
		if _, _, e := syscall.RawSyscall(sysSeccomp, setModeStrict, 0, 0); e != 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 2, 0, 0)
		}
		syscall.RawSyscall(syscall.SYS_WRITE, uintptr(p[1]), uintptr(unsafe.Pointer(&one[0])), 1)
		syscall.RawSyscall(syscall.SYS_GETPID, 0, 0, 0)
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 3, 0, 0)
	}
	syscall.Close(p[1])
	var b [1]byte
	if n, _ := syscall.Read(p[0], b[:]); n != 1 {
		fail("the strict child could not write")
	}
	var ws syscall.WaitStatus
	syscall.Wait4(int(pid), &ws, 0, nil)
	if !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		fail("getpid in strict mode: %v", ws)
	}
}

// alone: SECCOMP_RET_KILL_THREAD in the only thread kills the process with
// SIGSYS.
func alone() {
	p := prog(onCall(syscall.SYS_GETPPID, retKillThread))
	fprog := struct {
		n   uint16
		_   [6]byte
		ptr *insn
	}{n: uint16(len(p)), ptr: &p[0]}
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		fail("clone: %v", e)
	}
	if pid == 0 {
		syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0)
		if _, _, e := syscall.RawSyscall(sysSeccomp, setModeFilter, 0, uintptr(unsafe.Pointer(&fprog))); e != 0 {
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 2, 0, 0)
		}
		syscall.RawSyscall(syscall.SYS_GETPPID, 0, 0, 0)
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 3, 0, 0)
	}
	var ws syscall.WaitStatus
	syscall.Wait4(int(pid), &ws, 0, nil)
	if !ws.Signaled() || ws.Signal() != syscall.SIGSYS {
		fail("SECCOMP_RET_KILL_THREAD of the only thread: %v (%d)", ws, ws.ExitStatus())
	}
	runtime.KeepAlive(p)
}

func status(name string) string { return field("/proc/self/status", name) }

func threadStatus(name string) string { return field("/proc/thread-self/status", name) }

func field(file, name string) string {
	b, err := os.ReadFile(file)
	if err != nil {
		fail("%v", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, name+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return "(none)"
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
