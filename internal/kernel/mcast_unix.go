//go:build !windows

package kernel

import (
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// mcastBind is the host address that receives a multicast group: the group
// itself, which leaves the unicast datagrams to the port alone.
func mcastBind(group netip.Addr, port uint16) netip.AddrPort {
	return netip.AddrPortFrom(group, port)
}

// reuseControl lets several sockets of the host bind to a multicast port.
func reuseControl(network, address string, c syscall.RawConn) error {
	var err error
	c.Control(func(fd uintptr) {
		if err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err == nil {
			err = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}
	})
	return err
}
