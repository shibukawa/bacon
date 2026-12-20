// Command sockopt checks socket options that change what calls do
// (SO_RCVTIMEO, SO_SNDTIMEO, SO_LINGER, multicast memberships), SOCK_SEQPACKET
// records, recvmmsg and SIOCOUTQ. It prints "ok" or what went wrong.
package main

import (
	"errors"
	"fmt"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func main() {
	timeouts()
	options()
	linger()
	multicast()
	seqpacket()
	recvmmsg()
	outq()
	fmt.Println("ok")
}

func fail(format string, a ...any) {
	fmt.Printf(format+"\n", a...)
	os.Exit(1)
}

func check(what string, err error) {
	if err != nil {
		fail("%s: %v", what, err)
	}
}

func timeout(fd, opt int, d time.Duration) {
	tv := unix.NsecToTimeval(d.Nanoseconds())
	check("set timeout", unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, opt, &tv))
}

// took checks that a call failed with EAGAIN after about d.
func took(what string, start time.Time, d time.Duration, err error) {
	el := time.Since(start)
	if !errors.Is(err, unix.EAGAIN) || el < d || el > d+2*time.Second {
		fail("%s: %v after %v, want EAGAIN after %v", what, err, el, d)
	}
}

// retry calls f again after EINTR: with a timeout, calls are not restarted
// after a signal handler, such as the Go runtime's for preemption.
func retry(f func() error) error {
	for {
		if err := f(); err != unix.EINTR {
			return err
		}
	}
}

