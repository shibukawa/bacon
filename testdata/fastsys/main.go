// Command fastsys checks the system calls that a fast path may answer in the
// guest (getpid and its kin, set_tid_address, rt_sigprocmask) against what
// the kernel says by other ways: /proc, fork, threads, pending signals, bad
// and lazily mapped pointers. It prints the name of each part as it starts it,
// and then "ok" or what went wrong. With the
// argument "bench" it prints the cost of each call instead.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	sigBlock   = 0
	sigUnblock = 1
	sigSetmask = 2

	sysGetpid  = syscall.SYS_GETPID
	sysGettid  = syscall.SYS_GETTID
	sysGetuid  = syscall.SYS_GETUID
	sysGeteuid = syscall.SYS_GETEUID
	sysGetgid  = syscall.SYS_GETGID
	sysGetegid = syscall.SYS_GETEGID
	sysMask    = syscall.SYS_RT_SIGPROCMASK
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "bench" {
		bench()
		return
	}
	if len(os.Args) > 2 && (os.Args[1] == "child" || os.Args[1] == "setres") {
		child()
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "time" {
		// time command...: how long the command took, in ms.
		start := time.Now()
		p, err := os.StartProcess(lookPath(os.Args[2]), os.Args[2:], &os.ProcAttr{Files: []*os.File{os.Stdin, nil, os.Stderr}})
		if err != nil {
			fail("%v", err)
		}
		p.Wait()
		fmt.Printf("%.1f\n", float64(time.Since(start).Microseconds())/1000)
		return
	}
	runtime.LockOSThread()
	// The name of each part before it runs: a test that gives up on a slow
	// host shows how far the program came, and one that hangs shows where.
	for _, part := range []struct {
		name string
		run  func()
	}{
		{"ids", ids}, {"creds", creds}, {"threads", threads}, {"forked", forked},
		{"masks", masks}, {"pending", pending}, {"pointers", pointers},
	} {
		fmt.Println(part.name)
		part.run()
	}
	fmt.Println("ok")
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}

func raw0(nr uintptr) uintptr {
	r, _, _ := syscall.RawSyscall(nr, 0, 0, 0)
	return r
}

// sigprocmask is rt_sigprocmask with raw pointers.
func sigprocmask(how, set, old, size uintptr) syscall.Errno {
	_, _, e := syscall.RawSyscall6(sysMask, how, set, old, size, 0, 0)
	return e
}

func mask() uint64 {
	var old uint64
	if e := sigprocmask(sigBlock, 0, uintptr(unsafe.Pointer(&old)), 8); e != 0 {
		fail("rt_sigprocmask(NULL, &old): %v", e)
	}
	return old
}

func setMask(m uint64) {
	if e := sigprocmask(sigSetmask, uintptr(unsafe.Pointer(&m)), 0, 8); e != 0 {
		fail("rt_sigprocmask(SIG_SETMASK, %#x): %v", m, e)
	}
}

func bit(s syscall.Signal) uint64 { return 1 << (s - 1) }

// status returns the fields of a "Name:\tvalues" line of /proc/self/status.
func status(name string) []string {
	b, err := os.ReadFile("/proc/thread-self/status")
	if err != nil {
		b, err = os.ReadFile("/proc/self/status")
	}
	if err != nil {
		fail("%v", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, name+":"); ok {
			return strings.Fields(v)
		}
	}
	fail("no %s in /proc/self/status", name)
	return nil
}

func num(s string) uintptr {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		fail("%q: %v", s, err)
	}
	return uintptr(n)
}

// ids compares getpid, gettid and the IDs with /proc.
func ids() {
	link, err := os.Readlink("/proc/self")
	if err != nil {
		fail("%v", err)
	}
	if pid := raw0(sysGetpid); pid != num(link) {
		fail("getpid %d, /proc/self is %s", pid, link)
	}
	tid := raw0(sysGettid)
	if s := status("Pid"); num(s[0]) != tid {
		fail("gettid %d, /proc/thread-self/status says %s", tid, s[0])
	}
	checkCreds("start")
}

func checkCreds(when string) {
	u, g := status("Uid"), status("Gid")
	got := [4]uintptr{raw0(sysGetuid), raw0(sysGeteuid), raw0(sysGetgid), raw0(sysGetegid)}
	want := [4]uintptr{num(u[0]), num(u[1]), num(g[0]), num(g[1])}
	if got != want {
		fail("%s: getuid/geteuid/getgid/getegid %v, /proc says %v", when, got, want)
	}
}

