// Package guestguard keeps containers away from the Docker Engine API.
//
// Guest sockets are host sockets of the bacon process that runs the container,
// and host.docker.internal maps to the host's loopback address, so a container
// could otherwise reach the unauthenticated API and start a container with any
// host directory mounted. A process marks itself (a named event on Windows, a
// file on macOS) before a guest connects to the host, and the API listener drops connections owned by such a process.
// Checking the peer rather than the destination also covers containers of
// other bacon processes and APIs bound to a non-loopback address.
package guestguard

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"github.com/shibukawa/bacon/internal/winevent"
)

// Listener wraps ln so that Accept drops connections made by containers.
// Rejections are reported to log once per process.
func Listener(ln net.Listener, log io.Writer) net.Listener {
	return &listener{Listener: ln, log: log, seen: map[uint32]bool{}}
}

type listener struct {
	net.Listener
	log  io.Writer
	mu   sync.Mutex
	seen map[uint32]bool
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		pid, err := checkPeer(c)
		if err == nil {
			return c, nil
		}
		c.Close()
		l.mu.Lock()
		if !l.seen[pid] {
			l.seen[pid] = true
			fmt.Fprintf(l.log, "bacon: refused API connection from %s: %v\n", c.RemoteAddr(), err)
			winevent.APIRefused(pid, c.RemoteAddr().String(), err.Error())
		}
		l.mu.Unlock()
	}
}

// checkPeer returns an error if c must be refused. A peer on this machine
// whose process cannot be determined is refused too: a guest could otherwise
// send a request and close its socket before the lookup.
func checkPeer(c net.Conn) (uint32, error) {
	if pid, ok, err := peerPID(c); ok {
		if err != nil {
			return pid, err
		}
		return checkProcess(pid, nil)
	}
	local, ok1 := addrPort(c.LocalAddr())
	remote, ok2 := addrPort(c.RemoteAddr())
	if !ok1 || !ok2 {
		return 0, errors.New("unknown peer address")
	}
	same, err := onThisHost(local.Addr(), remote.Addr())
	if err != nil {
		return 0, err
	}
	if !same {
		return 0, nil
	}
	return checkOwner(remote, local)
}

// checkOwner checks the process that owns the open connection local->remote.
func checkOwner(local, remote netip.AddrPort) (uint32, error) {
	pid, err := ownerPID(local, remote)
	if err != nil {
		return 0, err
	}
	if pid == 0 {
		return 0, errors.New("cannot determine the connecting process")
	}
	return checkProcess(pid, func() bool {
		again, err := ownerPID(local, remote)
		return err == nil && again == pid
	})
}

// checkProcess checks the process pid that connected. owns, if not nil,
// reports whether it still has the connection.
func checkProcess(pid uint32, owns func() bool) (uint32, error) {
	if pid == 0 {
		return 0, errors.New("cannot determine the connecting process")
	}
	p, err := openProcess(pid)
	if err != nil {
		return pid, fmt.Errorf("cannot open process %d: %w", pid, err)
	}
	defer p.close()
	// While p is open the process it names cannot change, so if the
	// process still owns the connection, p is the right one. The peer of a
	// socket or pipe is recorded when it connects, and cannot change.
	if owns != nil && !owns() {
		return pid, errors.New("the connecting process closed the connection")
	}
	if p.runsContainers() {
		return pid, fmt.Errorf("process %d runs containers", pid)
	}
	// The mark disappears when the process ends, so its absence only counts
	// if the process is not ending.
	if p.ended() {
		return pid, fmt.Errorf("process %d has ended", pid)
	}
	return pid, nil
}

func addrPort(a net.Addr) (netip.AddrPort, bool) {
	t, ok := a.(*net.TCPAddr)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap := t.AddrPort()
	return netip.AddrPortFrom(ap.Addr().Unmap().WithZone(""), ap.Port()), true
}

func onThisHost(local, remote netip.Addr) (bool, error) {
	if remote.IsLoopback() || remote == local {
		return true, nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false, err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Unmap() == remote {
				return true, nil
			}
		}
	}
	return false, nil
}

// The operating system provides (guestguard_<GOOS>.go):
//
//	MarkProcess() error
//	ownerPID(local, remote netip.AddrPort) (uint32, error) // client side; 0 if none
//	openProcess(pid uint32) (*process, error)
//	(*process) close(), runsContainers() bool, ended() bool
