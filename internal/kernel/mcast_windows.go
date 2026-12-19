package kernel

import (
	"net/netip"
	"syscall"
)

// mcastBind is the host address that receives a multicast group. Windows
// does not bind sockets to a group, only to a port.
func mcastBind(group netip.Addr, port uint16) netip.AddrPort {
	if group.Is4() {
		return netip.AddrPortFrom(netip.IPv4Unspecified(), port)
	}
	return netip.AddrPortFrom(netip.IPv6Unspecified(), port)
}

// reuseControl lets several sockets of the host bind to a multicast port.
func reuseControl(network, address string, c syscall.RawConn) error {
	var err error
	c.Control(func(fd uintptr) {
		err = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	})
	return err
}
