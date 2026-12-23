package kernel

// The error queue of a socket (IP_RECVERR, read with MSG_ERRQUEUE): ICMP
// errors about what the socket sent, as traceroute, tracepath and ping read
// them. The host does not tell its sockets about ICMP errors in a way that
// works everywhere, so the kernel finds them out by probing with echo
// requests (hostEcho) of the same TTL, and queues what comes back.

import (
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// sockErr is an error of the queue: the data sent, its destination
// (msg_name) and the control message (sock_extended_err and the offender).
type sockErr struct {
	data []byte
	dst  []byte
	cmsg []byte
}

const (
	ipRecvErr   = 11 // IP_RECVERR
	ipv6RecvErr = 25 // IPV6_RECVERR
	ipTTL       = 2  // IP_TTL
	ipv6Hops    = 16 // IPV6_UNICAST_HOPS
)

// icmpErrFor makes the control message of an ICMP error (r, not a reply)
// about a packet of family v6 or not.
func icmpErrFor(v6 bool, r echoResult) []byte {
	le := binary.LittleEndian
	var errno Errno
	origin, typ, code := byte(2), byte(11), byte(0) // SO_EE_ORIGIN_ICMP, time exceeded
	if v6 {
		origin, typ = 3, 3
	}
	switch r.kind {
	case echoTimeExceeded:
		errno = EHOSTUNREACH
	case echoUnreachable, echoReply:
		code = r.code
		typ = 3
		if r.kind == echoReply {
			code = 3 // the destination itself: its port, as a closed one says
		}
		switch code {
		case 0:
			errno = ENETUNREACH
		case 3:
			errno = ECONNREFUSED
		default:
			errno = EHOSTUNREACH
		}
		if v6 {
			typ, code = 1, map[byte]byte{0: 0, 1: 3, 3: 4}[code] // ICMPv6's codes
		}
	}
	ee := make([]byte, 16)
	le.PutUint32(ee[0:], uint32(errno))
	ee[4], ee[5], ee[6] = origin, typ, code
	family := AF_INET
	if v6 {
		family = AF_INET6
	}
	ee = append(ee, encodeSockaddr(family, netip.AddrPortFrom(r.from, 0), "")...)
	level, name := uint32(solIP), uint32(ipRecvErr)
	if v6 {
		level, name = solIPv6, ipv6RecvErr
	}
	return cmsg(level, name, ee)
}

// cmsg is a control message, padded.
func cmsg(level, typ uint32, data []byte) []byte {
	le := binary.LittleEndian
	m := make([]byte, 16, 16+len(data)+8)
	le.PutUint64(m[0:], uint64(16+len(data)))
	le.PutUint32(m[8:], level)
	le.PutUint32(m[12:], typ)
	m = append(m, data...)
	for len(m)%8 != 0 {
		m = append(m, 0)
	}
	return m
}

// probeUDP finds out what a datagram of s to dst with a TTL of ttl meets on
// its way: a router where the TTL runs out, or the destination (whose port,
// for a traceroute, is closed). It queues that as an error of s.
func (s *socket) probeUDP(dst netip.AddrPort, data []byte, ttl int) {
	a := dst.Addr().Unmap()
	r := hostEcho(echoProbe{dst: a, id: uint16(rand.N(65536)), seq: uint16(rand.N(65536)),
		data: []byte("bacon"), ttl: ttl, timeout: 3 * time.Second})
	if r.kind == echoNone {
		return
	}
	if r.kind == echoReply && s.k.echoesHere(a) {
		r.from = a
	}
	v6 := !a.Is4()
	e := sockErr{
		data: append([]byte(nil), data...),
		dst:  encodeSockaddr(s.family, dst, ""),
		cmsg: icmpErrFor(v6, r),
	}
	s.mu.Lock()
	if s.opt(solIP, ipRecvErr) != 0 || s.opt(solIPv6, ipv6RecvErr) != 0 {
		if len(s.errq) < 16 {
			s.errq = append(s.errq, e)
		}
	}
	src := s.local.ap.Port()
	s.mu.Unlock()
	s.q.Notify()
	// And to the raw ICMP sockets, with the datagram's UDP header (BusyBox's
	// traceroute matches its ports).
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:], src)
	binary.BigEndian.PutUint16(udp[2:], dst.Port())
	binary.BigEndian.PutUint16(udp[4:], uint16(8+len(data)))
	s.k.toRawICMP(v6, r, a, 17, udp)
}

