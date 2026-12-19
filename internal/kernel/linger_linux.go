package kernel

import "golang.org/x/sys/unix"

// sendQueued is SIOCOUTQ: the bytes in the send queue that the peer has
// not acknowledged.
func sendQueued(fd uintptr) (int, error) {
	return unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
}
