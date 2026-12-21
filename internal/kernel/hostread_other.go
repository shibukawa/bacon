//go:build !unix && !windows

package kernel

import "net"

// newRawReader: elsewhere a connection reads with its own buffer.
func newRawReader(net.Conn) rawReader { return nil }
