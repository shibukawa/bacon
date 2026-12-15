//go:build !windows && !darwin && !linux

package guestguard

import "net"

func peerPID(c net.Conn) (uint32, bool, error) {
	if _, ok := c.(*net.UnixConn); ok {
		return 0, true, errUnsupported
	}
	return 0, false, nil
}
