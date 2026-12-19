// Command pdeathsig checks PR_SET_PDEATHSIG and PR_SET_CHILD_SUBREAPER. A
// child that asked for a parent-death signal gets it when the thread that
// created it ends, though its process lives on. Orphans go to the nearest
// subreaper, which can wait for them, zombies included, and their
// parent-death signal comes as their parent exits. A change of the
// effective user ID clears the parent-death signal of every thread. It
// prints "ok" or what went wrong.
package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"
)

const (
	prSetPdeathsig      = 1
	prGetPdeathsig      = 2
	prSetChildSubreaper = 36
	prGetChildSubreaper = 37
)

func init() { runtime.LockOSThread() } // main stays on the first thread

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "subreaper":
			subreaper()
		case "middle":
			middle()
		case "orphan":
			orphan()
		case "exit7":
			os.Exit(7)
		case "creds":
			creds()
		}
		return
	}
	threadDeath()
	cmd := exec.Command("/proc/self/exe", "subreaper")
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "ok\n" {
		fail("subreaper: %v: %s", err, out)
	}
	if out, err := exec.Command("/proc/self/exe", "creds").CombinedOutput(); err != nil || string(out) != "ok\n" {
		fail("creds: %v: %s", err, out)
	}
	fmt.Println("ok")
}

func pdeathsig() int {
	var got [4]byte
	syscall.RawSyscall6(syscall.SYS_PRCTL, prGetPdeathsig, uintptr(unsafe.Pointer(&got)), 0, 0, 0, 0)
	return int(got[0])
}

// creds sets a parent-death signal on two threads and changes the
// effective user ID on one of them only, with a raw system call.
func creds() {
	setresuid := func(r, e, s int) {
		if _, _, e := syscall.RawSyscall(syscall.SYS_SETRESUID, uintptr(r), uintptr(e), uintptr(s)); e != 0 {
			fail("setresuid: %v", e)
		}
	}
	syscall.RawSyscall6(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGUSR2), 0, 0, 0, 0)
	ready, check, done := make(chan bool), make(chan bool), make(chan int)
	go func() {
		runtime.LockOSThread()
		syscall.RawSyscall6(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGUSR2), 0, 0, 0, 0)
		ready <- true
		for range check {
			done <- pdeathsig()
		}
	}()
	<-ready
	setresuid(-1, -1, -1) // no change
	check <- true
	if a, b := pdeathsig(), <-done; a != int(syscall.SIGUSR2) || b != int(syscall.SIGUSR2) {
		fail("after no change: %d %d", a, b)
	}
	setresuid(-1, 1000, -1)
	check <- true
	if a, b := pdeathsig(), <-done; a != 0 || b != 0 {
		fail("after a new effective user ID: %d %d", a, b)
	}
	fmt.Println("ok")
}

// threadDeath forks a child from a thread that then ends.
func threadDeath() {
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		fail("pipe: %v", err)
	}
	pidc := make(chan int)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with the goroutine
		set := uint64(1) << (syscall.SIGUSR1 - 1)
		ts := syscall.NsecToTimespec(int64(5 * time.Second))
		var got [4]byte
		one := [1]byte{1}
		pid, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, uintptr(syscall.SIGCHLD), 0, 0, 0, 0, 0)
		if e != 0 {
			fail("clone: %v", e)
		}
		if pid == 0 {
			// The child: only raw system calls.
			syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK, 0 /* SIG_BLOCK */, uintptr(unsafe.Pointer(&set)), 0, 8, 0, 0)
			syscall.RawSyscall6(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGUSR1), 0, 0, 0, 0)
			syscall.RawSyscall6(syscall.SYS_PRCTL, prGetPdeathsig, uintptr(unsafe.Pointer(&got)), 0, 0, 0, 0)
			if got[0] != byte(syscall.SIGUSR1) {
				syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 2, 0, 0)
			}
			syscall.RawSyscall(syscall.SYS_WRITE, uintptr(p[1]), uintptr(unsafe.Pointer(&one[0])), 1)
			sig, _, _ := syscall.RawSyscall6(syscall.SYS_RT_SIGTIMEDWAIT, uintptr(unsafe.Pointer(&set)), 0, uintptr(unsafe.Pointer(&ts)), 8, 0, 0)
			if sig != uintptr(syscall.SIGUSR1) {
				syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 1, 0, 0)
			}
			ppid, _, _ := syscall.RawSyscall(syscall.SYS_GETPPID, 0, 0, 0)
			syscall.RawSyscall(syscall.SYS_EXIT_GROUP, 40+ppid, 0, 0)
		}
		var b [1]byte
		syscall.Read(p[0], b[:]) // the child asked for the signal
		pidc <- int(pid)
	}()
	pid := <-pidc
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, 0, nil); err != nil {
		fail("wait4: %v", err)
	}
	// Its parent is still this process (pid 1).
	if !ws.Exited() || ws.ExitStatus() != 41 {
		fail("the child of a thread that ended: %v (%d)", ws, ws.ExitStatus())
	}
}

