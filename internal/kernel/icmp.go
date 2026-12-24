package kernel

// ICMP sockets: Linux's ping sockets (SOCK_DGRAM, IPPROTO_ICMP or
// IPPROTO_ICMPV6) and raw ICMP sockets (CAP_NET_RAW), for ping. Each echo
// request the guest sends is sent again from the host (hostEcho), and its
// reply comes back to the socket; other ICMP messages go nowhere, as the
// guest's other traffic leaves through the host's sockets. A ping socket
// has an identifier of its own, as Linux gives it the socket's port; a raw
// one keeps the guest's, and its replies carry an IPv4 header.

import (
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	ipprotoICMP   = 1
	ipprotoICMPv6 = 58
	echoTimeout   = 10 * time.Second
)

type icmpPacket struct {
	from netip.Addr
	data []byte // the ICMP message; for raw IPv4 sockets with its IP header
	ttl  int
	at   time.Time
}

type icmpSock struct {
	fileBase
	k      *Kernel
	family int
	raw    bool
	mu     sync.Mutex
	id     uint16     // a ping socket's: its "port"
	peer   netip.Addr // connected
	rx     []icmpPacket
	q      WaitQueue
	closed bool
	// Control messages asked for: IP_RECVTTL, IPV6_RECVHOPLIMIT,
	// SO_TIMESTAMP; errors asked for (IP_RECVERR) and their queue.
	recvTTL, recvHops, stamp, recvErr bool
	ttl                               int // IP_TTL, IPV6_UNICAST_HOPS; 0: the host's
	errq                              []sockErr
	pendErr                           Errno         // of the last error queued, for the next receive
	rcvTimeo                          time.Duration // SO_RCVTIMEO
}

// setsockopt keeps the options that ask for control messages.
func (s *icmpSock) setsockopt(level, name int, v []byte) {
	on := len(v) >= 4 && binary.LittleEndian.Uint32(v) != 0
	s.mu.Lock()
	defer s.mu.Unlock()
	switch [2]int{level, name} {
	case [2]int{solIP, 12}: // IP_RECVTTL
		s.recvTTL = on
	case [2]int{solIPv6, 51}: // IPV6_RECVHOPLIMIT
		s.recvHops = on
	case [2]int{SOL_SOCKET, 29}: // SO_TIMESTAMP
		s.stamp = on
	case [2]int{solIP, ipRecvErr}, [2]int{solIPv6, ipv6RecvErr}:
		s.recvErr = on
	case [2]int{SOL_SOCKET, SO_RCVTIMEO}, [2]int{SOL_SOCKET, SO_RCVTIMEO_NEW}:
		if len(v) >= 16 {
			le := binary.LittleEndian
			s.rcvTimeo = time.Duration(int64(le.Uint64(v)))*time.Second + time.Duration(int64(le.Uint64(v[8:])))*time.Microsecond
		}
	case [2]int{solIP, ipTTL}, [2]int{solIPv6, ipv6Hops}:
		if len(v) >= 4 {
			s.ttl = int(int32(binary.LittleEndian.Uint32(v)))
		} else if len(v) > 0 {
			s.ttl = int(v[0])
		}
		if s.ttl < 0 || s.ttl > 255 {
			s.ttl = 0
		}
	}
}

// control is the control messages of p that the socket asked for.
func (s *icmpSock) control(p icmpPacket) []byte {
	le := binary.LittleEndian
	var c []byte
	add := func(level, typ uint32, data []byte) {
		m := make([]byte, 16, 16+len(data)+8)
		le.PutUint64(m[0:], uint64(16+len(data)))
		le.PutUint32(m[8:], level)
		le.PutUint32(m[12:], typ)
		m = append(m, data...)
		for len(m)%8 != 0 {
			m = append(m, 0)
		}
		c = append(c, m...)
	}
	s.mu.Lock()
	ttl, hops, stamp := s.recvTTL, s.recvHops, s.stamp
	s.mu.Unlock()
	if stamp {
		tv := le.AppendUint64(le.AppendUint64(nil, uint64(p.at.Unix())), uint64(p.at.Nanosecond()/1000))
		add(SOL_SOCKET, 29, tv) // SCM_TIMESTAMP
	}
	if ttl && s.family == AF_INET {
		add(solIP, 2, le.AppendUint32(nil, uint32(p.ttl))) // IP_TTL
	}
	if hops && s.family == AF_INET6 {
		add(solIPv6, 52, le.AppendUint32(nil, uint32(p.ttl))) // IPV6_HOPLIMIT
	}
	return c
}

