package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	checks["flock"] = checkFlock
	checks["fcntl"] = checkFcntl
	checks["fallocate"] = checkFallocate
	helpers["flock"] = func(a []string) {
		f, err := os.Open(a[0])
		must(err)
		must(unix.Flock(int(f.Fd()), unix.LOCK_EX))
		fmt.Println("locked")
		pause()
		f.Close()
		fmt.Println("closed")
		pause()
	}
	helpers["range"] = func(a []string) {
		f, err := os.OpenFile(a[0], os.O_RDWR, 0)
		must(err)
		must(setlk(f, unix.F_SETLKW, unix.F_WRLCK, 10, 10))
		fmt.Println("locked")
		pause()
		// Closing any descriptor of the file gives up the locks.
		g, err := os.Open(a[0])
		must(err)
		g.Close()
		fmt.Println("closed")
		pause()
	}
	// deadlock locks the bytes 1 and 0, in that order.
	helpers["deadlock"] = func(a []string) {
		f, err := os.OpenFile(a[0], os.O_RDWR, 0)
		must(err)
		must(setlk(f, unix.F_SETLKW, unix.F_WRLCK, 1, 1))
		fmt.Println("locked")
		pause()
		fmt.Println(setlk(f, unix.F_SETLKW, unix.F_WRLCK, 0, 1))
	}
}

func setlk(f *os.File, cmd int, typ int16, start, n int64) error {
	return unix.FcntlFlock(f.Fd(), cmd, &unix.Flock_t{Type: typ, Start: start, Len: n})
}

