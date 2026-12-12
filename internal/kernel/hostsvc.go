//go:build windows

package kernel

import (
	"net"

	. "github.com/shibukawa/tct/internal/linux"
	"github.com/shibukawa/tct/internal/vfs"
)

// ServeUnix creates a unix stream socket at path that host code answers:
// serve runs for every connection and owns it.
func (k *Kernel) ServeUnix(path string, serve func(net.Conn)) error {
	w := vfs.Walker{Root: k.Root}
	dir, name, child, err := w.LookupParent(k.Root, path)
	if err != nil {
		return err
	}
	if child != nil {
		dir.RemoveChild(name)
	}
	n, err := dir.Create(name, S_IFSOCK|0o777, 0, 0)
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
	guest, host := net.Pipe()
	s.remote = sa
	s.attachConn(guest)
	go target.hostServe(host)
	return 0
}