func (t *Thread) newICMPSock(family, typ, flags int) uint64 {
	raw := typ == SOCK_RAW
	if raw && !t.capable(capNetRaw) {
		return errno(EPERM)
	}
	s := &icmpSock{k: t.P.k, family: family, raw: raw}
	if raw {
		k := t.P.k
		k.icmpRawMu.Lock()
		if k.icmpRaw == nil {
			k.icmpRaw = map[*icmpSock]struct{}{}
		}
		k.icmpRaw[s] = struct{}{}
		k.icmpRawMu.Unlock()
	}
	f := NewFile(s, nil, O_RDWR|flags&O_NONBLOCK, "socket:[icmp]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

func (t *Thread) icmpFile(fd int) (*icmpSock, bool) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, false
	}
	defer f.DecRef()
	s, ok := f.Ops.(*icmpSock)
	return s, ok
}

func (s *icmpSock) Release() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.raw {
		s.k.icmpRawMu.Lock()
		delete(s.k.icmpRaw, s)
		s.k.icmpRawMu.Unlock()
	}
}

func (s *icmpSock) Queue() *WaitQueue { return &s.q }

func (s *icmpSock) Readiness(mask uint32) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := uint32(POLLOUT)
	if len(s.rx) > 0 {
		r |= POLLIN
	}
	if len(s.errq) > 0 {
		r |= POLLERR
	}
	return r & (mask | POLLERR)
}

func (s *icmpSock) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFSOCK | 0o777, Nlink: 1, Blksize: 4096}, nil
}

func (s *icmpSock) sockInfo() (int, int, int) { return s.family, s.sockType(), s.proto() }

func (s *icmpSock) sockType() int {
	if s.raw {
		return SOCK_RAW
	}
	return SOCK_DGRAM
}

func (s *icmpSock) proto() int {
	if s.family == AF_INET6 {
		return ipprotoICMPv6
	}
	return ipprotoICMP
}

// ensureID gives a ping socket its identifier.
func (s *icmpSock) ensureID() uint16 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.id == 0 {
		s.id = uint16(1 + rand.N(65534))
	}
	return s.id
}

func (s *icmpSock) bind(t *Thread, addr, alen uint64) uint64 {
	sa, err := t.readSockaddr(addr, alen)
	if err != nil {
		return errno(err)
	}
	if !s.raw && sa.ap.Port() != 0 {
		s.mu.Lock()
		s.id = sa.ap.Port()
		s.mu.Unlock()
	}
	return 0
}

func (s *icmpSock) connect(t *Thread, addr, alen uint64) uint64 {
	sa, err := t.readSockaddr(addr, alen)
	if err != nil {
		return errno(err)
	}
	s.mu.Lock()
	s.peer = sa.ap.Addr().Unmap()
	s.mu.Unlock()
	return 0
}

func (s *icmpSock) getsockname(t *Thread, addr, lenp uint64) uint64 {
	var id uint16
	if !s.raw {
		id = s.ensureID()
	}
	local := netip.IPv4Unspecified()
	if s.family == AF_INET6 {
		local = netip.IPv6Unspecified()
	}
	return errno(t.writeSockaddr(addr, lenp, encodeSockaddr(s.family, netip.AddrPortFrom(local, id), "")))
}

