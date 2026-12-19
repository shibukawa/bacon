// Command hostmeta changes metadata of files in the directory of its
// argument (a bind mount): a mode, times, a symbolic link with its own
// times, and a FIFO that it uses. TestHostMeta then looks at the host. It
// prints "ok" or what went wrong.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

const atSymlinkNofollow = 0x100

func main() {
	dir := os.Args[1]
	f := filepath.Join(dir, "f")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		fail("write: %v", err)
	}
	if err := os.Chmod(f, 0o640); err != nil {
		fail("chmod: %v", err)
	}
	mt := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(f, mt, mt); err != nil {
		fail("chtimes: %v", err)
	}
	l := filepath.Join(dir, "l")
	if err := os.Symlink("../lib/node_modules/x/cli.js", l); err != nil {
		fail("symlink: %v", err)
	}
	lt := time.Date(2002, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := lutimes(l, lt); err != nil {
		fail("lutimes: %v", err)
	}
	p := filepath.Join(dir, "p")
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		fail("mkfifo: %v", err)
	}
	fifo, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		fail("open fifo: %v", err)
	}
	fifo.Write([]byte("hi"))
	var b [2]byte
	if n, err := fifo.Read(b[:]); n != 2 || err != nil || string(b[:]) != "hi" {
		fail("fifo read %q, %v", b[:n], err)
	}
	fifo.Close()

	if fi, err := os.Stat(f); err != nil || fi.Mode() != 0o640 || !fi.ModTime().Equal(mt) {
		fail("stat f: %v %v %v", fi.Mode(), fi.ModTime(), err)
	}
	if fi, err := os.Lstat(l); err != nil || fi.Mode()&os.ModeSymlink == 0 || !fi.ModTime().Equal(lt) {
		fail("lstat l: %v %v %v", fi.Mode(), fi.ModTime(), err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		fail("stat p: %v %v", fi.Mode(), err)
	}
	fmt.Println("ok")
}

func lutimes(path string, t time.Time) error {
	ts := [2]syscall.Timespec{syscall.NsecToTimespec(t.UnixNano()), syscall.NsecToTimespec(t.UnixNano())}
	pp, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	atFDCWD := -100
	_, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(atFDCWD), uintptr(unsafe.Pointer(pp)), uintptr(unsafe.Pointer(&ts[0])), atSymlinkNofollow, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
