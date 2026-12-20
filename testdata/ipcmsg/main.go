// Command ipcmsg checks System V message queues (msgget, msgsnd, msgrcv,
// msgctl) and POSIX message queues (mq_open and the rest) with the system
// calls themselves. It prints "ok" or what went wrong.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func main() {
	sysv()
	posix()
	fmt.Println("ok")
}

// ---- System V ----

const (
	ipcCreat   = 0o1000
	ipcExcl    = 0o2000
	ipcNowait  = 0o4000
	ipcRmid    = 0
	ipcStat    = 2
	msgNoerror = 0o10000
	msgExcept  = 0o20000
)

func msgget(key, flags int) (int, error) {
	r, _, e := unix.Syscall(unix.SYS_MSGGET, uintptr(key), uintptr(flags), 0)
	if e != 0 {
		return 0, e
	}
	return int(r), nil
}

func msgsnd(id int, typ int64, text string, flags int) error {
	b := make([]byte, 8+len(text))
	*(*int64)(unsafe.Pointer(&b[0])) = typ
	copy(b[8:], text)
	_, _, e := unix.Syscall6(unix.SYS_MSGSND, uintptr(id), uintptr(unsafe.Pointer(&b[0])), uintptr(len(text)), uintptr(flags), 0, 0)
	for e == unix.EINTR { // by a signal of Go's scheduler: msgsnd never restarts
		_, _, e = unix.Syscall6(unix.SYS_MSGSND, uintptr(id), uintptr(unsafe.Pointer(&b[0])), uintptr(len(text)), uintptr(flags), 0, 0)
	}
	if e != 0 {
		return e
	}
	return nil
}

func msgrcv(id int, size int, typ int64, flags int) (int64, string, error) {
	b := make([]byte, 8+size)
	n, _, e := unix.Syscall6(unix.SYS_MSGRCV, uintptr(id), uintptr(unsafe.Pointer(&b[0])), uintptr(size), uintptr(typ), uintptr(flags), 0)
	for e == unix.EINTR { // likewise: msgrcv never restarts
		n, _, e = unix.Syscall6(unix.SYS_MSGRCV, uintptr(id), uintptr(unsafe.Pointer(&b[0])), uintptr(size), uintptr(typ), uintptr(flags), 0)
	}
	if e != 0 {
		return 0, "", e
	}
	return *(*int64)(unsafe.Pointer(&b[0])), string(b[8 : 8+n]), nil
}

func msgctl(id, cmd int, buf []byte) error {
	var p uintptr
	if buf != nil {
		p = uintptr(unsafe.Pointer(&buf[0]))
	}
	_, _, e := unix.Syscall(unix.SYS_MSGCTL, uintptr(id), uintptr(cmd), p)
	if e != 0 {
		return e
	}
	return nil
}

func want(what string, got, wantTyp int64, gotText, wantText string, err error) {
	if err != nil || got != wantTyp || gotText != wantText {
		fail("%s: type %d %q, %v; want type %d %q", what, got, gotText, err, wantTyp, wantText)
	}
}