// creds checks the IDs in children: one that bacon starts with others,
// and one that changes its own (setresuid changes them for all threads in
// bacon, so not in this process).
func creds() {
	cmd := exec(os.Args[0], "child", strconv.Itoa(os.Getpid()))
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1234, Gid: 5678, NoSetGroups: true}}
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "child ok\n" {
		fail("child: %v %q", err, out)
	}
	cmd = exec(os.Args[0], "setres", strconv.Itoa(os.Getpid()))
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "child ok\n" {
		fail("child that changes its IDs: %v %q", err, out)
	}
}

// child runs as the child of the pid in its argument: with uid 1234 and gid
// 5678, or as root and changes them.
func child() {
	runtime.LockOSThread()
	if pid, ppid := raw0(sysGetpid), raw0(syscall.SYS_GETPPID); pid == ppid || strconv.Itoa(int(ppid)) != os.Args[2] {
		fail("child: getpid %d getppid %d, parent %s", pid, ppid, os.Args[2])
	}
	ids()
	if os.Args[1] == "setres" {
		if _, _, e := syscall.RawSyscall(syscall.SYS_SETRESGID, 1000, 2000, 0); e != 0 {
			fail("setresgid: %v", e)
		}
		if g, eg := raw0(sysGetgid), raw0(sysGetegid); g != 1000 || eg != 2000 {
			fail("getgid %d getegid %d after setresgid(1000, 2000, 0)", g, eg)
		}
		checkCreds("after setresgid")
		if _, _, e := syscall.RawSyscall(syscall.SYS_SETRESUID, 1001, 1002, 0); e != 0 {
			fail("setresuid: %v", e)
		}
		if u, eu := raw0(sysGetuid), raw0(sysGeteuid); u != 1001 || eu != 1002 {
			fail("getuid %d geteuid %d after setresuid(1001, 1002, 0)", u, eu)
		}
		checkCreds("after setresuid")
		// From the other threads too.
		done := make(chan struct{})
		for range 4 {
			go func() {
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				if u, eu := raw0(sysGetuid), raw0(sysGeteuid); u != 1001 || eu != 1002 {
					fail("other thread: getuid %d geteuid %d after setresuid(1001, 1002, 0)", u, eu)
				}
				done <- struct{}{}
			}()
		}
		for range 4 {
			<-done
		}
	} else if u, g := raw0(sysGetuid), raw0(sysGetgid); u != 1234 || g != 5678 {
		fail("child: getuid %d getgid %d", u, g)
	}
	fmt.Println("child ok")
}

// threads checks gettid on many threads at once.
func threads() {
	pid := raw0(sysGetpid)
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			tid := raw0(sysGettid)
			if s := status("Pid"); num(s[0]) != tid {
				fail("thread: gettid %d, /proc/thread-self/status says %s", tid, s[0])
			}
			for range 10000 {
				if t := raw0(sysGettid); t != tid {
					fail("thread: gettid %d, then %d", tid, t)
				}
				if p := raw0(sysGetpid); p != pid {
					fail("thread: getpid %d, want %d", p, pid)
				}
				runtime.Gosched()
			}
		}()
	}
	wg.Wait()
}

// forked checks getpid in a raw fork's child, and its set_tid_address: the
// kernel clears the word when the child exits.
func forked() {
	shared, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	word := (*[3]uint32)(unsafe.Pointer(&shared[0]))
	parent := raw0(sysGetpid)
	pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
	if e != 0 {
		fail("clone: %v", e)
	}
	if pid == 0 {
		// The child: raw system calls only.
		p := raw0(sysGetpid)
		word[1] = uint32(p)
		t, _, _ := syscall.RawSyscall(syscall.SYS_SET_TID_ADDRESS, uintptr(unsafe.Pointer(&word[0])), 0, 0)
		word[0] = uint32(t)
		word[2] = uint32(raw0(syscall.SYS_GETPPID))
		syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 0, 0, 0)
	}
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(int(pid), &ws, 0, nil); err != nil || ws.ExitStatus() != 0 {
		fail("wait4: %v %v", err, ws)
	}
	if word[1] != uint32(pid) || word[2] != uint32(parent) {
		fail("fork: child's getpid %d getppid %d, want %d %d", word[1], word[2], pid, parent)
	}
	if word[0] != 0 {
		fail("fork: set_tid_address word %d after the child's exit, want 0", word[0])
	}
	syscall.Munmap(shared)
}

