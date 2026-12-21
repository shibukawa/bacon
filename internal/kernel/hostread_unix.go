//go:build unix

package kernel

import (
	"io"
	"net"
	"syscall"
)

type rawReader interface {
	read() (*[]byte, int, error)
}

// rawRead reads a socket of the host when it is readable: Go's poller
// waits for that, and a buffer is taken only for the read itself.
type rawRead struct{ rc syscall.RawConn }

func newRawReader(c net.Conn) rawReader {
	switch c.(type) {
	case *net.TCPConn, *net.UnixConn:
	default:
		return nil // its Read may do more than read the socket
	}
	sc, ok := c.(syscall.Conn)
	if !ok {
		return nil
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	return rawRead{rc}
}

func (r rawRead) read() (*[]byte, int, error) {
	var b *[]byte
	var n int
	var rerr error
	err := r.rc.Read(func(fd uintptr) bool {
		b = readBufs.Get().(*[]byte)
		n, rerr = syscall.Read(int(fd), *b)
		if rerr == syscall.EAGAIN || rerr == syscall.EINTR {
			readBufs.Put(b)
			b = nil
			return false // wait until it is readable
		}
		return true
	})
	switch {
	case err != nil: // closed
		return b, 0, err
	case rerr != nil:
		return b, 0, rerr
	case n == 0:
		return b, 0, io.EOF
	}
	return b, n, nil
}