// send takes an ICMP message for dst (the connected peer if invalid).
func (s *icmpSock) send(t *Thread, msg []byte, dst netip.Addr) uint64 {
	s.mu.Lock()
	if !dst.IsValid() {
		dst = s.peer
	}
	s.mu.Unlock()
	if !dst.IsValid() {
		return errno(EDESTADDRREQ)
	}
	echo, reply := byte(8), byte(0)
	if s.family == AF_INET6 {
		echo, reply = 128, 129
	}
	if len(msg) < 8 || msg[0] != echo {
		return uint64(len(msg)) // only echo requests leave
	}
	id := binary.BigEndian.Uint16(msg[4:])
	if !s.raw {
		id = s.ensureID()
	}
	seq := binary.BigEndian.Uint16(msg[6:])
	data := append([]byte(nil), msg[8:]...)
	s.mu.Lock()
	hops := s.ttl
	s.mu.Unlock()
	orig := append([]byte(nil), msg...)
	binary.BigEndian.PutUint16(orig[4:], id)
	go func() {
		r := echoResult{kind: echoReply, from: dst, data: data, ttl: 64}
		if !s.k.echoesHere(dst) {
			r = hostEcho(echoProbe{dst: dst, id: id, seq: seq, data: data, ttl: hops, timeout: echoTimeout})
		}
		switch r.kind {
		case echoNone:
			return
		case echoTimeExceeded, echoUnreachable:
			s.icmpError(dst, orig, r)
			return
		}
		got, ttl := r.data, r.ttl
		m := make([]byte, 8, 8+len(got))
		m[0] = reply
		binary.BigEndian.PutUint16(m[4:], id)
		binary.BigEndian.PutUint16(m[6:], seq)
		m = append(m, got...)
		if s.family == AF_INET {
			binary.BigEndian.PutUint16(m[2:], ipChecksum(m))
		} else {
			binary.BigEndian.PutUint16(m[2:], icmpv6Checksum(dst, s.k.localAddr(AF_INET6), m))
		}
		if s.raw && s.family == AF_INET {
			m = append(ipv4Header(dst, s.k.localAddr(AF_INET), ipprotoICMP, ttl, len(m)), m...)
		}
		s.mu.Lock()
		if s.closed || len(s.rx) >= 64 {
			s.mu.Unlock()
			return
		}
		s.rx = append(s.rx, icmpPacket{from: dst, data: m, ttl: ttl, at: time.Now()})
		s.mu.Unlock()
		s.q.Notify()
	}()
	return uint64(len(msg))
}

// icmpError passes on an ICMP error about the echo request orig to dst: to
// the error queue of the socket if it asked for errors, and to the raw ICMP
// sockets as it came (with an IPv4 header).
func (s *icmpSock) icmpError(dst netip.Addr, orig []byte, r echoResult) {
	v6 := s.family == AF_INET6
	s.mu.Lock()
	if s.recvErr && len(s.errq) < 16 {
		c := icmpErrFor(v6, r)
		s.errq = append(s.errq, sockErr{data: orig, dst: encodeSockaddr(s.family, netip.AddrPortFrom(dst, 0), ""), cmsg: c})
		s.pendErr = Errno(binary.LittleEndian.Uint32(c[16:]))
	}
	s.mu.Unlock()
	s.q.Notify()
	proto := byte(ipprotoICMP)
	if v6 {
		proto = ipprotoICMPv6
	}
	s.k.toRawICMP(v6, r, dst, proto, orig)
}

// toRawICMP gives the raw ICMP sockets of a family the ICMP error r about a
// packet to dst of protocol proto that began with orig (its first 8 bytes
// go in the error, after its IP header).
func (k *Kernel) toRawICMP(v6 bool, r echoResult, dst netip.Addr, proto byte, orig []byte) {
	family := AF_INET
	if v6 {
		family = AF_INET6
	}
	k.icmpRawMu.Lock()
	var to []*icmpSock
	for s := range k.icmpRaw {
		if s.family == family {
			to = append(to, s)
		}
	}
	k.icmpRawMu.Unlock()
	if len(to) == 0 {
		return
	}
	local := k.localAddr(family)
	typ, code := byte(11), byte(0)
	if r.kind == echoUnreachable || r.kind == echoReply {
		typ, code = 3, r.code
		if r.kind == echoReply {
			code = 3 // the destination: a closed port
		}
	}
	if v6 {
		typ = map[byte]byte{11: 3, 3: 1}[typ]
		if typ == 1 {
			code = map[byte]byte{0: 0, 1: 3, 3: 4}[code]
		}
	}
	first := orig[:min(8, len(orig))]
	var inner []byte
	if v6 {
		inner = make([]byte, 40)
		inner[0] = 0x60
		binary.BigEndian.PutUint16(inner[4:], uint16(len(orig)))
		inner[6], inner[7] = proto, 1
		a, b := local.As16(), dst.As16()
		copy(inner[8:], a[:])
		copy(inner[24:], b[:])
	} else {
		inner = ipv4Header(local, dst, proto, 1, len(orig))
	}
	m := append([]byte{typ, code, 0, 0, 0, 0, 0, 0}, append(inner, first...)...)
	if v6 {
		binary.BigEndian.PutUint16(m[2:], icmpv6Checksum(r.from, local, m))
	} else {
		binary.BigEndian.PutUint16(m[2:], ipChecksum(m))
		m = append(ipv4Header(r.from, local, ipprotoICMP, 64, len(m)), m...)
	}
	for _, s := range to {
		s.mu.Lock()
		if !s.closed && len(s.rx) < 64 {
			s.rx = append(s.rx, icmpPacket{from: r.from, data: m, ttl: 64, at: time.Now()})
		}
		s.mu.Unlock()
		s.q.Notify()
	}
}

