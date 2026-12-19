// Command flock checks file locks between processes: flock(2), POSIX record
// locks and OFD locks (fcntl F_SETLK and friends), across fork and exec of
// itself. It prints "ok" or what went wrong.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

const (
	fOFDGetlk  = 36
	fOFDSetlk  = 37
	fOFDSetlkw = 38
)

const path = "/tmp/lockfile"

func main() {
	if len(os.Args) > 1 {
		child(os.Args[1], os.Args[2:])
		return
	}
	if err := os.WriteFile(path, make([]byte, 100), 0o644); err != nil {
		fail("write: %v", err)
	}
	testFlock()
	testPosix()
	testOFD()
	testDeadlock()
	testRestart()
	fmt.Println("ok")
}

func open() *os.File {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		fail("open: %v", err)
	}
	return f
}

// run runs a child check and fails if it does.
func run(extra []*os.File, args ...string) {
	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = os.Stdout, os.Stderr, extra
	if err := cmd.Run(); err != nil {
		fail("child %v: %v", args, err)
	}
}

// start starts a child and waits until it prints a line (it is ready).
func start(extra []*os.File, args ...string) *exec.Cmd {
	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Stderr, cmd.ExtraFiles = os.Stderr, extra
	r, err := cmd.StdoutPipe()
	if err != nil {
		fail("pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		fail("start: %v", err)
	}
	var b [1]byte
	if _, err := r.Read(b[:]); err != nil {
		fail("child %v did not get ready: %v", args, err)
	}
	return cmd
}

func lk(fd uintptr, cmd int, typ int16, start, n int64) error {
	l := syscall.Flock_t{Type: typ, Whence: 0, Start: start, Len: n}
	return syscall.FcntlFlock(fd, cmd, &l)
}

func getlk(fd uintptr, cmd int, typ int16, start, n int64) syscall.Flock_t {
	l := syscall.Flock_t{Type: typ, Whence: 0, Start: start, Len: n}
	if err := syscall.FcntlFlock(fd, cmd, &l); err != nil {
		fail("getlk: %v", err)
	}
	return l
}

func testFlock() {
	f := open()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		fail("flock: %v", err)
	}
	// Another open file description cannot have it.
	run(nil, "flock-busy")
	// The same description, inherited, can.
	run([]*os.File{f}, "flock-inherited")
	// Two shared locks go together; an exclusive one waits.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		fail("flock convert: %v", err)
	}
	run(nil, "flock-shared")
	// A waiting child gets the lock when it goes.
	c := start(nil, "flock-wait")
	time.Sleep(100 * time.Millisecond)
	f.Close() // the last reference: the lock goes
	if err := c.Wait(); err != nil {
		fail("flock-wait: %v", err)
	}
	// dup shares the lock, and only the last close drops it.
	f = open()
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	d, _ := syscall.Dup(int(f.Fd()))
	f.Close()
	run(nil, "flock-busy")
	syscall.Close(d)
	run(nil, "flock-free")
}

func testPosix() {
	f := open()
	defer f.Close()
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 10); err != nil {
		fail("setlk: %v", err)
	}
	me := strconv.Itoa(os.Getpid())
	run(nil, "posix-check", "5", "1", "w", "0", "10", me)
	run(nil, "posix-check", "10", "10", "-", "", "", "")
	// Not passed on by fork: the inherited descriptor is not the owner.
	run([]*os.File{f}, "posix-inherited", me)
	// Splitting: unlock the middle.
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 3, 4); err != nil {
		fail("unlock: %v", err)
	}
	run(nil, "posix-check", "3", "4", "-", "", "", "")
	run(nil, "posix-check", "0", "100", "w", "0", "3", me)
	run(nil, "posix-check", "5", "100", "w", "7", "3", me)
	// A read lock over part of a write lock, merging with another read lock.
	lk(f.Fd(), syscall.F_SETLK, syscall.F_RDLCK, 3, 4)
	lk(f.Fd(), syscall.F_SETLK, syscall.F_RDLCK, 0, 3)
	run(nil, "posix-check", "0", "100", "r", "0", "7", me)
	run(nil, "posix-read", "0", "7")
	// Our own locks never conflict with us.
	if l := getlk(f.Fd(), syscall.F_GETLK, syscall.F_WRLCK, 0, 0); l.Type != syscall.F_UNLCK {
		fail("own lock conflicts: %+v", l)
	}
	// Len 0 reaches beyond the end.
	lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 1000, 0)
	run(nil, "posix-check", "1099511627776", "1", "w", "1000", "0", me)
	// Closing any descriptor of the file drops all of the process's locks.
	g := open()
	g.Close()
	run(nil, "posix-check", "0", "0", "-", "", "", "")
	// Bad arguments.
	if err := lk(f.Fd(), syscall.F_SETLK, 7, 0, 1); err != syscall.EINVAL {
		fail("bad type: %v", err)
	}
	ro, _ := os.Open(path)
	if err := lk(ro.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 1); err != syscall.EBADF {
		fail("write lock on read-only file: %v", err)
	}
	ro.Close()
	l := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 10, Len: -20}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &l); err != syscall.EINVAL {
		fail("negative start: %v", err)
	}
	// SEEK_CUR and a negative length: the 5 bytes before the offset.
	f.Seek(50, 0)
	l = syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 1, Start: 0, Len: -5}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &l); err != nil {
		fail("seek_cur: %v", err)
	}
	run(nil, "posix-check", "0", "100", "w", "45", "5", me)
	lk(f.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 0, 0)
}

