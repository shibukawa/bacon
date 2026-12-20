package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	checks["seqpacket"] = checkSeqpacket
	checks["sockopt"] = checkSockopt
	checks["mmsg"] = checkMmsg
	checks["multicast"] = checkMulticast
	checks["reuseport"] = checkReuseport
}

func checkSeqpacket() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	must(err)
	for _, m := range []string{"first", "", "second one", "third"} {
		n, err := unix.SendmsgN(sv[0], []byte(m), nil, nil, 0)
		check(n == len(m) && err == nil, "send %q: %d %v", m, n, err)
	}
	b := make([]byte, 64)
	n, _, _, _, err := unix.Recvmsg(sv[1], b, nil, 0)
	check(string(b[:n]) == "first" && err == nil, "the first: %q %v", b[:n], err)
	n, _, _, _, err = unix.Recvmsg(sv[1], b, nil, 0)
	check(n == 0 && err == nil, "the empty one: %d %v", n, err)
	n, _, flags, _, _ := unix.Recvmsg(sv[1], b[:3], nil, 0)
	check(string(b[:n]) == "sec" && flags&unix.MSG_TRUNC != 0, "cut off: %q %#x", b[:n], flags)
	n, _, _ = unix.Recvfrom(sv[1], b[:2], unix.MSG_TRUNC|unix.MSG_PEEK)
	check(n == 5, "the length with MSG_TRUNC: %d", n)
	// A descriptor comes with its message.
	f, err := os.Open("/proc/self/stat")
	must(err)
	must(unix.Sendmsg(sv[0], []byte("with a file"), unix.UnixRights(int(f.Fd())), nil, 0))
	oob := make([]byte, 64)
	n, on, _, _, _ := unix.Recvmsg(sv[1], b, oob, 0)
	check(string(b[:n]) == "third" && on == 0, "the third: %q with %d bytes", b[:n], on)
	n, on, _, _, _ = unix.Recvmsg(sv[1], b, oob, 0)
	check(string(b[:n]) == "with a file" && on > 0, "the last: %q with %d bytes", b[:n], on)
	unix.Close(sv[0])
	n, _ = unix.Read(sv[1], b)
	check(n == 0, "after the end: %d", n)
}

func checkSockopt() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	tv := unix.Timeval{Usec: 100000}
	must(unix.SetsockoptTimeval(sv[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv))
	must(unix.SetsockoptTimeval(sv[0], unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv))
	// A signal of Go's scheduler interrupts a call that waits with a timeout
	// of the socket; such calls never restart, so they are made again.
	begin := time.Now()
	for err = syscall.EINTR; err == syscall.EINTR; {
		_, err = unix.Read(sv[0], make([]byte, 1))
	}
	d := time.Since(begin)
	check(err == syscall.EAGAIN && d > 90*time.Millisecond && d < time.Second, "SO_RCVTIMEO: %v after %v", err, d)
	begin = time.Now()
	for err = nil; err == nil || err == syscall.EINTR; {
		_, err = unix.Write(sv[0], make([]byte, 100000))
	}
	d = time.Since(begin)
	check(err == syscall.EAGAIN && d > 90*time.Millisecond && d < 2*time.Second, "SO_SNDTIMEO: %v after %v", err, d)
	// MSG_WAITALL waits for the rest.
	go func() {
		for range 4 {
			time.Sleep(20 * time.Millisecond)
			unix.Write(sv[1], []byte("part"))
		}
	}()
	unix.SetsockoptTimeval(sv[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{})
	b := make([]byte, 16)
	n, _, err := unix.Recvfrom(sv[0], b, unix.MSG_WAITALL)
	check(n == 16 && err == nil, "MSG_WAITALL: %d %v", n, err)

	checkPeer()

	// Closing with SO_LINGER 0 resets the connection.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	go func() {
		c, _ := ln.Accept()
		c.(*net.TCPConn).SetLinger(0)
		c.Write([]byte("bye"))
		time.Sleep(50 * time.Millisecond)
		c.Close()
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	must(err)
	got, err := io.ReadAll(c)
	check(string(got) == "bye" && err != nil && strings.Contains(err.Error(), "reset"), "SO_LINGER 0: %q %v", got, err)

	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	must(err)
	must(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1))
	must(unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 30))
	v, _ := unix.GetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE)
	check(v == 30, "TCP_KEEPIDLE: %d", v)
	v, _ = unix.GetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_TTL)
	check(v == 64, "IP_TTL: %d", v)
	check(unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 0) == syscall.EINVAL, "TCP_KEEPIDLE 0")
	must(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 50000))
	v, _ = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF)
	check(v == 100000, "SO_RCVBUF: %d", v)
}