// subreaper runs as a child of init: its grandchildren end up as its own.
func subreaper() {
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0, 0, 0, 0); e != 0 {
		fail("PR_SET_CHILD_SUBREAPER: %v", e)
	}
	var v int32
	syscall.RawSyscall6(syscall.SYS_PRCTL, prGetChildSubreaper, uintptr(unsafe.Pointer(&v)), 0, 0, 0, 0)
	if v != 1 {
		fail("PR_GET_CHILD_SUBREAPER: %d", v)
	}
	chld := make(chan os.Signal, 8)
	signal.Notify(chld, syscall.SIGCHLD)
	os.Setenv("SUBREAPER", strconv.Itoa(os.Getpid()))
	mid := exec.Command("/proc/self/exe", "middle")
	mid.Stdout, mid.Stderr = os.Stdout, os.Stderr
	if err := mid.Start(); err != nil {
		fail("start: %v", err)
	}
	codes := map[int]int{}
	deadline := time.Now().Add(10 * time.Second)
	for len(codes) < 3 && time.Now().Before(deadline) {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, 0, nil)
		if err != nil {
			fail("wait4 after %v: %v", codes, err)
		}
		codes[pid] = ws.ExitStatus()
	}
	if _, err := syscall.Wait4(-1, nil, syscall.WNOHANG, nil); err != syscall.ECHILD {
		fail("more children: %v", err)
	}
	// The middle one, the orphan that asked for SIGUSR2 and saw this process
	// become its parent, and the zombie that had exited with 7.
	n7, n0 := 0, 0
	for _, c := range codes {
		switch c {
		case 0:
			n0++
		case 7:
			n7++
		}
	}
	if n0 != 2 || n7 != 1 || codes[mid.Process.Pid] != 0 {
		fail("exit codes %v (middle %d)", codes, mid.Process.Pid)
	}
	select {
	case <-chld:
	case <-time.After(time.Second):
		fail("no SIGCHLD")
	}
	fmt.Println("ok")
}

// middle starts an orphan and a zombie and exits without waiting.
func middle() {
	z := exec.Command("/proc/self/exe", "exit7")
	if err := z.Start(); err != nil {
		fail("start: %v", err)
	}
	o := exec.Command("/proc/self/exe", "orphan")
	o.Stderr = os.Stderr
	r, err := o.StdoutPipe()
	if err != nil {
		fail("pipe: %v", err)
	}
	if err := o.Start(); err != nil {
		fail("start: %v", err)
	}
	if line, _ := bufio.NewReader(r).ReadString('\n'); line != "ready\n" {
		fail("orphan: %q", line)
	}
	time.Sleep(100 * time.Millisecond) // the zombie has exited by now
	os.Exit(0)
}

func orphan() {
	usr2 := make(chan os.Signal, 1)
	signal.Notify(usr2, syscall.SIGUSR2)
	if _, _, e := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetPdeathsig, uintptr(syscall.SIGUSR2), 0, 0, 0, 0); e != 0 {
		fail("PR_SET_PDEATHSIG: %v", e)
	}
	fmt.Println("ready")
	select {
	case <-usr2:
	case <-time.After(5 * time.Second):
		fail("no parent-death signal")
	}
	if ppid, want := os.Getppid(), os.Getenv("SUBREAPER"); strconv.Itoa(ppid) != want {
		fail("orphan's parent %d, want %s", ppid, want)
	}
	os.Exit(0)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
