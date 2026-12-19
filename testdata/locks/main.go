// Command locks checks file locks as Linux has them: POSIX record locks
// between processes, their release when any descriptor of the file closes,
// waiting and deadlock detection, OFD locks and flock. It prints "ok" or
// what went wrong.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	path = "/tmp/locks"

	fOFDGetlk  = 36
	fOFDSetlk  = 37
	fOFDSetlkw = 38
)

func main() {
	if len(os.Args) > 1 {
		child(os.Args[1], os.Args[2:])
		fmt.Println("ok")
		return
	}
	f := open(os.O_RDWR | os.O_CREATE)
	if _, err := f.Write(make([]byte, 4096)); err != nil {
		fail("write: %v", err)
	}
	me := strconv.Itoa(os.Getpid())

	// Another process sees the lock, and F_GETLK says whose it is.
	must(setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 0, 10), "lock 0-9")
	run("conflict", nil, me)

	// The middle of a lock is released; the ends stay.
	must(setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 100, 100), "lock 100-199")
	must(setlk(f, syscall.F_SETLK, syscall.F_UNLCK, 140, 20), "unlock 140-159")
	run("split", nil)

	// A waiting lock goes ahead when the holder closes another descriptor
	// of the file: that releases all its POSIX locks on the file.
	other := open(os.O_RDONLY)
	ready, cmd := start("wait", nil)
	ready()
	time.Sleep(200 * time.Millisecond)
	other.Close()
	finish(cmd)

	// Waiting for each other: the second to wait gets EDEADLK.
	must(setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 300, 1), "lock 300")
	ready, cmd = start("deadlock", nil)
	ready()
	time.Sleep(100 * time.Millisecond)
	if err := setlk(f, syscall.F_SETLKW, syscall.F_WRLCK, 400, 1); err != syscall.EDEADLK {
		fail("waiting for a process that waits for us: %v, want EDEADLK", err)
	}
	must(setlk(f, syscall.F_SETLK, syscall.F_UNLCK, 300, 1), "unlock 300")
	finish(cmd)

	// A read lock needs a readable descriptor.
	w := open(os.O_WRONLY)
	if err := setlk(w, syscall.F_SETLK, syscall.F_RDLCK, 0, 1); err != syscall.EBADF {
		fail("read lock on a write-only descriptor: %v, want EBADF", err)
	}
	w.Close()

	// flock is apart from POSIX locks, and belongs to the open file, which
	// a child that inherits the descriptor shares.
	g := open(os.O_RDONLY)
	must(syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), "flock")
	run("flock", []*os.File{g})
	must(setlk(g, syscall.F_SETLK, syscall.F_RDLCK, 0, 0), "read lock for /proc/locks")
	locks, err := os.ReadFile("/proc/locks")
	if err != nil || !strings.Contains(string(locks), "FLOCK") || !strings.Contains(string(locks), "POSIX") {
		fail("/proc/locks: %q, %v", locks, err)
	}
	g.Close()

	// OFD locks of two open files of one process conflict, and conflict
	// with POSIX locks. They go with the last descriptor of the file.
	a, b := open(os.O_RDWR), open(os.O_RDWR)
	must(setlk(a, fOFDSetlk, syscall.F_WRLCK, 1000, 10), "OFD lock")
	if err := setlk(b, fOFDSetlk, syscall.F_WRLCK, 1005, 1); err != syscall.EAGAIN {
		fail("OFD lock of another open file: %v, want EAGAIN", err)
	}
	if err := setlk(b, syscall.F_SETLK, syscall.F_RDLCK, 1009, 1); err != syscall.EAGAIN {
		fail("POSIX lock over an OFD lock: %v, want EAGAIN", err)
	}
	var lk syscall.Flock_t
	lk.Type, lk.Start, lk.Len = syscall.F_RDLCK, 1000, 1
	if err := syscall.FcntlFlock(b.Fd(), fOFDGetlk, &lk); err != nil || lk.Type != syscall.F_WRLCK || lk.Pid != -1 {
		fail("F_OFD_GETLK: %+v, %v", lk, err)
	}
	a.Close()
	must(setlk(b, fOFDSetlkw, syscall.F_WRLCK, 1005, 1), "OFD lock after the other file closed")
	b.Close()

	fmt.Println("ok")
}

