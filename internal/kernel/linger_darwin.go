package kernel

import "golang.org/x/sys/unix"

// sendQueued is SO_NWRITE: the bytes in the send buffer, not yet sent.
func sendQueued(fd uintptr) (int, error) {
	return unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_NWRITE)
}
