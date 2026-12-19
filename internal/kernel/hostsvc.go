package kernel

import (
	"net"
	"net/netip"

	"github.com/shibukawa/bacon/internal/duplex"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// ServeUnix creates a unix stream socket at path, of root and with the
// permissions perm, that host code answers: serve runs for every connection and
// owns it.
func (k *Kernel) ServeUnix(path string, perm uint32, serve func(net.Conn)) error {
	w := vfs.Walker{Root: k.Root}
	dir, name, child, err := w.LookupParent(k.Root, path)
	if err != nil {
		return err
	}
	if child != nil {
		dir.RemoveChild(name)
	}
	n, err := dir.Create(name, S_IFSOCK|perm, 0, 0)
	if err != nil {
		return err
	}
	n.Socket = &socket{
		k: k, family: AF_UNIX, typ: SOCK_STREAM, state: ssListening, hostServe: serve,
		local: sockAddr{family: AF_UNIX, path: path}, opts: map[[2]int][]byte{},
	}
	return nil
}

// connectHost connects s to a socket made by ServeUnix.
func (s *socket) connectHost(target *socket, sa sockAddr) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != ssNew && s.state != ssBound {
		return errno(EISCONN)
	}
	guest, host := duplex.Pipe(sa.path)
	s.remote = sa
	s.attachConn(guest)
	go target.hostServe(host)
	return 0
}

// RelayName is the name of RelayAddr in containers. A collector that runs in a
// container sends traces there: its own ports would be at the addresses that
// other programs use.
const RelayName = "otel.bacon.internal"

// RelayAddr always belongs to host code, see Kernel.HostPorts.
var RelayAddr = netip.MustParseAddr("127.0.0.12")

// hostPort returns the host code that answers connections to a port of the
// container's own loopback address on which no program listens, or nil.
func (k *Kernel) hostPort(dst netip.AddrPort) func(net.Conn) {
	if k.HostPorts == nil || !dst.Addr().Unmap().IsLoopback() {
		return nil
	}
	return k.HostPorts(netip.AddrPortFrom(dst.Addr().Unmap(), dst.Port()))
}

// connectHostTCP connects s to host code for a port, see hostPort.
func (t *Thread) connectHostTCP(s *socket, serve func(net.Conn), sa sockAddr) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if port := s.local.ap.Port(); port == 0 || s.local.ap.Addr().IsUnspecified() {
		if port == 0 {
			n := t.P.k.net()
			n.mu.Lock()
			port = n.ephemeral()
			n.mu.Unlock()
		}
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(sa.ap.Addr(), port)}
	}
	guest, host := net.Pipe()
	s.remote, s.hostPeer = sa, true
	s.attachConn(guest)
	go serve(host)
	s.q.Notify()
	return 0
}
