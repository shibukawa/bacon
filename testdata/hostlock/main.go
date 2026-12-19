// Command hostlock checks file locks of a bind mount against other
// containers and host programs. The test runs it as several containers and
// talks to them through files in /mnt: a role waits for a file to appear
// before it goes on, and makes one when it is done with a step. It prints
// "ok" or what went wrong.
//
//	hostlock hold   holds a flock lock of /mnt/g and a write lock of /mnt/f;
//	                gives up the write lock on /mnt/release1 and the flock
//	                lock on /mnt/release2
//	hostlock try    finds /mnt/f and /mnt/g locked by another process, then
//	                waits for both locks (/mnt/got1, /mnt/got2 once it has
//	                each); "try host" for a host program as the holder
//
// Both say they are at a step by making /mnt/<role>-<step>.
package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

const (
	fOFDGetlk = 36
	fOFDSetlk = 37
)

func main() {
	switch os.Args[1] {
	case "hold":
		hold()
	case "try":
		try()
	default:
		fail("role %q", os.Args[1])
	}
	fmt.Println("ok")
}

func open(name string) *os.File {
	f, err := os.OpenFile("/mnt/"+name, os.O_RDWR, 0)
	if err != nil {
		fail("open: %v", err)
	}
	return f
}

func lk(fd uintptr, cmd int, typ int16, start, n int64) error {
	l := syscall.Flock_t{Type: typ, Whence: 0, Start: start, Len: n}
	return syscall.FcntlFlock(fd, cmd, &l)
}

func mark(name string) {
	if err := os.WriteFile("/mnt/"+name, nil, 0o644); err != nil {
		fail("mark %s: %v", name, err)
	}
}

func await(name string) {
	for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat("/mnt/" + name); err == nil {
			return
		}
	}
	fail("no %s", name)
}

func hold() {
	f, g := open("f"), open("g")
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 0); err != nil {
		fail("F_SETLK: %v", err)
	}
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fail("flock: %v", err)
	}
	// bacon opens and closes host descriptors of the files meanwhile; the
	// host locks stay (classic POSIX locks would go with any close). Closing
	// another descriptor of f would drop the guest's POSIX lock, as on Linux;
	// for g, whose lock is a flock lock, it does not.
	o := open("g")
	var b [1]byte
	o.Read(b[:])
	o.Close()
	if _, err := f.WriteAt([]byte("x"), 0); err != nil {
		fail("write: %v", err)
	}
	mark("held")
	await("release1")
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 0, 0); err != nil {
		fail("unlock: %v", err)
	}
	await("release2")
	g.Close() // drops the flock lock
	f.Close()
}

func try() {
	await("held")
	f, g := open("f"), open("g")
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 10, 5); !errors.Is(err, syscall.EAGAIN) {
		fail("F_SETLK write: %v, want EAGAIN", err)
	}
	if err := lk(f.Fd(), syscall.F_SETLK, syscall.F_RDLCK, 0, 0); !errors.Is(err, syscall.EAGAIN) {
		fail("F_SETLK read: %v, want EAGAIN", err)
	}
	if err := lk(f.Fd(), fOFDSetlk, syscall.F_RDLCK, 0, 1); !errors.Is(err, syscall.EAGAIN) {
		fail("F_OFD_SETLK: %v, want EAGAIN", err)
	}
	l := syscall.Flock_t{Type: syscall.F_RDLCK, Start: 100, Len: 10}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &l); err != nil || l.Type != syscall.F_WRLCK || l.Pid != 0 {
		fail("F_GETLK: %v %+v, want a write lock of pid 0", err, l)
	}
	l = syscall.Flock_t{Type: syscall.F_WRLCK, Start: 100, Len: 10}
	if err := syscall.FcntlFlock(f.Fd(), fOFDGetlk, &l); err != nil || l.Type != syscall.F_WRLCK {
		fail("F_OFD_GETLK: %v %+v, want a write lock", err, l)
	}
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
		fail("flock: %v, want EWOULDBLOCK", err)
	}
	// The flock lock of g and the record lock of f are separate: a record
	// lock of g and a flock lock of f can be had. Not against a host program
	// on macOS ("try host"), where they are one kind.
	if len(os.Args) > 2 && os.Args[2] == "host" {
		mark("tried")
		waitBoth(f, g)
		return
	}
	if err := lk(g.Fd(), syscall.F_SETLK, syscall.F_WRLCK, 0, 0); err != nil {
		fail("F_SETLK of g: %v", err)
	}
	lk(g.Fd(), syscall.F_SETLK, syscall.F_UNLCK, 0, 0)
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		fail("flock of f: %v", err)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	mark("tried")
	waitBoth(f, g)
}

func waitBoth(f, g *os.File) {
	if err := lk(f.Fd(), syscall.F_SETLKW, syscall.F_WRLCK, 0, 0); err != nil {
		fail("F_SETLKW: %v", err)
	}
	mark("got1")
	if err := syscall.Flock(int(g.Fd()), syscall.LOCK_EX); err != nil {
		fail("flock wait: %v", err)
	}
	mark("got2")
}

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}