// pmtuError is EMSGSIZE for a datagram of s too big for the link when s
// asked not to fragment (IP_MTU_DISCOVER: do or probe): the error queue
// says the MTU, as tracepath finds it. Called with s.mu held.
func (s *socket) pmtuError(dst netip.AddrPort, size int) bool {
	const mtu = 1500
	v4 := dst.Addr().Unmap().Is4()
	pmtu, hdr, recvErr := s.opt(solIP, 10), 28, s.opt(solIP, ipRecvErr) != 0 // IP_MTU_DISCOVER
	if !v4 {
		pmtu, hdr, recvErr = s.opt(solIPv6, 23), 48, s.opt(solIPv6, ipv6RecvErr) != 0
	}
	if pmtu != 2 && pmtu != 3 || size+hdr <= mtu {
		return false
	}
	if recvErr && len(s.errq) < 16 {
		ee := make([]byte, 16, 32)
		binary.LittleEndian.PutUint32(ee[0:], uint32(EMSGSIZE))
		ee[4] = 1 // SO_EE_ORIGIN_LOCAL
		binary.LittleEndian.PutUint32(ee[8:], mtu)
		ee = append(ee, make([]byte, 16)...) // no offender
		level, name := uint32(solIP), uint32(ipRecvErr)
		if !v4 {
			level, name = solIPv6, ipv6RecvErr
		}
		s.errq = append(s.errq, sockErr{dst: encodeSockaddr(s.family, dst, ""), cmsg: cmsg(level, name, ee)})
	}
	return true
}

// probeTTL is the TTL of datagrams of s whose errors a program waits for
// (a traceroute's): one set on the socket that asked for its errors, or
// with a raw ICMP socket to read them. 0 for others. Called with s.mu held.
func (s *socket) probeTTL(dst netip.Addr) int {
	s.k.icmpRawMu.Lock()
	raw := len(s.k.icmpRaw) > 0
	s.k.icmpRawMu.Unlock()
	if dst.Unmap().Is4() {
		if s.opt(solIP, ipRecvErr) == 0 && !raw {
			return 0
		}
		if _, set := s.opts[[2]int{solIP, ipTTL}]; set {
			return s.opt(solIP, ipTTL)
		}
		return 0
	}
	if s.opt(solIPv6, ipv6RecvErr) == 0 && !raw {
		return 0
	}
	if _, set := s.opts[[2]int{solIPv6, ipv6Hops}]; set {
		return s.opt(solIPv6, ipv6Hops)
	}
	return 0
}

// recvErr reads the first error of s's queue (recvmsg with MSG_ERRQUEUE).
func (t *Thread) recvErr(q *[]sockErr, lock func(), unlock func(), msg uint64) uint64 {
	var h [56]byte
	if t.P.MM.CopyIn(msg, h[:]) != nil {
		return errno(EFAULT)
	}
	lock()
	if len(*q) == 0 {
		unlock()
		return errno(EAGAIN)
	}
	e := (*q)[0]
	*q = (*q)[1:]
	unlock()
	le := binary.LittleEndian
	vec, err := t.readIovec(le.Uint64(h[16:]), int(le.Uint64(h[24:])))
	if err != nil {
		return errno(err)
	}
	rest, n := e.data, uint64(0)
	for _, v := range vec {
		k := min(uint64(len(rest)), v[1])
		if t.P.MM.CopyOut(v[0], rest[:k]) != nil {
			return errno(EFAULT)
		}
		rest, n = rest[k:], n+k
	}
	flags := uint32(MSG_ERRQUEUE)
	if len(rest) > 0 {
		flags |= MSG_TRUNC
	}
	if name, nl := le.Uint64(h[0:]), le.Uint32(h[8:]); name != 0 {
		t.P.MM.CopyOut(name, e.dst[:min(int(nl), len(e.dst))])
		le.PutUint32(h[8:], uint32(len(e.dst)))
	}
	c := e.cmsg
	if ctl, clen := le.Uint64(h[32:]), le.Uint64(h[40:]); ctl != 0 && uint64(len(c)) <= clen {
		t.P.MM.CopyOut(ctl, c)
	} else {
		c, flags = nil, flags|8 // MSG_CTRUNC
	}
	le.PutUint64(h[40:], uint64(len(c)))
	le.PutUint32(h[48:], flags)
	t.P.MM.CopyOut(msg, h[:])
	return n
}
