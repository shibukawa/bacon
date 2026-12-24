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
	_, err := k.serveUnix(path, perm, 0, serve)
	return err
}

// serveUnix is ServeUnix for a socket of the group gid. It returns its file.
func (k *Kernel) serveUnix(path string, perm, gid uint32, serve func(net.Conn)) (*vfs.Inode, error) {
	w := vfs.Walker{Root: k.Root}
	dir, name, child, err := w.LookupParent(k.Root, path)
	if err != nil {
		return nil, err
	}
	if child != nil {
		dir.RemoveChild(name)
	}
	n, err := dir.Create(name, S_IFSOCK|perm, 0, gid)
	if err != nil {
		return nil, err
	}
	s := &socket{
		k: k, family: AF_UNIX, typ: SOCK_STREAM, state: ssListening, hostServe: serve,
		local: sockAddr{family: AF_UNIX, path: path}, opts: map[[2]int][]byte{},
	}
	n.Socket = s
	k.served.Store(n, s)
	return n, nil
}

// removeSocket ends what serveUnix made.
func (k *Kernel) removeSocket(path string, n *vfs.Inode) {
	k.served.Delete(n)
	if s, ok := n.Socket.(*socket); ok {
		s.mu.Lock()
		s.state = ssNew
		s.mu.Unlock()
	}
	w := vfs.Walker{Root: k.Root}
	if dir, name, child, err := w.LookupParent(k.Root, path); err == nil && child == n {
		dir.RemoveChild(name)
	}
}

// ServeTCP listens at an address of the container for host code: serve runs
// for every connection and owns it. Programs of the container, other
// containers and, if the port is published, the host can connect.
func (k *Kernel) ServeTCP(ap netip.AddrPort, serve func(net.Conn)) (stop func(), err error) {
	n := k.net()
	if !n.isLocal(ap.Addr()) {
		return nil, EADDRNOTAVAIL
	}
	s := &socket{k: k, family: AF_INET, typ: SOCK_STREAM, state: ssListening, hostServe: serve, opts: map[[2]int][]byte{}}
	if ap.Addr().Is6() {
		s.family = AF_INET6
	}
	s.local = sockAddr{family: s.family, ap: ap}
	port := ap.Port()
	n.mu.Lock()
	if port == 0 || n.conflicts(s, ap.Addr(), port) {
		n.mu.Unlock()
		return nil, EADDRINUSE
	}
	n.listeners[port] = append(n.listeners[port], s)
	n.mu.Unlock()
	s.mu.Lock()
	s.publish(n)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.state = ssNew
		ln := s.hostLn
		s.hostLn = nil
		s.mu.Unlock()
		n.mu.Lock()
		n.removeListener(s)
		if ln != nil {
			delete(n.bound, port)
		}
		n.mu.Unlock()
		if ln != nil {
			ln.Close()
		}
	}, nil
}

// connectHost connects s to a socket made by ServeUnix.
func (s *socket) connectHost(target *socket, sa sockAddr) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != ssNew && s.state != ssBound {
		return errno(EISCONN)
	}
	if target.state != ssListening {
		return errno(ECONNREFUSED)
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
	guest, host := duplex.Pipe(sa.ap.String())
	s.remote, s.hostPeer = sa, true
	s.attachConn(guest)
	go serve(host)
	s.q.Notify()
	return 0
}