func sysv() {
	id, err := msgget(0, ipcCreat|0o600)
	if err != nil {
		fail("msgget: %v", err)
	}
	for _, m := range []struct {
		typ  int64
		text string
	}{{2, "two"}, {1, "one"}, {3, "three"}} {
		if err := msgsnd(id, m.typ, m.text, 0); err != nil {
			fail("msgsnd: %v", err)
		}
	}
	var ds [120]byte
	if err := msgctl(id, ipcStat, ds[:]); err != nil {
		fail("IPC_STAT: %v", err)
	}
	cbytes, qnum, qbytes := *(*uint64)(unsafe.Pointer(&ds[72])), *(*uint64)(unsafe.Pointer(&ds[80])), *(*uint64)(unsafe.Pointer(&ds[88]))
	lspid := *(*int32)(unsafe.Pointer(&ds[96]))
	if cbytes != 11 || qnum != 3 || qbytes != 16384 || int(lspid) != os.Getpid() {
		fail("IPC_STAT: cbytes %d qnum %d qbytes %d lspid %d", cbytes, qnum, qbytes, lspid)
	}
	typ, text, err := msgrcv(id, 100, 0, 0)
	want("msgtyp 0", typ, 2, text, "two", err)
	typ, text, err = msgrcv(id, 100, -2, 0)
	want("msgtyp -2", typ, 1, text, "one", err)
	typ, text, err = msgrcv(id, 100, 3, 0)
	want("msgtyp 3", typ, 3, text, "three", err)
	if _, _, err := msgrcv(id, 100, 0, ipcNowait); !errors.Is(err, unix.ENOMSG) {
		fail("msgrcv of an empty queue with IPC_NOWAIT: %v, want ENOMSG", err)
	}
	if err := msgsnd(id, 0, "x", 0); !errors.Is(err, unix.EINVAL) {
		fail("msgsnd of type 0: %v, want EINVAL", err)
	}

	msgsnd(id, 7, "hello world", 0)
	if _, _, err := msgrcv(id, 5, 0, 0); !errors.Is(err, unix.E2BIG) {
		fail("msgrcv of a long message: %v, want E2BIG", err)
	}
	typ, text, err = msgrcv(id, 5, 0, msgNoerror)
	want("MSG_NOERROR", typ, 7, text, "hello", err)

	msgsnd(id, 5, "a", 0)
	msgsnd(id, 6, "b", 0)
	typ, text, err = msgrcv(id, 10, 5, msgExcept)
	want("MSG_EXCEPT", typ, 6, text, "b", err)
	msgrcv(id, 10, 0, 0)

	// A full queue: 16384 bytes.
	big := strings.Repeat("x", 8192)
	for i := range 2 {
		if err := msgsnd(id, 1, big, ipcNowait); err != nil {
			fail("msgsnd %d of 8192 bytes: %v", i, err)
		}
	}
	if err := msgsnd(id, 1, big, ipcNowait); !errors.Is(err, unix.EAGAIN) {
		fail("msgsnd to a full queue: %v, want EAGAIN", err)
	}
	msgrcv(id, 8192, 0, 0)
	msgrcv(id, 8192, 0, 0)

	// A blocked msgrcv gets what is sent later, and EIDRM when the queue
	// goes.
	got := make(chan error, 2)
	go func() {
		runtime.LockOSThread()
		typ, text, err := msgrcv(id, 100, 9, 0)
		if err == nil && (typ != 9 || text != "later") {
			err = fmt.Errorf("type %d %q", typ, text)
		}
		got <- err
		_, _, err = msgrcv(id, 100, 9, 0)
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	msgsnd(id, 9, "later", 0)
	if err := <-got; err != nil {
		fail("blocked msgrcv: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := msgctl(id, ipcRmid, nil); err != nil {
		fail("IPC_RMID: %v", err)
	}
	if err := <-got; !errors.Is(err, unix.EIDRM) {
		fail("msgrcv when the queue is removed: %v, want EIDRM", err)
	}
	if err := msgsnd(id, 1, "x", 0); !errors.Is(err, unix.EINVAL) {
		fail("msgsnd to a removed queue: %v, want EINVAL", err)
	}

	k1, err := msgget(0x1234, ipcCreat|0o600)
	if err != nil {
		fail("msgget with a key: %v", err)
	}
	if k2, err := msgget(0x1234, 0); err != nil || k2 != k1 {
		fail("msgget of the key again: %d, %v; want %d", k2, err, k1)
	}
	if _, err := msgget(0x1234, ipcCreat|ipcExcl|0o600); !errors.Is(err, unix.EEXIST) {
		fail("msgget with IPC_EXCL: %v, want EEXIST", err)
	}
	if _, err := msgget(0x4321, 0); !errors.Is(err, unix.ENOENT) {
		fail("msgget of an unknown key: %v, want ENOENT", err)
	}
	msgctl(k1, ipcRmid, nil)
}

// ---- POSIX ----

type mqAttr struct {
	flags, maxmsg, msgsize, curmsgs int64
	_                               [4]int64
}

func mqOpen(name string, flags int, attr *mqAttr) (int, error) {
	p, _ := unix.BytePtrFromString(name)
	fd, _, e := unix.Syscall6(unix.SYS_MQ_OPEN, uintptr(unsafe.Pointer(p)), uintptr(flags), 0o600, uintptr(unsafe.Pointer(attr)), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(fd), nil
}

func mqSend(fd int, text string, prio uint, ts *unix.Timespec) error {
	b := []byte(text + "\x00")
	_, _, e := unix.Syscall6(unix.SYS_MQ_TIMEDSEND, uintptr(fd), uintptr(unsafe.Pointer(&b[0])), uintptr(len(text)), uintptr(prio), uintptr(unsafe.Pointer(ts)), 0)
	if e != 0 {
		return e
	}
	return nil
}

func mqReceive(fd, size int, ts *unix.Timespec) (string, uint32, error) {
	b := make([]byte, size)
	var prio uint32
	n, _, e := unix.Syscall6(unix.SYS_MQ_TIMEDRECEIVE, uintptr(fd), uintptr(unsafe.Pointer(&b[0])), uintptr(size), uintptr(unsafe.Pointer(&prio)), uintptr(unsafe.Pointer(ts)), 0)
	if e != 0 {
		return "", 0, e
	}
	return string(b[:n]), prio, nil
}

// threadNotify does what musl and glibc do for mq_notify with SIGEV_THREAD:
// a netlink socket that a thread waits on in recv, its descriptor as
// sigev_signo and a cookie of 32 bytes as sigev_value, which comes on the
// socket with its last byte 1 (NOTIFY_WOKENUP) when a message comes, or 2
// (NOTIFY_REMOVED) when the registration is removed. fd is an empty queue.
func threadNotify(fd int) {
	register := func(cookie *[32]byte) (int, chan []byte) {
		s, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			fail("netlink socket: %v", err)
		}
		got := make(chan []byte, 1)
		go func() {
			b := make([]byte, 32)
			n, _, err := unix.Recvfrom(s, b, unix.MSG_NOSIGNAL|unix.MSG_WAITALL)
			if err != nil {
				fail("recv on the netlink socket: %v", err)
			}
			got <- b[:n]
		}()
		var sev [64]byte
		*(*uintptr)(unsafe.Pointer(&sev[0])) = uintptr(unsafe.Pointer(cookie))
		*(*int32)(unsafe.Pointer(&sev[8])) = int32(s)
		*(*int32)(unsafe.Pointer(&sev[12])) = 2 // SIGEV_THREAD
		if _, _, e := unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&sev[0])), 0); e != 0 {
			fail("mq_notify SIGEV_THREAD: %v", e)
		}
		return s, got
	}
	wait := func(got chan []byte, want byte) {
		select {
		case b := <-got:
			if len(b) != 32 || string(b[:5]) != "magic" || b[31] != want {
				fail("the cookie of mq_notify: %q, want the last byte %d", b, want)
			}
		case <-time.After(5 * time.Second):
			fail("no cookie from mq_notify")
		}
	}
	var cookie [32]byte
	copy(cookie[:], "magic")
	time.Sleep(50 * time.Millisecond) // let the reader block first
	s, got := register(&cookie)
	time.Sleep(50 * time.Millisecond)
	mqSend(fd, "wake", 0, nil)
	wait(got, 1)
	unix.Close(s)
	mqReceive(fd, 64, nil)

	s, got = register(&cookie)
	unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), 0, 0)
	wait(got, 2)
	unix.Close(s)

	// Not a netlink socket.
	var sev [64]byte
	*(*uintptr)(unsafe.Pointer(&sev[0])) = uintptr(unsafe.Pointer(&cookie))
	*(*int32)(unsafe.Pointer(&sev[8])) = int32(fd)
	*(*int32)(unsafe.Pointer(&sev[12])) = 2
	if _, _, e := unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&sev[0])), 0); e != unix.ENOTSOCK {
		fail("mq_notify SIGEV_THREAD on a queue's descriptor: %v, want ENOTSOCK", e)
	}
}