// echoesHere reports whether the kernel answers pings to a itself: its
// loopback, the container's addresses and the gateway, which the host
// would not answer for (the host has other addresses).
func (k *Kernel) echoesHere(a netip.Addr) bool {
	if a.IsLoopback() {
		return true
	}
	for _, i := range k.interfaces() {
		if i.addr == a {
			return true
		}
	}
	n := k.net()
	n.mu.Lock()
	defer n.mu.Unlock()
	return a == n.Gateway || a == n.LinkDNS
}

// localAddr is the container's address of a family, for the headers of
// replies.
func (k *Kernel) localAddr(family int) netip.Addr {
	for _, i := range k.interfaces() {
		if i.name != "lo" && i.addr.IsValid() && (family == AF_INET) == i.addr.Is4() {
			return i.addr
		}
	}
	if family == AF_INET {
		return netip.IPv4Unspecified()
	}
	return netip.IPv6Unspecified()
}

func ipv4Header(src, dst netip.Addr, proto byte, ttl, payload int) []byte {
	h := make([]byte, 20)
	h[0], h[8], h[9] = 0x45, byte(ttl), proto
	binary.BigEndian.PutUint16(h[2:], uint16(20+payload))
	s, d := src.As4(), dst.As4()
	copy(h[12:], s[:])
	copy(h[16:], d[:])
	binary.BigEndian.PutUint16(h[10:], ipChecksum(h))
	return h
}

// icmpv6Checksum is that of an ICMPv6 message m (its checksum 0) from src
// to dst, over the pseudo-header.
func icmpv6Checksum(src, dst netip.Addr, m []byte) uint16 {
	var p []byte
	a, b := src.As16(), dst.As16()
	p = append(append(p, a[:]...), b[:]...)
	p = binary.BigEndian.AppendUint32(p, uint32(len(m)))
	p = append(p, 0, 0, 0, ipprotoICMPv6)
	p = append(p, m...)
	if len(p)%2 == 1 {
		p = append(p, 0)
	}
	return ipChecksum(p)
}

// next takes the next reply, waiting unless nonblock.
func (s *icmpSock) next(t *Thread, peek, nonblock bool) (icmpPacket, error) {
	var ch chan struct{}
	var end time.Time
	for {
		s.mu.Lock()
		if e := s.pendErr; e != 0 {
			// An error queued since: the next receive says so once, as
			// Linux's sk_err.
			s.pendErr = 0
			s.mu.Unlock()
			return icmpPacket{}, e
		}
		timeo := s.rcvTimeo
		if len(s.rx) > 0 {
			p := s.rx[0]
			if !peek {
				s.rx = s.rx[1:]
			}
			s.mu.Unlock()
			return p, nil
		}
		s.mu.Unlock()
		if nonblock {
			return icmpPacket{}, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			s.q.Subscribe(ch)
			defer s.q.Unsubscribe(ch)
			continue
		}
		wait := time.Duration(-1)
		if timeo > 0 {
			if end.IsZero() {
				end = time.Now().Add(timeo)
			}
			if wait = time.Until(end); wait <= 0 {
				return icmpPacket{}, EAGAIN // SO_RCVTIMEO
			}
		}
		switch err := t.Block(ch, wait); err {
		case EINTR:
			if timeo > 0 {
				return icmpPacket{}, EINTR
			}
			return icmpPacket{}, ERESTARTSYS
		case ETIMEDOUT:
			return icmpPacket{}, EAGAIN
		}
	}
}

func (s *icmpSock) Read(t *Thread, f *File, b []byte) (int, error) {
	p, err := s.next(t, false, f.NonBlock())
	if err != nil {
		return 0, err
	}
	return copy(b, p.data), nil
}

func (s *icmpSock) Write(t *Thread, f *File, b []byte) (int, error) {
	if r := s.send(t, b, netip.Addr{}); int64(r) < 0 {
		return 0, Errno(-int64(r))
	}
	return len(b), nil
}

