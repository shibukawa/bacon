package guestguard

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID returns the process at the other end of a Unix socket, which the
// kernel records when it connects. ok is false for other connections.
func peerPID(c net.Conn) (pid uint32, ok bool, err error) {
	u, isUnix := c.(*net.UnixConn)
	if !isUnix {
		return 0, false, nil
	}
	rc, err := u.SyscallConn()
	if err != nil {
		return 0, true, err
	}
	var cred *unix.Ucred
	cerr := rc.Control(func(fd uintptr) {
		cred, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if cerr != nil {
		return 0, true, cerr
	}
	if err != nil {
		return 0, true, err
	}
	return uint32(cred.Pid), true, nil
}
