package main

import (
	"encoding/binary"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux AIO: io_setup, io_submit, io_getevents, io_destroy.
func init() { checks["aio"] = checkAIO }

type iocb struct {
	data     uint64
	key      uint32
	rwFlags  int32
	opcode   uint16
	reqprio  int16
	fd       uint32
	buf      uint64
	nbytes   uint64
	offset   int64
	reserved uint64
	flags    uint32
	resfd    uint32
}

type ioEvent struct {
	data, obj uint64
	res, res2 int64
}

func ioSubmit(ctx uint64, cbs ...*iocb) (int, unix.Errno) {
	p := make([]uintptr, len(cbs))
	for i, c := range cbs {
		p[i] = uintptr(unsafe.Pointer(c))
	}
	n, _, e := unix.Syscall(unix.SYS_IO_SUBMIT, uintptr(ctx), uintptr(len(cbs)), uintptr(unsafe.Pointer(&p[0])))
	return int(n), e
}

func ioGetevents(ctx uint64, min, max int, timeout *unix.Timespec) ([]ioEvent, unix.Errno) {
	ev := make([]ioEvent, max)
	n, _, e := unix.Syscall6(unix.SYS_IO_GETEVENTS, uintptr(ctx), uintptr(min), uintptr(max), uintptr(unsafe.Pointer(&ev[0])), uintptr(unsafe.Pointer(timeout)), 0)
	if e != 0 {
		return nil, e
	}
	return ev[:n], 0
}

func checkAIO() {
	var ctx uint64
	_, _, e := unix.Syscall(unix.SYS_IO_SETUP, 8, uintptr(unsafe.Pointer(&ctx)), 0)
	check(e == 0 && ctx != 0, "io_setup: %v", e)
	_, _, e = unix.Syscall(unix.SYS_IO_SETUP, 8, uintptr(unsafe.Pointer(&ctx)), 0)
	check(e == unix.EINVAL, "io_setup with a context already in *ctxp: %v", e)
	nr, _ := os.ReadFile("/proc/sys/fs/aio-nr")
	check(string(nr) == "8\n", "aio-nr: %q", nr)

	const p = "/aio"
	must(os.WriteFile(p, []byte("0123456789abcdef"), 0o644))
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	must(err)
	efd, err := unix.Eventfd(0, 0)
	must(err)
	rbuf := make([]byte, 4)
	wbuf := []byte("WXYZ")
	rd := &iocb{data: 1, opcode: 0, fd: uint32(f.Fd()), buf: uint64(uintptr(unsafe.Pointer(&rbuf[0]))), nbytes: 4, offset: 10}
	wr := &iocb{data: 2, opcode: 1, fd: uint32(f.Fd()), buf: uint64(uintptr(unsafe.Pointer(&wbuf[0]))), nbytes: 4, offset: 0,
		flags: 1, resfd: uint32(efd)} // IOCB_FLAG_RESFD
	n, e := ioSubmit(ctx, rd, wr)
	check(n == 2 && e == 0, "io_submit of two: %d %v", n, e)
	ev, e := ioGetevents(ctx, 2, 4, nil)
	check(e == 0 && len(ev) == 2, "io_getevents: %d %v", len(ev), e)
	for _, x := range ev {
		check(x.res == 4, "event %d: res %d", x.data, x.res)
		check(x.obj == uint64(uintptr(unsafe.Pointer(rd))) || x.obj == uint64(uintptr(unsafe.Pointer(wr))), "event %d: obj", x.data)
	}
	check(string(rbuf) == "abcd", "read: %q", rbuf)
	got, _ := os.ReadFile(p)
	check(string(got[:4]) == "WXYZ", "written: %q", got)
	var cnt [8]byte
	unix.Read(efd, cnt[:])
	check(binary.LittleEndian.Uint64(cnt[:]) == 1, "eventfd after the request: %d", binary.LittleEndian.Uint64(cnt[:]))

	// Nothing to wait for: the timeout ends it.
	start := time.Now()
	ev, e = ioGetevents(ctx, 1, 1, &unix.Timespec{Nsec: 50e6})
	check(e == 0 && len(ev) == 0 && time.Since(start) >= 40*time.Millisecond, "io_getevents timeout: %d %v %v", len(ev), e, time.Since(start))

	// A pipe is read where it is; RWF_NOWAIT on an empty one gives EAGAIN.
	var fds [2]int
	must(unix.Pipe(fds[:]))
	pr := &iocb{opcode: 0, fd: uint32(fds[0]), buf: uint64(uintptr(unsafe.Pointer(&rbuf[0]))), nbytes: 4, rwFlags: 8, offset: 99}
	ioSubmit(ctx, pr)
	ev, _ = ioGetevents(ctx, 1, 1, nil)
	check(len(ev) == 1 && ev[0].res == -int64(unix.EAGAIN), "RWF_NOWAIT on an empty pipe: %+v", ev)
	unix.Write(fds[1], []byte("pipe"))
	pr.rwFlags = 0
	ioSubmit(ctx, pr)
	ev, _ = ioGetevents(ctx, 1, 1, nil)
	check(len(ev) == 1 && ev[0].res == 4 && string(rbuf) == "pipe", "read of a pipe: %+v %q", ev, rbuf)

	bad := &iocb{opcode: 0, fd: 9999, nbytes: 1}
	_, e = ioSubmit(ctx, bad)
	check(e == unix.EBADF, "io_submit with a bad descriptor: %v", e)
	_, _, e = unix.Syscall(unix.SYS_IO_DESTROY, uintptr(ctx), 0, 0)
	check(e == 0, "io_destroy: %v", e)
	_, _, e = unix.Syscall(unix.SYS_IO_DESTROY, uintptr(ctx), 0, 0)
	check(e == unix.EINVAL, "io_destroy twice: %v", e)
	nr, _ = os.ReadFile("/proc/sys/fs/aio-nr")
	check(string(nr) == "0\n", "aio-nr after io_destroy: %q", nr)
	f.Close()
}
