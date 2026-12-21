package kernel

import (
	"net"
	"syscall"
	"unsafe"
)

// rawRead reads a socket of the host when it is readable, as on Unix
// (hostread_unix.go). RawConn.Read waits for that with a zero-byte
// overlapped WSARecv, which holds no buffer. The read itself is c.Read,
// into a buffer taken for it alone; it does not wait when FIONREAD has
// counted bytes, or after the wait, when data, the end or an error is
// there. (A WSARecv of its own, without OVERLAPPED, was slower, and it
// would block Close if it ever waited.)
//
// After a read that filled the buffer, more is almost always there, and the
// next read goes ahead without FIONREAD, which costs a fifth of a stream's
// speed: if it was all, that read waits with a buffer.
type rawRead struct {
	c    net.Conn
	rc   syscall.RawConn
	full bool // the last read filled its buffer
}

func newRawReader(c net.Conn) rawReader {
	rc := rawConn(c)
	if rc == nil {
		return nil
	}
	return &rawRead{c: c, rc: rc}
}

func (r *rawRead) read() (*[]byte, int, error) {
	var avail uint32
	if !r.full && r.rc.Control(func(fd uintptr) { avail = pending(syscall.Handle(fd)) }) == nil && avail == 0 {
		waited := false
		err := r.rc.Read(func(uintptr) bool {
			w := waited
			waited = true
			return w // false at first: wait until it is readable
		})
		if err != nil {
			return nil, 0, err // closed
		}
	}
	b := readBufs.Get().(*[]byte)
	n, err := r.c.Read(*b)
	r.full = n == len(*b)
	return b, n, err
}

// pending returns the number of bytes that a read of s would return at
// once, 0 if it cannot tell.
func pending(s syscall.Handle) uint32 {
	const fionread = 0x4004667F
	var avail, ret uint32
	if syscall.WSAIoctl(s, fionread, nil, 0, (*byte)(unsafe.Pointer(&avail)), 4, &ret, nil, 0) != nil {
		return 0
	}
	return avail
}