func deadline(d time.Duration) *unix.Timespec {
	ts := unix.NsecToTimespec(time.Now().Add(d).UnixNano())
	return &ts
}

func posix() {
	const name = "bacon-test"
	fd, err := mqOpen(name, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, &mqAttr{maxmsg: 4, msgsize: 64})
	if err != nil {
		fail("mq_open: %v", err)
	}
	var a mqAttr
	if _, _, e := unix.Syscall(unix.SYS_MQ_GETSETATTR, uintptr(fd), 0, uintptr(unsafe.Pointer(&a))); e != 0 || a.maxmsg != 4 || a.msgsize != 64 || a.curmsgs != 0 {
		fail("mq_getsetattr: %+v, %v", a, e)
	}
	if _, err := mqOpen(name, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR, nil); !errors.Is(err, unix.EEXIST) {
		fail("mq_open with O_EXCL: %v, want EEXIST", err)
	}
	if _, err := mqOpen("a/b", unix.O_RDWR, nil); !errors.Is(err, unix.EACCES) {
		fail("mq_open of a name with a slash: %v, want EACCES", err)
	}
	if _, err := mqOpen(name, unix.O_CREAT|unix.O_RDWR, &mqAttr{maxmsg: 100000, msgsize: 64}); err != nil {
		fail("mq_open of an existing queue with other attributes: %v", err)
	}

	pfd := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLOUT}}
	if n, err := unix.Poll(pfd, 0); err != nil || n != 1 || pfd[0].Revents != unix.POLLOUT {
		fail("poll of an empty queue: %d %#x, %v", n, pfd[0].Revents, err)
	}
	for _, m := range []struct {
		text string
		prio uint
	}{{"low", 1}, {"high", 5}, {"high2", 5}} {
		if err := mqSend(fd, m.text, m.prio, nil); err != nil {
			fail("mq_send: %v", err)
		}
	}
	if n, err := unix.Poll(pfd, 0); err != nil || n != 1 || pfd[0].Revents != unix.POLLIN|unix.POLLOUT {
		fail("poll of a queue with messages: %d %#x, %v", n, pfd[0].Revents, err)
	}
	if _, _, err := mqReceive(fd, 10, nil); !errors.Is(err, unix.EMSGSIZE) {
		fail("mq_receive into a small buffer: %v, want EMSGSIZE", err)
	}
	b, err := os.ReadFile("/dev/mqueue/" + name)
	if err != nil || !strings.HasPrefix(string(b), "QSIZE:12") {
		fail("/dev/mqueue/%s: %q, %v", name, b, err)
	}
	for _, w := range []struct {
		text string
		prio uint32
	}{{"high", 5}, {"high2", 5}, {"low", 1}} {
		text, prio, err := mqReceive(fd, 64, nil)
		if err != nil || text != w.text || prio != w.prio {
			fail("mq_receive: %q prio %d, %v; want %q prio %d", text, prio, err, w.text, w.prio)
		}
	}

	nb, err := mqOpen(name, unix.O_RDONLY|unix.O_NONBLOCK, nil)
	if err != nil {
		fail("mq_open O_NONBLOCK: %v", err)
	}
	if _, _, err := mqReceive(nb, 64, nil); !errors.Is(err, unix.EAGAIN) {
		fail("mq_receive of an empty queue with O_NONBLOCK: %v, want EAGAIN", err)
	}
	if err := mqSend(nb, "x", 0, nil); !errors.Is(err, unix.EBADF) {
		fail("mq_send on a descriptor for reading: %v, want EBADF", err)
	}
	start := time.Now()
	if _, _, err := mqReceive(fd, 64, deadline(200*time.Millisecond)); !errors.Is(err, unix.ETIMEDOUT) || time.Since(start) < 150*time.Millisecond {
		fail("mq_timedreceive: %v after %v, want ETIMEDOUT", err, time.Since(start))
	}
	for range 4 {
		mqSend(fd, "fill", 0, nil)
	}
	start = time.Now()
	if err := mqSend(fd, "more", 0, deadline(200*time.Millisecond)); !errors.Is(err, unix.ETIMEDOUT) || time.Since(start) < 150*time.Millisecond {
		fail("mq_timedsend to a full queue: %v after %v, want ETIMEDOUT", err, time.Since(start))
	}
	for range 4 {
		mqReceive(fd, 64, nil)
	}

	// mq_notify with a signal: when a message comes to the empty queue.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGUSR1)
	var sev [64]byte
	*(*int32)(unsafe.Pointer(&sev[8])) = int32(unix.SIGUSR1)
	*(*int32)(unsafe.Pointer(&sev[12])) = 0 // SIGEV_SIGNAL
	if _, _, e := unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&sev[0])), 0); e != 0 {
		fail("mq_notify: %v", e)
	}
	if _, _, e := unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&sev[0])), 0); e != unix.EBUSY {
		fail("mq_notify again: %v, want EBUSY", e)
	}
	mqSend(fd, "ping", 0, nil)
	select {
	case <-sigs:
	case <-time.After(5 * time.Second):
		fail("no signal from mq_notify")
	}
	// The registration is gone: it can be made again.
	if _, _, e := unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), uintptr(unsafe.Pointer(&sev[0])), 0); e != 0 {
		fail("mq_notify after the notification: %v", e)
	}
	unix.Syscall(unix.SYS_MQ_NOTIFY, uintptr(fd), 0, 0)

	p, _ := unix.BytePtrFromString(name)
	if _, _, e := unix.Syscall(unix.SYS_MQ_UNLINK, uintptr(unsafe.Pointer(p)), 0, 0); e != 0 {
		fail("mq_unlink: %v", e)
	}
	if _, err := mqOpen(name, unix.O_RDWR, nil); !errors.Is(err, unix.ENOENT) {
		fail("mq_open after mq_unlink: %v, want ENOENT", err)
	}
	if text, _, err := mqReceive(fd, 64, nil); err != nil || text != "ping" {
		fail("mq_receive after mq_unlink: %q, %v", text, err)
	}
	threadNotify(fd)
	unix.Close(fd)
	unix.Close(nb)
}
