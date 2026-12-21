//go:build !unix

package kernel

import "net"

type rawReader interface {
	read() (*[]byte, int, error)
}

// newRawReader: elsewhere a connection reads with its own buffer.
func newRawReader(net.Conn) rawReader { return nil }