func testOFD() {
	a, b := open(), open()
	defer a.Close()
	defer b.Close()
	l := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 10, Pid: 1}
	if err := syscall.FcntlFlock(a.Fd(), fOFDSetlk, &l); err != syscall.EINVAL {
		fail("ofd with l_pid: %v", err)
	}
	if err := lk(a.Fd(), fOFDSetlk, syscall.F_WRLCK, 0, 10); err != nil {
		fail("ofd setlk: %v", err)
	}
	// Two open file descriptions of the same process conflict.
	if err := lk(b.Fd(), fOFDSetlk, syscall.F_WRLCK, 5, 1); err != syscall.EAGAIN {
		fail("ofd conflict: %v", err)
	}
	if g := getlk(b.Fd(), fOFDGetlk, syscall.F_RDLCK, 0, 0); g.Type != syscall.F_WRLCK || g.Pid != -1 || g.Start != 0 || g.Len != 10 {
		fail("ofd getlk: %+v", g)
	}
	// POSIX locks see OFD locks, also of the same process.
	if g := getlk(b.Fd(), syscall.F_GETLK, syscall.F_RDLCK, 0, 0); g.Type != syscall.F_WRLCK || g.Pid != -1 {
		fail("posix getlk of ofd lock: %+v", g)
	}
	// Closing another descriptor does not drop an OFD lock.
	c := open()
	c.Close()
	if err := lk(b.Fd(), fOFDSetlk, syscall.F_WRLCK, 5, 1); err != syscall.EAGAIN {
		fail("ofd lock gone after close: %v", err)
	}
	// It is inherited (the same description) and waits work.
	w := start(nil, "ofd-wait")
	time.Sleep(100 * time.Millisecond)
	lk(a.Fd(), fOFDSetlk, syscall.F_UNLCK, 0, 0)
	if err := w.Wait(); err != nil {
		fail("ofd-wait: %v", err)
	}
}

func testDeadlock() {
	f := open()
	defer f.Close()
	lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 1)
	c := start(nil, "deadlock")
	time.Sleep(200 * time.Millisecond) // the child waits for byte 0
	if err := lk(f.Fd(), syscall.F_SETLKW, syscall.F_WRLCK, 1, 1); err != syscall.EDEADLK {
		fail("deadlock: %v", err)
	}
	lk(f.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 0, 0)
	if err := c.Wait(); err != nil {
		fail("deadlock child: %v", err)
	}
}

// testRestart checks that signals do not break a wait (Go's handlers have
// SA_RESTART) and that SIGKILL ends it.
func testRestart() {
	f := open()
	defer f.Close()
	lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 0)
	syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
	c := start(nil, "restart")
	for range 5 {
		time.Sleep(30 * time.Millisecond)
		c.Process.Signal(syscall.SIGUSR1)
	}
	lk(f.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 0, 0)
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if err := c.Wait(); err != nil {
		fail("restart child: %v", err)
	}
	lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 0)
	k := start(nil, "killed")
	time.Sleep(50 * time.Millisecond)
	k.Process.Kill()
	done := make(chan error, 1)
	go func() { done <- k.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		fail("SIGKILL did not end a lock wait")
	}
}

// hold holds a lock of each kind and counts in /tmp/n while a child finds
// them held (TestCheckpointLocks restores it in between).
func hold() {
	if err := os.WriteFile(path, make([]byte, 100), 0o644); err != nil {
		fail("write: %v", err)
	}
	f, g := open(), open()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		fail("flock: %v", err)
	}
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 10); err != nil {
		fail("setlk: %v", err)
	}
	if err := lk(g.Fd(), fOFDSetlk, syscall.F_RDLCK, 20, 10); err != nil {
		fail("ofd setlk: %v", err)
	}
	for i := 1; ; i++ {
		run(nil, "held", strconv.Itoa(os.Getpid()))
		os.WriteFile("/tmp/n", []byte(strconv.Itoa(i)), 0o644)
		fmt.Printf("n=%d\n", i)
		time.Sleep(50 * time.Millisecond)
	}
}