func (s *icmpSock) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	if cmd == 0x541b { // FIONREAD
		s.mu.Lock()
		n := 0
		if len(s.rx) > 0 {
			n = len(s.rx[0].data)
		}
		s.mu.Unlock()
		return 0, t.P.MM.CopyOut(arg, binary.LittleEndian.AppendUint32(nil, uint32(n)))
	}
	return t.ifIoctl(cmd, arg)
}

func (s *icmpSock) dst(t *Thread, addr, alen uint64) (netip.Addr, error) {
	if addr == 0 || alen == 0 {
		return netip.Addr{}, nil
	}
	sa, err := t.readSockaddr(addr, alen)
	if err != nil {
		return netip.Addr{}, err
	}
	return sa.ap.Addr().Unmap(), nil
}

func (s *icmpSock) sendto(t *Thread, buf, length, addr, alen uint64) uint64 {
	b := make([]byte, min(length, 1<<16))
	if t.P.MM.CopyIn(buf, b) != nil {
		return errno(EFAULT)
	}
	dst, err := s.dst(t, addr, alen)
	if err != nil {
		return errno(err)
	}
	return s.send(t, b, dst)
}

func (s *icmpSock) fromAddr(p icmpPacket) []byte {
	return encodeSockaddr(s.family, netip.AddrPortFrom(p.from, 0), "")
}

func (s *icmpSock) recvfrom(t *Thread, buf, length, addr, lenp uint64, flags int, nonblock bool) uint64 {
	if flags&MSG_ERRQUEUE != 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		if len(s.errq) == 0 {
			return errno(EAGAIN)
		}
		e := s.errq[0]
		s.errq = s.errq[1:]
		n := min(uint64(len(e.data)), length)
		t.P.MM.CopyOut(buf, e.data[:n])
		return n
	}
	p, err := s.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	n := min(uint64(len(p.data)), length)
	if t.P.MM.CopyOut(buf, p.data[:n]) != nil {
		return errno(EFAULT)
	}
	if addr != 0 {
		t.writeSockaddr(addr, lenp, s.fromAddr(p))
	}
	if flags&MSG_TRUNC != 0 {
		return uint64(len(p.data))
	}
	return n
}

func (s *icmpSock) sendmsg(t *Thread, msg uint64) uint64 {
	var h [56]byte
	if t.P.MM.CopyIn(msg, h[:]) != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	vec, err := t.readIovec(le.Uint64(h[16:]), int(le.Uint64(h[24:])))
	if err != nil {
		return errno(err)
	}
	data, err := t.gather(vec, 1<<16)
	if err != nil {
		return errno(err)
	}
	dst, err := s.dst(t, le.Uint64(h[0:]), uint64(le.Uint32(h[8:])))
	if err != nil {
		return errno(err)
	}
	return s.send(t, data, dst)
}

func (s *icmpSock) recvmsg(t *Thread, msg uint64, flags int, nonblock bool) uint64 {
	if flags&MSG_ERRQUEUE != 0 {
		return t.recvErr(&s.errq, s.mu.Lock, s.mu.Unlock, msg)
	}
	var h [56]byte
	if t.P.MM.CopyIn(msg, h[:]) != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	vec, err := t.readIovec(le.Uint64(h[16:]), int(le.Uint64(h[24:])))
	if err != nil {
		return errno(err)
	}
	p, err := s.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	rest, n := p.data, uint64(0)
	for _, v := range vec {
		k := min(uint64(len(rest)), v[1])
		if t.P.MM.CopyOut(v[0], rest[:k]) != nil {
			return errno(EFAULT)
		}
		rest, n = rest[k:], n+k
	}
	if name := le.Uint64(h[0:]); name != 0 {
		sa := s.fromAddr(p)
		t.P.MM.CopyOut(name, sa[:min(uint64(le.Uint32(h[8:])), uint64(len(sa)))])
		le.PutUint32(h[8:], uint32(len(sa)))
	}
	c := s.control(p)
	if ctl, clen := le.Uint64(h[32:]), le.Uint64(h[40:]); ctl != 0 && len(c) > 0 {
		if uint64(len(c)) > clen {
			c = c[:0] // no room: MSG_CTRUNC, as for messages cut short
		}
		t.P.MM.CopyOut(ctl, c)
	} else {
		c = nil
	}
	le.PutUint64(h[40:], uint64(len(c)))
	mflags := uint32(0)
	if len(rest) > 0 {
		mflags |= MSG_TRUNC
	}
	le.PutUint32(h[48:], mflags)
	t.P.MM.CopyOut(msg, h[:])
	return n
}
