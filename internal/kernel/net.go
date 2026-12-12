//go:build windows && arm64

package kernel

import . "github.com/yoshi/tct/internal/linux"

// NetConfig describes the container's network view.
type NetConfig struct {
	IP string
}

func (t *Thread) netSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	switch nr {
	case SYS_SOCKET, SYS_SOCKETPAIR:
		t.P.k.Unsupported("sockets")
		return errno(EAFNOSUPPORT), true
	case SYS_BIND, SYS_LISTEN, SYS_ACCEPT, SYS_ACCEPT4, SYS_CONNECT, SYS_GETSOCKNAME, SYS_GETPEERNAME,
		SYS_SENDTO, SYS_RECVFROM, SYS_SETSOCKOPT, SYS_GETSOCKOPT, SYS_SHUTDOWN, SYS_SENDMSG, SYS_RECVMSG, SYS_SENDMMSG:
		return errno(ENOTSOCK), true
	}
	return 0, false
}
