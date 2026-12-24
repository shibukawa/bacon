// Command splice checks splice(2), tee(2) and vmsplice(2): between pipes,
// files and sockets, with offsets, SPLICE_F_NONBLOCK and the errors of
// Linux. It prints "ok" or what went wrong.
package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const (
	fNonblock = 2
	fMore     = 4
)

func main() {
	if want := os.Getenv("SPLICE_STDIN"); want != "" {
		spliceStdin(want)
		return
	}
	file := "/tmp/splice"
	if err := os.WriteFile(file, []byte("0123456789"), 0o644); err != nil {
		fail("write: %v", err)
	}
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		fail("open: %v", err)
	}
	fd := int(f.Fd())
	r, w := pipe()

	// A file into a pipe at an offset: the file offset stays.
	off := int64(2)
	if n, err := syscall.Splice(fd, &off, w, nil, 5, 0); n != 5 || err != nil || off != 7 {
		fail("file to pipe at an offset: %d, %v, off %d", n, err, off)
	}
	expect(r, "23456")
	// Without an offset it moves the file offset.
	if n, err := syscall.Splice(fd, nil, w, nil, 4, fMore); n != 4 || err != nil {
		fail("file to pipe: %d, %v", n, err)
	}
	if cur, _ := f.Seek(0, 1); cur != 4 {
		fail("file offset %d after splice, want 4", cur)
	}
	expect(r, "0123")
	// At the end of the file: 0.
	off = 10
	if n, err := syscall.Splice(fd, &off, w, nil, 4, 0); n != 0 || err != nil {
		fail("file to pipe at the end: %d, %v", n, err)
	}

	// A pipe into a file at an offset.
	syscall.Write(w, []byte("hello"))
	off = 3
	if n, err := syscall.Splice(r, nil, fd, &off, 100, 0); n != 5 || err != nil || off != 8 {
		fail("pipe to file: %d, %v, off %d", n, err, off)
	}
	if b, _ := os.ReadFile(file); string(b) != "012hello89" {
		fail("file after pipe to file: %q", b)
	}

	// Pipe to pipe, and tee.
	r2, w2 := pipe()
	syscall.Write(w, []byte("abcdef"))
	if n, err := syscall.Splice(r, nil, w2, nil, 4, 0); n != 4 || err != nil {
		fail("pipe to pipe: %d, %v", n, err)
	}
	expect(r2, "abcd")
	if n, err := syscall.Tee(r, w2, 100, 0); n != 2 || err != nil {
		fail("tee: %d, %v", n, err)
	}
	expect(r2, "ef")
	expect(r, "ef") // tee left it

	// Nonblocking: empty pipes.
	if _, err := syscall.Splice(r, nil, fd, nil, 10, fNonblock); err != syscall.EAGAIN {
		fail("nonblocking splice of an empty pipe: %v", err)
	}
	if _, err := syscall.Tee(r, w2, 10, fNonblock); err != syscall.EAGAIN {
		fail("nonblocking tee of an empty pipe: %v", err)
	}

	// Errors.
	g, _ := os.Open(file)
	if _, err := syscall.Splice(fd, nil, int(g.Fd()), nil, 1, 0); err != syscall.EINVAL && err != syscall.EBADF {
		fail("no pipe: %v", err)
	}
	h, _ := os.OpenFile(file, os.O_RDWR, 0)
	if _, err := syscall.Splice(fd, nil, int(h.Fd()), nil, 1, 0); err != syscall.EINVAL {
		fail("no pipe: %v", err)
	}
	off = 0
	if _, err := syscall.Splice(r, &off, fd, nil, 1, 0); err != syscall.ESPIPE {
		fail("offset on a pipe: %v", err)
	}
	if _, err := syscall.Splice(r, nil, w, nil, 1, 0); err != syscall.EINVAL {
		fail("the same pipe: %v", err)
	}
	if _, err := syscall.Tee(r, w, 1, 0); err != syscall.EINVAL {
		fail("tee to the same pipe: %v", err)
	}
	if _, err := syscall.Tee(fd, w, 1, 0); err != syscall.EINVAL {
		fail("tee from a file: %v", err)
	}
	if _, err := syscall.Splice(fd, nil, w, nil, 1, 0x100); err != syscall.EINVAL {
		fail("bad flags: %v", err)
	}
	a, _ := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	syscall.Write(w, []byte("x"))
	if _, err := syscall.Splice(r, nil, int(a.Fd()), nil, 1, 0); err != syscall.EINVAL {
		fail("to an O_APPEND file: %v", err)
	}
	if n, err := syscall.Splice(r, nil, fd, nil, 0, 0); n != 0 || err != nil {
		fail("length 0: %d %v", n, err)
	}
	expect(r, "x")

	// A blocking splice waits for data.
	go func() {
		time.Sleep(50 * time.Millisecond)
		syscall.Write(w, []byte("late"))
	}()
	off = 0
	t := time.Now()
	if n, err := syscall.Splice(r, nil, fd, &off, 100, 0); n != 4 || err != nil {
		fail("blocking splice: %d %v", n, err)
	}
	if time.Since(t) < 30*time.Millisecond {
		fail("splice did not wait")
	}

	// Sockets on either side.
	sp, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		fail("socketpair: %v", err)
	}
	syscall.Write(w, []byte("to socket"))
	if n, err := syscall.Splice(r, nil, sp[0], nil, 100, 0); n != 9 || err != nil {
		fail("pipe to socket: %d %v", n, err)
	}
	if n, err := syscall.Splice(sp[1], nil, w, nil, 100, 0); n != 9 || err != nil {
		fail("socket to pipe: %d %v", n, err)
	}
	expect(r, "to socket")
	// SPLICE_F_NONBLOCK: an empty blocking socket does not block either.
	t = time.Now()
	if _, err := syscall.Splice(sp[1], nil, w, nil, 100, fNonblock); err != syscall.EAGAIN {
		fail("nonblocking splice of an empty socket: %v", err)
	}
	if time.Since(t) > time.Second {
		fail("nonblocking splice of an empty socket waited")
	}

	// vmsplice both ways.
	b1, b2 := []byte("vm"), []byte("splice")
	iov := []syscall.Iovec{{Base: &b1[0], Len: 2}, {Base: &b2[0], Len: 6}}
	if n, err := vmsplice(w, iov, 0); n != 8 || err != nil {
		fail("vmsplice to a pipe: %d %v", n, err)
	}
	o1, o2 := make([]byte, 3), make([]byte, 10)
	iov = []syscall.Iovec{{Base: &o1[0], Len: 3}, {Base: &o2[0], Len: 10}}
	if n, err := vmsplice(r, iov, 0); n != 8 || err != nil || string(o1) != "vms" || string(o2[:5]) != "plice" {
		fail("vmsplice from a pipe: %d %v %q %q", n, err, o1, o2)
	}
	if _, err := vmsplice(r, iov, fNonblock); err != syscall.EAGAIN {
		fail("nonblocking vmsplice of an empty pipe: %v", err)
	}
	if _, err := vmsplice(fd, iov, 0); err != syscall.EBADF {
		fail("vmsplice of a file: %v", err)
	}

	// A large copy through a pipe, as cat or a proxy does.
	data := make([]byte, 300<<10)
	rand.Read(data)
	os.WriteFile("/tmp/big", data, 0o644)
	src, _ := os.Open("/tmp/big")
	dst, _ := os.Create("/tmp/big2")
	for {
		n, err := syscall.Splice(int(src.Fd()), nil, w, nil, 1<<20, fMore)
		if err != nil {
			fail("copy in: %v", err)
		}
		if n == 0 {
			break
		}
		for n > 0 {
			m, err := syscall.Splice(r, nil, int(dst.Fd()), nil, int(n), 0)
			if err != nil || m == 0 {
				fail("copy out: %d %v", m, err)
			}
			n -= m
		}
	}
	if b, _ := os.ReadFile("/tmp/big2"); !bytes.Equal(b, data) {
		fail("copy differs: %d bytes of %d", len(b), len(data))
	}

	// The end of a pipe whose writers are gone: 0.
	syscall.Close(w)
	if n, err := syscall.Splice(r, nil, fd, nil, 10, 0); n != 0 || err != nil {
		fail("splice at the end of a pipe: %d %v", n, err)
	}
	fmt.Println("ok")
}

