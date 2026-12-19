package kernel

import (
	"net"
	"syscall"
)

// hostUnsent returns the bytes in the send queue of the host's socket of c
// that are not through yet (sendQueued). ok is false if that cannot be
// told, also once the socket is closed.
func hostUnsent(c net.Conn) (n int, ok bool) {
	sc, isSys := c.(syscall.Conn)
	if !isSys {
		return 0, false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return 0, false
	}
	var gerr error
	if err := rc.Control(func(fd uintptr) { n, gerr = sendQueued(fd) }); err != nil || gerr != nil {
		return 0, false
	}
	return n, true
}
