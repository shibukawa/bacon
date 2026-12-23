package kernel

// NETLINK_SOCK_DIAG: the sockets of the container, as ss lists them
// (inet_diag for TCP and UDP, unix_diag), from what /proc/net shows
// (procnet.go). Without it ss falls back to /proc/net, after a warning.

import (
	"encoding/binary"
	"net/netip"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	netlinkSockDiag   = 4
	sockDiagByFamily  = 20
	inetDiagReqV2Size = 56
)

// sockDiag answers a request of NETLINK_SOCK_DIAG: a dump of the sockets of
// a family and protocol in the states asked for.
func (nl *netlinkSock) sockDiag(t *Thread, m []byte) []byte {
	le := binary.LittleEndian
	typ, flags, seq := le.Uint16(m[4:]), le.Uint16(m[6:]), le.Uint32(m[8:])
	body := m[16:]
	if typ != sockDiagByFamily || len(body) < 1 {
		return nl.nlError(m, EINVAL)
	}
	if flags&nlmFDump != nlmFDump {
		return nl.nlError(m, EOPNOTSUPP) // one socket by its id: ss dumps
	}
	var out []byte
	done := func() []byte {
		return append(out, nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))...)
	}
	family := int(body[0])
	if family == AF_UNIX {
		if len(body) < 24 {
			return nl.nlError(m, EINVAL)
		}
		states := le.Uint32(body[4:])
		for _, i := range t.P.k.sockets() {
			if i.family != AF_UNIX {
				continue
			}
			st := unixDiagState(i)
			if states&(1<<st) == 0 {
				continue
			}
			p := make([]byte, 16)
			p[0], p[1], p[2] = AF_UNIX, byte(i.typ), byte(st)
			le.PutUint32(p[4:], uint32(i.ino))
			le.PutUint64(p[8:], i.ino)
			if i.local.path != "" {
				p = append(p, rtattr(0, []byte(i.local.path))...) // UNIX_DIAG_NAME
			}
			rq := make([]byte, 8)
			le.PutUint32(rq[0:], uint32(i.rx))
			le.PutUint32(rq[4:], uint32(i.tx))
			p = append(p, rtattr(4, rq)...) // UNIX_DIAG_RQLEN
			out = append(out, nlmsg(sockDiagByFamily, nlmFMulti, seq, nl.pid, p)...)
		}
		return done()
	}
	if family != AF_INET && family != AF_INET6 || len(body) < inetDiagReqV2Size {
		return nl.nlError(m, EINVAL)
	}
	proto, states := int(body[1]), le.Uint32(body[4:])
	sockTyp := SOCK_STREAM
	switch proto {
	case 6: // TCP
	case 17: // UDP
		sockTyp = SOCK_DGRAM
	default:
		return done()
	}
	for _, i := range t.P.k.sockets() {
		if i.family != family || i.typ != sockTyp {
			continue
		}
		st := i.tcpState()
		if st == 7 && (sockTyp == SOCK_STREAM || !i.local.ap.IsValid()) {
			continue // as /proc/net: those of Linux's hash tables
		}
		if states&(1<<st) == 0 {
			continue
		}
		p := make([]byte, 72)
		p[0], p[1] = byte(family), byte(st)
		putSockID(p[4:52], family, i.local.ap, i.remote.ap)
		le.PutUint32(p[56:], uint32(i.rx))
		le.PutUint32(p[60:], uint32(i.tx))
		le.PutUint32(p[64:], i.uid)
		le.PutUint32(p[68:], uint32(i.ino))
		out = append(out, nlmsg(sockDiagByFamily, nlmFMulti, seq, nl.pid, p)...)
	}
	return done()
}

// putSockID writes inet_diag_sockid: the ports and addresses in network
// order, no interface, and the inode as the cookie.
func putSockID(b []byte, family int, local, remote netip.AddrPort) {
	be := binary.BigEndian
	be.PutUint16(b[0:], local.Port())
	be.PutUint16(b[2:], remote.Port())
	put := func(at []byte, a netip.Addr) {
		if family == AF_INET {
			if a = a.Unmap(); a.Is4() {
				v := a.As4()
				copy(at, v[:])
			}
			return
		}
		if a.IsValid() && !(a.Is4() && a.IsUnspecified()) {
			v := a.As16()
			copy(at, v[:])
		}
	}
	put(b[4:20], local.Addr())
	put(b[20:36], remote.Addr())
}

// unixDiagState is the TCP-like state that unix_diag gives a Unix socket.
func unixDiagState(i sockInfo) int {
	switch i.state {
	case ssListening:
		return 10 // TCP_LISTEN
	case ssConnecting:
		return 2 // TCP_SYN_SENT
	case ssConnected:
		return 1 // TCP_ESTABLISHED
	}
	return 7 // TCP_CLOSE
}