// masks checks the mask's arithmetic, and what may not be blocked.
func masks() {
	orig := mask()
	defer setMask(orig)
	setMask(0)
	usr := bit(syscall.SIGUSR1) | bit(syscall.SIGUSR2)
	var old uint64
	set := usr
	if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&set)), uintptr(unsafe.Pointer(&old)), 8); e != 0 || old != 0 {
		fail("SIG_BLOCK: %v, old %#x", e, old)
	}
	if m := mask(); m != usr {
		fail("mask %#x after SIG_BLOCK %#x", m, usr)
	}
	set = bit(syscall.SIGUSR1)
	if e := sigprocmask(sigUnblock, uintptr(unsafe.Pointer(&set)), uintptr(unsafe.Pointer(&old)), 8); e != 0 || old != usr {
		fail("SIG_UNBLOCK: %v, old %#x", e, old)
	}
	if m := mask(); m != bit(syscall.SIGUSR2) {
		fail("mask %#x after SIG_UNBLOCK", m)
	}
	set = ^uint64(0)
	if e := sigprocmask(sigSetmask, uintptr(unsafe.Pointer(&set)), 0, 8); e != 0 {
		fail("SIG_SETMASK ~0: %v", e)
	}
	if m, want := mask(), ^uint64(0)&^(bit(syscall.SIGKILL)|bit(syscall.SIGSTOP)); m != want {
		fail("mask %#x after SIG_SETMASK ~0, want %#x", m, want)
	}
	setMask(0)
	set = bit(syscall.SIGKILL) | bit(syscall.SIGSTOP)
	if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&set)), 0, 8); e != 0 || mask() != 0 {
		fail("SIG_BLOCK SIGKILL|SIGSTOP: %v, mask %#x", e, mask())
	}
	// Bad arguments.
	if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&set)), 0, 4); e != syscall.EINVAL {
		fail("sigsetsize 4: %v, want EINVAL", e)
	}
	if e := sigprocmask(3, uintptr(unsafe.Pointer(&set)), 0, 8); e != syscall.EINVAL {
		fail("how 3: %v, want EINVAL", e)
	}
	if m := mask(); m != 0 {
		fail("mask %#x after bad calls", m)
	}
	// Linux takes a bad how without a set.
	if e := sigprocmask(3, 0, uintptr(unsafe.Pointer(&old)), 8); e != 0 || old != 0 {
		fail("how 3 without a set: %v, old %#x", e, old)
	}
}

// pending checks that unblocking a pending signal delivers it before the
// system call returns, and that keeping it blocked keeps it pending.
func pending() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, syscall.SIGUSR1)
	defer signal.Stop(ch)
	orig := mask()
	defer setMask(orig)
	set := bit(syscall.SIGUSR1)
	if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&set)), 0, 8); e != 0 {
		fail("SIG_BLOCK: %v", e)
	}
	pid, tid := raw0(sysGetpid), raw0(sysGettid)
	for _, how := range []string{"unblock", "setmask", "setmask other"} {
		if _, _, e := syscall.RawSyscall(syscall.SYS_TGKILL, pid, tid, uintptr(syscall.SIGUSR1)); e != 0 {
			fail("tgkill: %v", e)
		}
		if p := sigpending(); p&set == 0 {
			fail("%s: SIGUSR1 not pending while blocked (%#x)", how, p)
		}
		// Changes that keep it blocked keep it pending.
		other := bit(syscall.SIGUSR2)
		if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&other)), 0, 8); e != 0 {
			fail("SIG_BLOCK: %v", e)
		}
		if e := sigprocmask(sigUnblock, uintptr(unsafe.Pointer(&other)), 0, 8); e != 0 {
			fail("SIG_UNBLOCK: %v", e)
		}
		if p := sigpending(); p&set == 0 {
			fail("%s: SIGUSR1 not pending after other changes (%#x)", how, p)
		}
		select {
		case <-ch:
			fail("%s: SIGUSR1 delivered while blocked", how)
		default:
		}
		m := mask()
		switch how {
		case "unblock":
			sigprocmask(sigUnblock, uintptr(unsafe.Pointer(&set)), 0, 8)
		case "setmask":
			m &^= set
			sigprocmask(sigSetmask, uintptr(unsafe.Pointer(&m)), 0, 8)
		case "setmask other":
			m = bit(syscall.SIGUSR2)
			sigprocmask(sigSetmask, uintptr(unsafe.Pointer(&m)), 0, 8)
		}
		// Delivered on the way out of the system call: no longer pending
		// at the next one.
		if p := sigpending(); p&set != 0 {
			fail("%s: SIGUSR1 still pending after it was unblocked (%#x)", how, p)
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			fail("%s: SIGUSR1 not delivered", how)
		}
		if e := sigprocmask(sigSetmask, uintptr(unsafe.Pointer(&set)), 0, 8); e != 0 {
			fail("SIG_SETMASK: %v", e)
		}
	}
}

func sigpending() uint64 {
	var p uint64
	if _, _, e := syscall.RawSyscall(syscall.SYS_RT_SIGPENDING, uintptr(unsafe.Pointer(&p)), 8, 0); e != 0 {
		fail("rt_sigpending: %v", e)
	}
	return p
}