type mmsghdr struct {
	hdr unix.Msghdr
	n   uint32
	_   uint32
}

// checkPeer checks what a Unix socket says about the process at its other end.
func checkPeer() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	const peerGroups, peerPidfd = 59, 77
	fd, err := unix.GetsockoptInt(sv[0], unix.SOL_SOCKET, peerPidfd)
	check(err == nil && fd > 2, "SO_PEERPIDFD: %d %v", fd, err)
	if err == nil && fd > 2 {
		info := read(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
		check(strings.Contains(info, fmt.Sprintf("Pid:\t%d\n", os.Getpid())), "the process of SO_PEERPIDFD: %q", info)
		flags, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
		check(flags == unix.FD_CLOEXEC, "flags of SO_PEERPIDFD: %d", flags)
		unix.Close(fd)
	}
	want, err := unix.Getgroups()
	must(err)
	var b [100]uint32
	n := uint32(len(b) * 4)
	get := func(fd, name int) syscall.Errno {
		_, _, e := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.SOL_SOCKET, uintptr(name),
			uintptr(unsafe.Pointer(&b)), uintptr(unsafe.Pointer(&n)), 0)
		return e
	}
	e := get(sv[0], peerGroups)
	check(e == 0 && int(n) == 4*len(want), "SO_PEERGROUPS: %d bytes for %v, %v", n, want, e)
	lone, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	must(err)
	for _, name := range []int{peerGroups, peerPidfd} {
		n = 4
		e = get(lone, name)
		check(e == unix.ENODATA, "option %d without a peer: %v", name, e)
	}
}

func checkMmsg() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	must(err)
	for _, m := range []string{"a", "bb", "ccc"} {
		unix.Write(sv[0], []byte(m))
	}
	var bufs [4][8]byte
	var iov [4]unix.Iovec
	var ms [4]mmsghdr
	for i := range ms {
		iov[i] = unix.Iovec{Base: &bufs[i][0], Len: 8}
		ms[i].hdr.Iov, ms[i].hdr.Iovlen = &iov[i], 1
	}
	n, e := sys(unix.SYS_RECVMMSG, uintptr(sv[1]), uintptr(unsafe.Pointer(&ms)), 4, unix.MSG_WAITFORONE, 0)
	check(n == 3 && e == 0, "recvmmsg: %d %v", n, e)
	check(ms[2].n == 3 && string(bufs[2][:3]) == "ccc", "the third: %d %q", ms[2].n, bufs[2])
	_, e = sys(unix.SYS_RECVMMSG, uintptr(sv[1]), uintptr(unsafe.Pointer(&ms)), 4, unix.MSG_DONTWAIT, 0)
	check(e == syscall.EAGAIN, "nothing there: %v", e)
}

func checkMulticast() {
	group := &net.UDPAddr{IP: net.IPv4(239, 1, 2, 3), Port: 5007}
	var cs []*net.UDPConn
	for range 2 {
		c, err := net.ListenMulticastUDP("udp4", nil, group)
		must(err)
		cs = append(cs, c)
	}
	out, err := net.DialUDP("udp4", nil, group)
	must(err)
	// net turns the loopback of multicast off for what it listens with only.
	out.Write([]byte("to all"))
	b := make([]byte, 100)
	for _, c := range cs {
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, from, err := c.ReadFromUDP(b)
		check(string(b[:n]) == "to all" && err == nil, "%q %v from %v", b[:n], err, from)
	}
	// Broadcasts need leave.
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	must(err)
	to := &unix.SockaddrInet4{Port: 5007, Addr: [4]byte{255, 255, 255, 255}}
	err = unix.Sendto(fd, []byte("x"), 0, to)
	check(err == syscall.EACCES, "a broadcast without SO_BROADCAST: %v", err)
	must(unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_BROADCAST, 1))
	err = unix.Sendto(fd, []byte("x"), 0, to)
	check(err == nil, "a broadcast: %v", err)
}

func checkReuseport() {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) { unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
	}}
	hits := make(chan int, 100)
	for i := range 2 {
		ln, err := lc.Listen(context.Background(), "tcp4", "127.0.0.1:7000")
		must(err)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				c.Close()
				hits <- i
			}
		}()
	}
	_, err := net.Listen("tcp4", "127.0.0.1:7000")
	check(err != nil, "one without SO_REUSEPORT")
	var n [2]int
	for range 10 {
		c, err := net.Dial("tcp4", "127.0.0.1:7000")
		must(err)
		c.Close()
		n[<-hits]++
	}
	check(n[0] > 0 && n[1] > 0, "connections: %v", n)
}