func checkFlock() {
	const p = "/lock"
	must(os.WriteFile(p, nil, 0o644))
	f, _ := os.Open(p)
	g, _ := os.Open(p)
	fd, gd := int(f.Fd()), int(g.Fd())
	must(unix.Flock(fd, unix.LOCK_SH))
	check(unix.Flock(gd, unix.LOCK_SH|unix.LOCK_NB) == nil, "two shared locks")
	check(unix.Flock(gd, unix.LOCK_EX|unix.LOCK_NB) == unix.EWOULDBLOCK, "upgrade of a shared lock")
	// The failed conversion gave up g's lock.
	check(unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) == nil, "upgrade of the only lock")
	dup, _ := unix.Dup(fd)
	f.Close()
	check(unix.Flock(gd, unix.LOCK_SH|unix.LOCK_NB) == unix.EWOULDBLOCK, "the duplicate keeps the lock")
	b, _ := os.ReadFile("/proc/locks")
	check(strings.Contains(string(b), "FLOCK  ADVISORY  WRITE"), "/proc/locks: %q", b)
	unix.Close(dup)
	check(unix.Flock(gd, unix.LOCK_SH|unix.LOCK_NB) == nil, "lock after the last close")
	check(unix.Flock(gd, 0) == unix.EINVAL, "no operation")
	unix.Flock(gd, unix.LOCK_UN)

	h := start("flock", p)
	check(h.line() == "locked", "helper")
	check(unix.Flock(gd, unix.LOCK_EX|unix.LOCK_NB) == unix.EWOULDBLOCK, "lock of another process")
	got := make(chan error)
	go func() { got <- unix.Flock(gd, unix.LOCK_EX) }()
	select {
	case <-got:
		check(false, "flock did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	h.next()
	check(<-got == nil, "flock after waiting")
	h.end()

	// The lock goes with a killed process.
	unix.Flock(gd, unix.LOCK_UN)
	h = start("flock", p)
	h.line()
	h.Process.Kill()
	check(unix.Flock(gd, unix.LOCK_EX) == nil, "flock after a kill")
	h.end()
}

func checkFcntl() {
	const p = "/lock"
	must(os.WriteFile(p, make([]byte, 100), 0o644))
	f, _ := os.OpenFile(p, os.O_RDWR, 0)
	ro, _ := os.Open(p)
	check(setlk(ro, unix.F_SETLK, unix.F_WRLCK, 0, 0) == unix.EBADF, "write lock on a read-only file")

	h := start("range", p)
	check(h.line() == "locked", "helper")
	check(setlk(f, unix.F_SETLK, unix.F_WRLCK, 15, 1) == unix.EAGAIN, "inside the range")
	check(setlk(f, unix.F_SETLK, unix.F_RDLCK, 0, 11) == unix.EAGAIN, "overlap at the start")
	check(setlk(f, unix.F_SETLK, unix.F_WRLCK, 0, 10) == nil, "before the range")
	check(setlk(f, unix.F_SETLK, unix.F_WRLCK, 20, 0) == nil, "after the range")
	q := unix.Flock_t{Type: unix.F_WRLCK, Start: 0, Len: 0}
	must(unix.FcntlFlock(f.Fd(), unix.F_GETLK, &q))
	check(q.Type == unix.F_WRLCK && q.Start == 10 && q.Len == 10 && int(q.Pid) == h.Process.Pid, "F_GETLK: %+v", q)
	got := make(chan error)
	go func() { got <- setlk(f, unix.F_SETLKW, unix.F_WRLCK, 12, 1) }()
	select {
	case <-got:
		check(false, "F_SETLKW did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	h.next()
	check(<-got == nil, "F_SETLKW after waiting")
	h.end()

	// Open file description locks, also within a process.
	g, _ := os.OpenFile(p, os.O_RDWR, 0)
	setlk(f, unix.F_SETLK, unix.F_UNLCK, 0, 0)
	must(setlk(f, unix.F_OFD_SETLK, unix.F_WRLCK, 0, 50))
	check(setlk(g, unix.F_OFD_SETLK, unix.F_WRLCK, 49, 1) == unix.EAGAIN, "OFD lock")
	// Unlocking the middle leaves two.
	must(setlk(f, unix.F_OFD_SETLK, unix.F_UNLCK, 20, 10))
	check(setlk(g, unix.F_OFD_SETLK, unix.F_WRLCK, 20, 10) == nil, "the hole")
	check(setlk(g, unix.F_OFD_SETLK, unix.F_WRLCK, 19, 1) == unix.EAGAIN, "left of the hole")
	check(setlk(g, unix.F_OFD_SETLK, unix.F_WRLCK, 30, 1) == unix.EAGAIN, "right of the hole")
	f.Close()
	check(setlk(g, unix.F_OFD_SETLK, unix.F_WRLCK, 0, 0) == nil, "after the close")
	g.Close()

	f, _ = os.OpenFile(p, os.O_RDWR, 0)
	must(setlk(f, unix.F_SETLK, unix.F_WRLCK, 0, 1))
	h = start("deadlock", p)
	check(h.line() == "locked", "helper")
	h.next()
	time.Sleep(50 * time.Millisecond)
	check(setlk(f, unix.F_SETLKW, unix.F_WRLCK, 1, 1) == unix.EDEADLK, "deadlock")
	setlk(f, unix.F_SETLK, unix.F_UNLCK, 0, 0)
	check(h.line() == "<nil>", "the other after the deadlock")
	h.end()
}

func checkFallocate() {
	for _, p := range []string{"/f", "/dev/shm/f"} {
		f, err := os.Create(p)
		must(err)
		fd := int(f.Fd())
		data := strings.Repeat("x", 3<<20)
		f.WriteString(data)
		m, err := unix.Mmap(fd, 0, 1<<20, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		must(err)
		m[0], m[70000] = 'm', 'm'
		size := func() int64 { st, _ := f.Stat(); return st.Size() }
		must(unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 65536, 2<<20))
		b, _ := os.ReadFile(p)
		want := "m" + data[1:65536] + strings.Repeat("\x00", 2<<20) + data[65536+2<<20:]
		check(string(b) == want, "%s: contents after punching a hole", p)
		check(m[70000] == 0 && m[1] == 'x', "%s: the mapping after punching a hole", p)
		must(unix.Fallocate(fd, unix.FALLOC_FL_ZERO_RANGE, 3<<20-10, 20))
		check(size() == 3<<20+10, "%s: size %d after zeroing past the end", p, size())
		f.Seek(-21, io.SeekEnd)
		tail := make([]byte, 22)
		n, _ := f.Read(tail)
		check(n == 21 && string(tail[:n]) == "x"+strings.Repeat("\x00", 20), "%s: tail %q", p, tail[:n])
		must(unix.Fallocate(fd, unix.FALLOC_FL_KEEP_SIZE, 0, 8<<20))
		check(size() == 3<<20+10, "%s: size with KEEP_SIZE", p)
		must(unix.Fallocate(fd, 0, 0, 4<<20))
		check(size() == 4<<20, "%s: size after allocating", p)
		check(unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE, 0, 1) == syscall.EOPNOTSUPP, "%s: PUNCH_HOLE alone", p)
		check(unix.Fallocate(fd, 0, 0, 0) == unix.EINVAL, "%s: no length", p)
		ro, _ := os.Open(p)
		check(unix.Fallocate(int(ro.Fd()), 0, 0, 1) == unix.EBADF, "%s: read-only", p)
	}
}
