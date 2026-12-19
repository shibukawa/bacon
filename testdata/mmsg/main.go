// Command mmsg checks recvmmsg: several datagrams in one call, with
// MSG_WAITFORONE, and each one's length and sender. It prints "ok" or what
// went wrong.
package main

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"unsafe"
)

const msgWaitForOne = 0x10000

// mmsghdr is struct mmsghdr on 64-bit Linux.
type mmsghdr struct {
	hdr syscall.Msghdr
	len uint32
	_   [4]byte
}

func fail(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
	os.Exit(1)
}

func main() {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		fail("listen: %v", err)
	}
	for _, m := range []string{"one", "two!", "three"} {
		if _, err := c.WriteToUDP([]byte(m), c.LocalAddr().(*net.UDPAddr)); err != nil {
			fail("send: %v", err)
		}
	}
	raw, _ := c.SyscallConn()
	var msgs [8]mmsghdr
	var bufs [8][16]byte
	var iovs [8]syscall.Iovec
	var names [8]syscall.RawSockaddrInet4
	for i := range msgs {
		iovs[i] = syscall.Iovec{Base: &bufs[i][0], Len: 16}
		msgs[i].hdr.Iov, msgs[i].hdr.Iovlen = &iovs[i], 1
		msgs[i].hdr.Name, msgs[i].hdr.Namelen = (*byte)(unsafe.Pointer(&names[i])), uint32(unsafe.Sizeof(names[i]))
	}
	var n uintptr
	var errno syscall.Errno
	raw.Read(func(fd uintptr) bool {
		n, _, errno = syscall.Syscall6(syscall.SYS_RECVMMSG, fd, uintptr(unsafe.Pointer(&msgs[0])), 8, msgWaitForOne, 0, 0)
		return errno != syscall.EAGAIN
	})
	if errno != 0 || n != 3 {
		fail("recvmmsg: %d messages, %v", n, errno)
	}
	port := c.LocalAddr().(*net.UDPAddr).Port
	for i, want := range []string{"one", "two!", "three"} {
		got := string(bufs[i][:msgs[i].len])
		from := int(names[i].Port>>8 | names[i].Port<<8)
		if got != want || from != port {
			fail("message %d: %q from port %d, want %q from %d", i, got, from, want, port)
		}
	}
	// Nothing left: a call that would wait fails at once without blocking.
	raw.Read(func(fd uintptr) bool {
		n, _, errno = syscall.Syscall6(syscall.SYS_RECVMMSG, fd, uintptr(unsafe.Pointer(&msgs[0])), 8, syscall.MSG_DONTWAIT, 0, 0)
		return true
	})
	if errno != syscall.EAGAIN {
		fail("recvmmsg with nothing to read: %d, %v", n, errno)
	}
	fmt.Println("ok")
}