func child(mode string, args []string) {
	switch mode {
	case "hold":
		hold()
	case "held":
		f := open()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			fail("flock lost: %v", err)
		}
		if l := getlk(f.Fd(), syscall.F_GETLK, syscall.F_RDLCK, 0, 1); l.Type != syscall.F_WRLCK || strconv.Itoa(int(l.Pid)) != args[0] || l.Len != 10 {
			fail("posix lock lost: %+v", l)
		}
		if l := getlk(f.Fd(), fOFDGetlk, syscall.F_WRLCK, 25, 1); l.Type != syscall.F_RDLCK || l.Pid != -1 || l.Start != 20 {
			fail("ofd lock lost: %+v", l)
		}
	case "flock-busy":
		f := open()
		for _, op := range []int{syscall.LOCK_EX, syscall.LOCK_SH} {
			if err := syscall.Flock(int(f.Fd()), op|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
				fail("flock %d of a locked file: %v", op, err)
			}
		}
	case "flock-free":
		f := open()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			fail("flock of a free file: %v", err)
		}
	case "flock-inherited":
		f := os.NewFile(3, "inherited")
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			fail("flock of the inherited description: %v", err)
		}
	case "flock-shared":
		f := open()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			fail("shared flock: %v", err)
		}
		g := open()
		if err := syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			fail("exclusive flock over shared ones: %v", err)
		}
	case "flock-wait":
		f := open()
		fmt.Println("ready")
		t := time.Now()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			fail("flock wait: %v", err)
		}
		if time.Since(t) < 50*time.Millisecond {
			fail("flock did not wait")
		}
	case "posix-check": // start len want(w/r/-) wantStart wantLen wantPid
		f := open()
		start, _ := strconv.ParseInt(args[0], 10, 64)
		n, _ := strconv.ParseInt(args[1], 10, 64)
		l := getlk(f.Fd(), syscall.F_GETLK, syscall.F_WRLCK, start, n)
		if args[2] == "-" {
			if l.Type != syscall.F_UNLCK {
				fail("getlk %v: %+v, want none", args, l)
			}
			if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, start, n); err != nil {
				fail("setlk %v: %v", args, err)
			}
			return
		}
		want := int16(syscall.F_WRLCK)
		if args[2] == "r" {
			want = syscall.F_RDLCK
		}
		ws, _ := strconv.ParseInt(args[3], 10, 64)
		wl, _ := strconv.ParseInt(args[4], 10, 64)
		wp, _ := strconv.Atoi(args[5])
		if l.Type != want || l.Start != ws || l.Len != wl || int(l.Pid) != wp || l.Whence != 0 {
			fail("getlk %v: %+v", args, l)
		}
		if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, start, n); err != syscall.EAGAIN {
			fail("setlk %v over a lock: %v", args, err)
		}
	case "posix-read": // a read lock goes over read locks only
		f := open()
		start, _ := strconv.ParseInt(args[0], 10, 64)
		n, _ := strconv.ParseInt(args[1], 10, 64)
		if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_RDLCK, start, n); err != nil {
			fail("read lock over read locks: %v", err)
		}
		if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_RDLCK, start, n+1); err != syscall.EAGAIN {
			fail("read lock over a write lock: %v", err)
		}
	case "posix-inherited":
		f := os.NewFile(3, "inherited")
		l := getlk(f.Fd(), syscall.F_GETLK, syscall.F_RDLCK, 0, 1)
		if l.Type != syscall.F_WRLCK || strconv.Itoa(int(l.Pid)) != args[0] {
			fail("inherited lock: %+v", l)
		}
	case "ofd-wait":
		f := open()
		fmt.Println("ready")
		if err := lk(f.Fd(), fOFDSetlkw, syscall.F_WRLCK, 0, 0); err != nil {
			fail("ofd wait: %v", err)
		}
	case "deadlock":
		f := open()
		lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 1, 1)
		fmt.Println("ready")
		if err := lk(f.Fd(), syscall.F_SETLKW, syscall.F_WRLCK, 0, 1); err != nil {
			fail("deadlock child wait: %v", err)
		}
	case "restart":
		signal.Notify(make(chan os.Signal, 10), syscall.SIGUSR1)
		f := open()
		fmt.Println("ready")
		if err := lk(f.Fd(), syscall.F_SETLKW, syscall.F_WRLCK, 0, 0); err != nil {
			fail("setlkw with signals: %v", err)
		}
		for {
			err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			if !errors.Is(err, syscall.EINTR) {
				if err != nil {
					fail("flock with signals: %v", err)
				}
				break
			}
		}
	case "killed":
		f := open()
		fmt.Println("ready")
		lk(f.Fd(), syscall.F_SETLKW, syscall.F_WRLCK, 0, 0)
		fail("got the lock")
	default:
		fail("unknown mode %s", mode)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