func timeouts() {
	const d = 200 * time.Millisecond
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	check("socketpair", err)
	timeout(sv[0], unix.SO_RCVTIMEO, d)
	tv, err := unix.GetsockoptTimeval(sv[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO)
	check("get SO_RCVTIMEO", err)
	if tv.Usec != 200000 || tv.Sec != 0 {
		fail("SO_RCVTIMEO reads back as %v", tv)
	}
	start := time.Now()
	err = retry(func() error { _, err := unix.Read(sv[0], make([]byte, 10)); return err })
	took("read with SO_RCVTIMEO", start, d, err)

	// Fill the buffer, then a write waits for the time.
	timeout(sv[0], unix.SO_SNDTIMEO, d)
	buf := make([]byte, 64<<10)
	start = time.Now()
	for {
		_, err = unix.Write(sv[0], buf)
		if err == unix.EINTR {
			continue
		}
		if err != nil || time.Since(start) > 5*time.Second {
			break
		}
	}
	took("write with SO_SNDTIMEO", start, d, err)
	unix.Close(sv[0])
	unix.Close(sv[1])

	ln, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	check("socket", err)
	check("bind", unix.Bind(ln, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	check("listen", unix.Listen(ln, 5))
	timeout(ln, unix.SO_RCVTIMEO, d)
	start = time.Now()
	err = retry(func() error { _, _, err := unix.Accept(ln); return err })
	took("accept with SO_RCVTIMEO", start, d, err)
	unix.Close(ln)

	u, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	check("bind", unix.Bind(u, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	timeout(u, unix.SO_RCVTIMEO, d)
	start = time.Now()
	err = retry(func() error { _, _, err := unix.Recvfrom(u, make([]byte, 10), 0); return err })
	took("UDP recvfrom with SO_RCVTIMEO", start, d, err)
	unix.Close(u)
}

func options() {
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	check("socket", err)
	defer unix.Close(s)
	for _, o := range []struct {
		level, name, want int
	}{
		{unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 7200},
		{unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, 75},
		{unix.IPPROTO_TCP, unix.TCP_KEEPCNT, 9},
		{unix.SOL_SOCKET, unix.SO_KEEPALIVE, 0},
		{unix.IPPROTO_TCP, unix.TCP_NODELAY, 0},
	} {
		v, err := unix.GetsockoptInt(s, o.level, o.name)
		if err != nil || v != o.want {
			fail("getsockopt %d/%d = %d, %v; want %d", o.level, o.name, v, err, o.want)
		}
	}
	check("SO_KEEPALIVE", unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1))
	check("TCP_KEEPIDLE", unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 30))
	if v, _ := unix.GetsockoptInt(s, unix.SOL_SOCKET, unix.SO_KEEPALIVE); v != 1 {
		fail("SO_KEEPALIVE reads back as %d", v)
	}
	if v, _ := unix.GetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE); v != 30 {
		fail("TCP_KEEPIDLE reads back as %d", v)
	}
	if err := unix.SetsockoptInt(s, unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, 0); !errors.Is(err, unix.EINVAL) {
		fail("TCP_KEEPIDLE 0: %v, want EINVAL", err)
	}
	check("SO_RCVBUF", unix.SetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUF, 10000))
	if v, _ := unix.GetsockoptInt(s, unix.SOL_SOCKET, unix.SO_RCVBUF); v != 20000 {
		fail("SO_RCVBUF of 10000 reads back as %d, want 20000", v)
	}
	if l, err := unix.GetsockoptLinger(s, unix.SOL_SOCKET, unix.SO_LINGER); err != nil || l.Onoff != 0 {
		fail("SO_LINGER: %v, %v", l, err)
	}
}

// linger closes a connection with SO_LINGER of 0: the peer gets a reset.
func linger() {
	ln, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	check("socket", err)
	defer unix.Close(ln)
	check("bind", unix.Bind(ln, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	check("listen", unix.Listen(ln, 5))
	sa, err := unix.Getsockname(ln)
	check("getsockname", err)
	c, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	check("socket", err)
	check("connect", unix.Connect(c, sa))
	a, _, err := unix.Accept(ln)
	check("accept", err)
	defer unix.Close(a)
	check("SO_LINGER", unix.SetsockoptLinger(c, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1, Linger: 0}))
	unix.Close(c)
	if _, err := unix.Read(a, make([]byte, 10)); !errors.Is(err, unix.ECONNRESET) {
		fail("read after the peer closed with SO_LINGER 0: %v, want ECONNRESET", err)
	}
}

func multicast() {
	group := [4]byte{239, 1, 2, 3}
	r, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	defer unix.Close(r)
	check("bind", unix.Bind(r, &unix.SockaddrInet4{}))
	sa, err := unix.Getsockname(r)
	check("getsockname", err)
	port := sa.(*unix.SockaddrInet4).Port
	timeout(r, unix.SO_RCVTIMEO, time.Second)
	if v, _ := unix.GetsockoptInt(r, unix.IPPROTO_IP, unix.IP_MULTICAST_TTL); v != 1 {
		fail("IP_MULTICAST_TTL is %d, want 1", v)
	}
	mreq := &unix.IPMreq{Multiaddr: group}
	check("IP_ADD_MEMBERSHIP", unix.SetsockoptIPMreq(r, unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP, mreq))
	if err := unix.SetsockoptIPMreq(r, unix.IPPROTO_IP, unix.IP_ADD_MEMBERSHIP, mreq); !errors.Is(err, unix.EADDRINUSE) {
		fail("IP_ADD_MEMBERSHIP twice: %v, want EADDRINUSE", err)
	}
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	defer unix.Close(s)
	to := &unix.SockaddrInet4{Addr: group, Port: port}
	check("sendto group", unix.Sendto(s, []byte("hello group"), 0, to))
	buf := make([]byte, 100)
	n, _, err := unix.Recvfrom(r, buf, 0)
	if err != nil || string(buf[:n]) != "hello group" {
		fail("multicast datagram: %q, %v", buf[:n], err)
	}
	// Without IP_MULTICAST_LOOP the container does not get it.
	check("IP_MULTICAST_LOOP", unix.SetsockoptInt(s, unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 0))
	check("sendto group", unix.Sendto(s, []byte("no loop"), 0, to))
	check("IP_MULTICAST_LOOP", unix.SetsockoptInt(s, unix.IPPROTO_IP, unix.IP_MULTICAST_LOOP, 1))
	timeout(r, unix.SO_RCVTIMEO, 200*time.Millisecond)
	start := time.Now()
	err = retry(func() error { _, _, err := unix.Recvfrom(r, buf, 0); return err })
	took("multicast datagram without IP_MULTICAST_LOOP", start, 200*time.Millisecond, err)
	check("IP_DROP_MEMBERSHIP", unix.SetsockoptIPMreq(r, unix.IPPROTO_IP, unix.IP_DROP_MEMBERSHIP, mreq))
	if err := unix.SetsockoptIPMreq(r, unix.IPPROTO_IP, unix.IP_DROP_MEMBERSHIP, mreq); !errors.Is(err, unix.EADDRNOTAVAIL) {
		fail("IP_DROP_MEMBERSHIP twice: %v, want EADDRNOTAVAIL", err)
	}
	check("sendto group", unix.Sendto(s, []byte("after drop"), 0, to))
	start = time.Now()
	err = retry(func() error { _, _, err := unix.Recvfrom(r, buf, 0); return err })
	took("multicast datagram after IP_DROP_MEMBERSHIP", start, 200*time.Millisecond, err)
}

func seqpacket() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	check("socketpair", err)
	for _, m := range []string{"hello", "world!"} {
		if _, err := unix.Write(sv[0], []byte(m)); err != nil {
			fail("write: %v", err)
		}
	}
	buf := make([]byte, 3)
	n, _, flags, _, err := unix.Recvmsg(sv[1], buf, nil, 0)
	if err != nil || string(buf[:n]) != "hel" || flags&unix.MSG_TRUNC == 0 {
		fail("first record: %q, flags %#x, %v", buf[:n], flags, err)
	}
	n, _, err = unix.Recvfrom(sv[1], buf, unix.MSG_TRUNC|unix.MSG_PEEK)
	if err != nil || n != 6 || string(buf) != "wor" {
		fail("recv MSG_TRUNC|MSG_PEEK: %d, %q, %v; want 6", n, buf, err)
	}
	big := make([]byte, 100)
	n, err = unix.Read(sv[1], big)
	if err != nil || string(big[:n]) != "world!" {
		fail("second record: %q, %v", big[:n], err)
	}
	unix.Close(sv[0])
	if n, err := unix.Read(sv[1], big); n != 0 || err != nil {
		fail("read at the end: %d, %v", n, err)
	}
	unix.Close(sv[1])

	// listen and accept
	ln, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	check("socket", err)
	defer unix.Close(ln)
	addr := &unix.SockaddrUnix{Name: "@bacon-seqpacket"}
	check("bind", unix.Bind(ln, addr))
	check("listen", unix.Listen(ln, 5))
	st, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	check("socket", err)
	if err := unix.Connect(st, addr); !errors.Is(err, unix.EPROTOTYPE) {
		fail("SOCK_STREAM to SOCK_SEQPACKET: %v, want EPROTOTYPE", err)
	}
	unix.Close(st)
	c, err := unix.Socket(unix.AF_UNIX, unix.SOCK_SEQPACKET, 0)
	check("socket", err)
	check("connect", unix.Connect(c, addr))
	a, _, err := unix.Accept(ln)
	check("accept", err)
	for _, m := range []string{"one", "two", ""} {
		check("send", unix.Sendmsg(c, []byte(m), nil, nil, 0))
	}
	for _, want := range []string{"one", "two", ""} {
		n, err := unix.Read(a, big)
		if err != nil || string(big[:n]) != want {
			fail("accepted record: %q, %v; want %q", big[:n], err, want)
		}
	}
	if typ, _ := unix.GetsockoptInt(a, unix.SOL_SOCKET, unix.SO_TYPE); typ != unix.SOCK_SEQPACKET {
		fail("SO_TYPE of the accepted socket: %d", typ)
	}
	unix.Shutdown(c, unix.SHUT_WR)
	if n, err := unix.Read(a, big); n != 0 || err != nil {
		fail("read after SHUT_WR: %d, %v", n, err)
	}
	unix.Close(a)
	unix.Close(c)
}

type mmsghdr struct {
	hdr unix.Msghdr
	len uint32
	_   [4]byte
}

func recvmmsg() {
	u, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	check("socket", err)
	defer unix.Close(u)
	check("bind", unix.Bind(u, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}))
	sa, err := unix.Getsockname(u)
	check("getsockname", err)
	for _, m := range []string{"a", "bb", "ccc"} {
		check("sendto", unix.Sendto(u, []byte(m), 0, sa))
	}
	var msgs [8]mmsghdr
	var bufs [8][16]byte
	var iovs [8]unix.Iovec
	for i := range msgs {
		iovs[i].Base = &bufs[i][0]
		iovs[i].SetLen(16)
		msgs[i].hdr.Iov = &iovs[i]
		msgs[i].hdr.SetIovlen(1)
	}
	n, _, e := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(u), uintptr(unsafe.Pointer(&msgs[0])), 8, unix.MSG_WAITFORONE, 0, 0)
	if e != 0 || n != 3 {
		fail("recvmmsg: %d, %v; want 3", n, e)
	}
	for i, want := range []string{"a", "bb", "ccc"} {
		if got := string(bufs[i][:msgs[i].len]); got != want {
			fail("recvmmsg message %d: %q, want %q", i, got, want)
		}
	}
	// Nothing there and MSG_DONTWAIT: EAGAIN.
	_, _, e = unix.Syscall6(unix.SYS_RECVMMSG, uintptr(u), uintptr(unsafe.Pointer(&msgs[0])), 8, unix.MSG_DONTWAIT, 0, 0)
	if e != unix.EAGAIN {
		fail("recvmmsg with nothing to receive: %v, want EAGAIN", e)
	}
	// The timeout ends the call after a message.
	check("sendto", unix.Sendto(u, []byte("d"), 0, sa))
	ts := unix.NsecToTimespec(int64(100 * time.Millisecond))
	start := time.Now()
	go func() {
		time.Sleep(300 * time.Millisecond)
		unix.Sendto(u, []byte("e"), 0, sa)
	}()
	n, _, e = unix.Syscall6(unix.SYS_RECVMMSG, uintptr(u), uintptr(unsafe.Pointer(&msgs[0])), 8, 0, uintptr(unsafe.Pointer(&ts)), 0)
	if e != 0 || n < 1 || n > 2 || time.Since(start) > 3*time.Second {
		fail("recvmmsg with a timeout: %d, %v after %v", n, e, time.Since(start))
	}
}

// outq checks SIOCOUTQ on a stream: what the other end has not read yet.
func outq() {
	sv, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	check("socketpair", err)
	defer unix.Close(sv[0])
	defer unix.Close(sv[1])
	queued := func(want int) {
		n, err := unix.IoctlGetInt(sv[0], unix.SIOCOUTQ)
		check("SIOCOUTQ", err)
		if n != want {
			fail("SIOCOUTQ: %d, want %d", n, want)
		}
	}
	queued(0)
	_, err = unix.Write(sv[0], make([]byte, 100))
	check("write", err)
	queued(100)
	_, err = unix.Read(sv[1], make([]byte, 60))
	check("read", err)
	queued(40)
	_, err = unix.Read(sv[1], make([]byte, 60))
	check("read", err)
	queued(0)
}