func pipe() (int, int) {
	var p [2]int
	if err := syscall.Pipe(p[:]); err != nil {
		fail("pipe: %v", err)
	}
	return p[0], p[1]
}

func expect(fd int, want string) {
	b := make([]byte, len(want)+10)
	n, err := syscall.Read(fd, b)
	if err != nil || string(b[:n]) != want {
		fail("read %q, %v; want %q", b[:max(n, 0)], err, want)
	}
}

func vmsplice(fd int, iov []syscall.Iovec, flags int) (int, error) {
	n, _, e := syscall.Syscall6(syscall.SYS_VMSPLICE, uintptr(fd), uintptr(unsafe.Pointer(&iov[0])), uintptr(len(iov)), uintptr(flags), 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(n), nil
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// spliceStdin splices stdin, which bacon feeds from the host (a pipe, as
// fstat says), into a file at an offset, as Android's pm install -S does
// with an APK: all of want arrives, and the offset moves.
func spliceStdin(want string) {
	var st syscall.Stat_t
	if err := syscall.Fstat(0, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		fail("stdin is no pipe: mode %#o, %v", st.Mode, err)
	}
	f, err := os.Create("/tmp/stdin")
	if err != nil {
		fail("create: %v", err)
	}
	var off int64
	for {
		n, err := syscall.Splice(0, nil, int(f.Fd()), &off, 1<<20, 0)
		if err != nil {
			fail("stdin to file: %v", err)
		}
		if n == 0 {
			break
		}
	}
	got, _ := os.ReadFile("/tmp/stdin")
	if string(got) != want || off != int64(len(want)) {
		fail("stdin to file: %q at %d, want %q", got, off, want)
	}
	fmt.Println("ok")
}