// pointers checks bad pointers (EFAULT) and good ones to pages that are not
// mapped yet, or not writable.
func pointers() {
	orig := mask()
	defer setMask(orig)
	setMask(0)
	for _, p := range []uintptr{0x10, 0xFFFF_0000_0000_0000, 0xFFFF_FFFF_FFFF_0000, 1 << 47, 0x0000_FFFF_FFFF_FFF8} {
		if e := sigprocmask(sigBlock, p, 0, 8); e != syscall.EFAULT {
			fail("set %#x: %v, want EFAULT", p, e)
		}
		if m := mask(); m != 0 {
			fail("mask %#x after set %#x", m, p)
		}
		if e := sigprocmask(sigBlock, 0, p, 8); e != syscall.EFAULT {
			fail("oldset %#x: %v, want EFAULT", p, e)
		}
	}
	ro, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		fail("mmap: %v", err)
	}
	_ = ro[0]
	if e := sigprocmask(sigBlock, 0, uintptr(unsafe.Pointer(&ro[0])), 8); e != syscall.EFAULT {
		fail("read-only oldset: %v, want EFAULT", e)
	}
	// The set may be read-only.
	if e := sigprocmask(sigBlock, uintptr(unsafe.Pointer(&ro[8])), 0, 8); e != 0 {
		fail("read-only set: %v", e)
	}
	syscall.Munmap(ro)

	// Pages not touched yet: fresh anonymous memory, the second of two
	// for one that crosses.
	for i := range 4 {
		mem, err := syscall.Mmap(-1, 0, 4<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if err != nil {
			fail("mmap: %v", err)
		}
		set := uintptr(unsafe.Pointer(&mem[1<<20]))
		old := uintptr(unsafe.Pointer(&mem[3<<20]))
		if i == 1 {
			old = uintptr(unsafe.Pointer(&mem[(2<<20)-4])) // crosses into an untouched page
		}
		if i == 2 {
			*(*uint64)(unsafe.Pointer(&mem[1<<20])) = bit(syscall.SIGUSR2)
		}
		if e := sigprocmask(sigSetmask, set, old, 8); e != 0 {
			fail("untouched pages %d: %v", i, e)
		}
		if got := *(*uint64)(unsafe.Pointer(old)); got != 0 {
			fail("untouched pages %d: old %#x", i, got)
		}
		want := uint64(0)
		if i == 2 {
			want = bit(syscall.SIGUSR2)
		}
		if m := mask(); m != want {
			fail("untouched pages %d: mask %#x, want %#x", i, m, want)
		}
		setMask(0)
		syscall.Munmap(mem)
	}
}

func lookPath(name string) string {
	if strings.Contains(name, "/") {
		return name
	}
	for _, d := range []string{"/usr/local/bin", "/usr/bin", "/bin", "/sbin", "/usr/sbin"} {
		if _, err := os.Stat(d + "/" + name); err == nil {
			return d + "/" + name
		}
	}
	return name
}

// exec is exec.Command without importing os/exec's LookPath and friends.
func exec(path string, args ...string) *execCmd {
	return &execCmd{path: path, args: append([]string{path}, args...)}
}

type execCmd struct {
	path        string
	args        []string
	SysProcAttr *syscall.SysProcAttr
}

func (c *execCmd) CombinedOutput() ([]byte, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p, err := os.StartProcess(c.path, c.args, &os.ProcAttr{Files: []*os.File{nil, w, w}, Sys: c.SysProcAttr})
	w.Close()
	if err != nil {
		r.Close()
		return nil, err
	}
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			break
		}
	}
	r.Close()
	st, err := p.Wait()
	if err == nil && !st.Success() {
		err = fmt.Errorf("%v", st)
	}
	return out, err
}

// bench prints the cost of each call, in ns.
func bench() {
	runtime.LockOSThread()
	n := 200000
	if len(os.Args) > 2 {
		n = int(num(os.Args[2]))
	}
	set := bit(syscall.SIGUSR1)
	var old uint64
	ps, po := uintptr(unsafe.Pointer(&set)), uintptr(unsafe.Pointer(&old))
	for _, c := range []struct {
		name string
		f    func()
	}{
		{"getpid", func() { raw0(sysGetpid) }},
		{"gettid", func() { raw0(sysGettid) }},
		{"getuid", func() { raw0(sysGetuid) }},
		{"rt_sigprocmask", func() {
			sigprocmask(sigBlock, ps, po, 8)
			sigprocmask(sigSetmask, po, 0, 8)
		}},
		{"getppid", func() { raw0(syscall.SYS_GETPPID) }},
	} {
		start := time.Now()
		for range n {
			c.f()
		}
		calls := n
		if c.name == "rt_sigprocmask" {
			calls *= 2
		}
		fmt.Printf("%s %.0f ns\n", c.name, float64(time.Since(start).Nanoseconds())/float64(calls))
	}
}
