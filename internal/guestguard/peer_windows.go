package guestguard

import (
	"net"

	"golang.org/x/sys/windows"
)

// peerPID returns the process at the other end of a named pipe. ok is false
// for other connections.
func peerPID(c net.Conn) (pid uint32, ok bool, err error) {
	p, isPipe := c.(interface{ Fd() uintptr }) // a pipe of go-winio
	if !isPipe {
		return 0, false, nil
	}
	err = windows.GetNamedPipeClientProcessId(windows.Handle(p.Fd()), &pid)
	return pid, true, err
}
