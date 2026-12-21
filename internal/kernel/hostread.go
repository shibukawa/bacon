package kernel

import (
	"net"
	"sync"
	"syscall"
)

// readBufs lends the buffers that host connections read into while data
// comes in. A connection keeps none while it waits where the host can tell
// it when data is there (hostread_unix.go, hostread_windows.go): 1000 idle
// connections held 64 MiB before.
var readBufs = sync.Pool{New: func() any {
	b := make([]byte, 64<<10)
	return &b
}}

// rawReader reads a socket when it is readable, into a buffer of readBufs.
type rawReader interface {
	read() (*[]byte, int, error)
}

// rawConn returns the socket under c, nil if c is not just a socket.
func rawConn(c net.Conn) syscall.RawConn {
	switch c.(type) {
	case *net.TCPConn, *net.UnixConn:
	default:
		return nil // its Read may do more than read the socket
	}
	rc, err := c.(syscall.Conn).SyscallConn()
	if err != nil {
		return nil
	}
	return rc
}

// hostReader reads what comes on a host connection.
type hostReader struct {
	c   net.Conn
	raw rawReader // nil: c.Read into a buffer of its own
	own *[]byte
}

func newHostReader(c net.Conn) *hostReader {
	r := &hostReader{c: c, raw: newRawReader(c)}
	if r.raw == nil {
		r.own = readBufs.Get().(*[]byte)
	}
	return r
}

// read returns what came, in a buffer that is the reader's until done is
// called with it.
func (r *hostReader) read() (*[]byte, int, error) {
	if r.raw != nil {
		return r.raw.read()
	}
	n, err := r.c.Read(*r.own)
	return r.own, n, err
}

// done gives back a buffer that read returned.
func (r *hostReader) done(b *[]byte) {
	if b != nil && b != r.own {
		readBufs.Put(b)
	}
}

// close gives back what the reader holds.
func (r *hostReader) close() {
	if r.own != nil {
		readBufs.Put(r.own)
		r.own = nil
	}
}
