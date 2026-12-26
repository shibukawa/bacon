package kernel

// AF_VSOCK, as a virtual machine's guest has it: stream sockets that connect
// to the host (VMADDR_CID_HOST), whose ports host code serves (ServeVsock).
// The Android Emulator's HALs reach the emulator so (its qemu pipes, on port
// 5000); bacon is that emulator. Only Android containers have the family.
// There is no other machine: a socket connects to the host or to nothing.
// One can listen, as Cuttlefish's daemons do for its host (adb's proxy),
// and nobody connects.

import (
	"encoding/binary"
	"fmt"
	"net"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	AF_VSOCK = 40

	vmaddrCIDHost = 2
	// vsockGuestCID is the container's own CID, as the emulator's first
	// guest has (IOCTL_VM_SOCKETS_GET_LOCAL_CID, getsockname).
	vsockGuestCID = 3
)

// ServeVsock serves a port of the host: serve runs for every connection to
// it and owns it.
func (k *Kernel) ServeVsock(port uint32, serve func(net.Conn)) {
	k.vsockMu.Lock()
	defer k.vsockMu.Unlock()
	if k.vsock == nil {
		k.vsock = map[uint32]func(net.Conn){}
	}
	k.vsock[port] = serve
}

func (k *Kernel) vsockServe(port uint32) func(net.Conn) {
	k.vsockMu.Lock()
	defer k.vsockMu.Unlock()
	return k.vsock[port]
}

// parseVsockAddr reads a struct sockaddr_vm: family, reserved, port, cid.
func parseVsockAddr(b []byte, sa *sockAddr) error {
	if len(b) < 12 {
		return EINVAL
	}
	sa.port = binary.LittleEndian.Uint32(b[4:])
	sa.cid = binary.LittleEndian.Uint32(b[8:])
	return nil
}

func encodeVsockAddr(sa sockAddr) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint16(b, AF_VSOCK)
	binary.LittleEndian.PutUint32(b[4:], sa.port)
	binary.LittleEndian.PutUint32(b[8:], sa.cid)
	return b
}

func (t *Thread) newVsock(typ, flags int) uint64 {
	if !t.P.k.Android {
		t.P.k.Unsupported("socket family " + itoa(AF_VSOCK))
		return errno(EAFNOSUPPORT)
	}
	if typ != SOCK_STREAM {
		return errno(EPROTONOSUPPORT)
	}
	s := t.newSocket(AF_VSOCK, typ, 0)
	s.local = sockAddr{family: AF_VSOCK, cid: vsockGuestCID}
	return t.installSocket(s, flags)
}

// connectVsock connects s to the host's port, if host code serves it. A
// port without one resets the connection, as a host that does not listen.
func (t *Thread) connectVsock(s *socket, sa sockAddr) uint64 {
	if sa.family != AF_VSOCK {
		return errno(EAFNOSUPPORT)
	}
	serve := t.P.k.vsockServe(sa.port)
	if sa.cid != vmaddrCIDHost || serve == nil {
		return errno(ECONNRESET)
	}
	target := &socket{k: t.P.k, family: AF_VSOCK, typ: SOCK_STREAM, state: ssListening, hostServe: serve}
	sa.path = fmt.Sprintf("vsock:%d:%d", sa.cid, sa.port)
	return s.connectHost(target, sa)
}

// bindVsock gives s a port of the container's CID.
func bindVsock(s *socket, sa sockAddr) uint64 {
	if sa.family != AF_VSOCK {
		return errno(EAFNOSUPPORT)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != ssNew {
		return errno(EINVAL)
	}
	s.local = sockAddr{family: AF_VSOCK, cid: vsockGuestCID, port: sa.port}
	s.state = ssBound
	return 0
}

// listenVsock makes s listen: no connection comes.
func listenVsock(s *socket) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case ssNew, ssBound, ssListening:
		s.state = ssListening
		return 0
	}
	return errno(EINVAL)
}