func child(role string, args []string) {
	switch role {
	case "conflict":
		f := open(os.O_RDWR)
		if err := setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 5, 1); err != syscall.EAGAIN {
			fail("lock inside another's: %v, want EAGAIN", err)
		}
		if err := setlk(f, syscall.F_SETLK, syscall.F_RDLCK, 0, 1); err != syscall.EAGAIN {
			fail("read lock inside another's write lock: %v, want EAGAIN", err)
		}
		must(setlk(f, syscall.F_SETLK, syscall.F_RDLCK, 10, 10), "lock next to another's")
		lk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 0}
		if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk); err != nil {
			fail("F_GETLK: %v", err)
		}
		if lk.Type != syscall.F_WRLCK || lk.Start != 0 || lk.Len != 10 || strconv.Itoa(int(lk.Pid)) != args[0] {
			fail("F_GETLK: %+v, want the write lock 0-9 of %s", lk, args[0])
		}
	case "split":
		f := open(os.O_RDWR)
		must(setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 145, 10), "lock in the released middle")
		for _, at := range []int64{120, 170} {
			if err := setlk(f, syscall.F_SETLK, syscall.F_WRLCK, at, 1); err != syscall.EAGAIN {
				fail("lock at %d, in what is left: %v, want EAGAIN", at, err)
			}
		}
	case "wait":
		f := open(os.O_RDWR)
		signalReady()
		start := time.Now()
		must(setlk(f, syscall.F_SETLKW, syscall.F_WRLCK, 0, 1), "wait for the lock")
		if d := time.Since(start); d < 150*time.Millisecond {
			fail("got the lock after %v, while the other process held it", d)
		}
	case "deadlock":
		f := open(os.O_RDWR)
		must(setlk(f, syscall.F_SETLK, syscall.F_WRLCK, 400, 1), "lock 400")
		signalReady()
		must(setlk(f, syscall.F_SETLKW, syscall.F_WRLCK, 300, 1), "wait for 300")
	case "flock":
		f := open(os.O_RDONLY)
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			fail("flock of a file another holds: %v, want EWOULDBLOCK", err)
		}
		must(setlk(f, syscall.F_SETLK, syscall.F_RDLCK, 0, 0), "POSIX lock beside flock")
		inherited := os.NewFile(3, "inherited")
		must(syscall.Flock(int(inherited.Fd()), syscall.LOCK_EX|syscall.LOCK_NB), "flock of the inherited file")
	default:
		fail("role %q", role)
	}
}

func open(flag int) *os.File {
	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		fail("open: %v", err)
	}
	return f
}

func setlk(f *os.File, cmd int, typ int16, start, n int64) error {
	lk := syscall.Flock_t{Type: typ, Whence: 0, Start: start, Len: n}
	err := syscall.FcntlFlock(f.Fd(), cmd, &lk)
	var e syscall.Errno
	if errors.As(err, &e) {
		return e
	}
	return err
}

func must(err error, what string) {
	if err != nil {
		fail("%s: %v", what, err)
	}
}

// start runs a child with role; ready waits until it says it is ready.
func start(role string, files []*os.File, args ...string) (ready func(), cmd *exec.Cmd) {
	r, w, err := os.Pipe()
	if err != nil {
		fail("pipe: %v", err)
	}
	cmd = exec.Command("/proc/self/exe", append([]string{role}, args...)...)
	cmd.ExtraFiles = append(append([]*os.File{}, files...), w)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		fail("%v", err)
	}
	if err := cmd.Start(); err != nil {
		fail("start %s: %v", role, err)
	}
	w.Close()
	go func() {
		s := bufio.NewScanner(out)
		for s.Scan() {
			if s.Text() != "ok" {
				fmt.Println(s.Text())
			}
		}
	}()
	return func() {
		b := make([]byte, 1)
		if _, err := r.Read(b); err != nil {
			fail("%s did not get ready: %v", role, err)
		}
	}, cmd
}

func run(role string, files []*os.File, args ...string) {
	_, cmd := start(role, files, args...)
	finish(cmd)
}

func finish(cmd *exec.Cmd) {
	if err := cmd.Wait(); err != nil {
		fail("%s: %v", cmd.Args[1], err)
	}
}

// signalReady writes to the pipe that start gave, the last extra file.
func signalReady() {
	for fd := 3; fd < 10; fd++ {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil && st.Mode&syscall.S_IFMT == syscall.S_IFIFO {
			syscall.Write(fd, []byte{1})
			return
		}
	}
	fail("no pipe to say that it is ready")
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}
