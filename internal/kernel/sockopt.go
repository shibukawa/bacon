package kernel

import (
	"encoding/binary"
	"hash/maphash"
	"net"
	"net/netip"
	"slices"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

const (
	SO_BROADCAST    = 6
	SO_RCVTIMEO_NEW = 66
	SO_SNDTIMEO_NEW = 67

	TCP_NODELAY   = 1
	TCP_MAXSEG    = 2
	TCP_KEEPIDLE  = 4
	TCP_KEEPINTVL = 5
	TCP_KEEPCNT   = 6
	TCP_INFO      = 11

	IP_TTL             = 2
	IP_OPTIONS         = 4
	IP_MULTICAST_IF    = 32
	IP_MULTICAST_TTL   = 33
	IP_MULTICAST_LOOP  = 34
	IP_ADD_MEMBERSHIP  = 35
	IP_DROP_MEMBERSHIP = 36
	MCAST_JOIN_GROUP   = 42
	MCAST_LEAVE_GROUP  = 45

	IPV6_UNICAST_HOPS   = 16
	IPV6_MULTICAST_HOPS = 18
	IPV6_MULTICAST_LOOP = 19
	IPV6_JOIN_GROUP     = 20
	IPV6_LEAVE_GROUP    = 21
)

// optDefaults are the values of options that nobody has set, if not 0.
var optDefaults = map[[2]int]int{
	{IPPROTO_IP, IP_TTL}:                64,
	{IPPROTO_IP, IP_MULTICAST_TTL}:      1,
	{IPPROTO_IP, IP_MULTICAST_LOOP}:     1,
	{IPPROTO_IPV6, IPV6_UNICAST_HOPS}:   64,
	{IPPROTO_IPV6, IPV6_MULTICAST_HOPS}: 1,
	{IPPROTO_IPV6, IPV6_MULTICAST_LOOP}: 1,
	{IPPROTO_TCP, TCP_MAXSEG}:           1460,
	{IPPROTO_TCP, TCP_KEEPIDLE}:         7200,
	{IPPROTO_TCP, TCP_KEEPINTVL}:        75,
	{IPPROTO_TCP, TCP_KEEPCNT}:          9,
}

// opt returns an option with an int value. Called with s.mu held.
func (s *socket) opt(level, name int) int {
	switch b := s.opts[[2]int{level, name}]; {
	case len(b) >= 4:
		return int(int32(binary.LittleEndian.Uint32(b)))
	case len(b) > 0: // IP options may be a byte
		return int(b[0])
	}
	return optDefaults[[2]int{level, name}]
}

// applyOpts sets the options that were set on the socket on its connection to
// the host. Called with s.mu held.
func (s *socket) applyOpts() {
	tc, ok := s.conn.(*net.TCPConn)
	if !ok {
		return
	}
	if _, set := s.opts[[2]int{IPPROTO_TCP, TCP_NODELAY}]; set {
		tc.SetNoDelay(s.opt(IPPROTO_TCP, TCP_NODELAY) != 0)
	}
	// Keepalive only as the guest asked: off unless SO_KEEPALIVE, unlike Go's
	// default of 15 s, which a program that does not want it would not see.
	sec := func(name int) time.Duration { return time.Duration(s.opt(IPPROTO_TCP, name)) * time.Second }
	tc.SetKeepAliveConfig(net.KeepAliveConfig{
		Enable: s.opt(SOL_SOCKET, SO_KEEPALIVE) != 0,
		Idle:   sec(TCP_KEEPIDLE), Interval: sec(TCP_KEEPINTVL), Count: s.opt(IPPROTO_TCP, TCP_KEEPCNT),
	})
	// What close of the host's socket does with what is not sent yet.
	if wait, on := s.linger(); on && wait > 0 {
		tc.SetLinger(int(wait / time.Second))
	}
}

// inheritOpts gives a socket that accept returns the options of the
// listening socket. Called with l.mu held.
func (s *socket) inheritOpts(l *socket) {
	for k, v := range l.opts {
		s.opts[k] = v
	}
	s.passCred = l.passCred
	s.rcvTimeo.Store(l.rcvTimeo.Load())
	s.sndTimeo.Store(l.sndTimeo.Load())
}

// sockInterrupted is what a socket call that a signal handler interrupted
// returns: as in Linux, one with a timeout (SO_RCVTIMEO, SO_SNDTIMEO of ns)
// fails with EINTR instead of starting again, also with SA_RESTART.
func sockInterrupted(ns int64) Errno {
	if ns > 0 {
		return EINTR
	}
	return ERESTARTSYS
}

// sockTimeout is the time that Block may take by an SO_RCVTIMEO or
// SO_SNDTIMEO of ns.
func sockTimeout(ns int64) time.Duration {
	if ns <= 0 {
		return -1
	}
	return time.Duration(ns)
}

// linger returns what close does with data that is not sent yet: nothing
// special, drop it (wait 0), or wait for it. Called with s.mu held.
func (s *socket) linger() (wait time.Duration, on bool) {
	b := s.opts[[2]int{SOL_SOCKET, SO_LINGER}]
	if len(b) < 8 || binary.LittleEndian.Uint32(b) == 0 {
		return 0, false
	}
	return time.Duration(int32(binary.LittleEndian.Uint32(b[4:]))) * time.Second, true
}

// lingerClose is close of the last descriptor of s with SO_LINGER on and a
// time, as on Linux: it waits until the data is sent, the host's socket's
// queue included (hostUnsent), until the time is up or a signal comes. A
// non-blocking socket does not wait. Release then waits no more; a socket
// released otherwise (the process exits) waits there, until the data is
// handed to the host.
func (t *Thread) lingerClose(s *socket, nonblock bool) {
	s.mu.Lock()
	wait, on := s.linger()
	if !on || wait <= 0 || s.state != ssConnected || s.conn == nil || !s.stream() || s.family == AF_UNIX {
		s.mu.Unlock()
		return
	}
	s.lingered = true
	conn := s.conn
	s.mu.Unlock()
	if nonblock {
		return
	}
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	end := time.Now().Add(wait)
	for {
		s.mu.Lock()
		pending, failed := s.txLen > 0, s.soErr != 0
		s.mu.Unlock()
		if failed {
			return
		}
		if !pending {
			if n, ok := hostUnsent(conn); !ok || n == 0 {
				return
			}
		}
		left := time.Until(end)
		if left <= 0 {
			return
		}
		if err := t.Block(ch, min(left, 2*time.Millisecond)); err == EINTR {
			return
		}
	}
}

func (t *Thread) sysSetsockopt(fd, level, name int, val, vlen uint64) uint64 {
	if level == IPPROTO_TCP && name == netdSockoptMagic && t.P.k.Android && t.P.k.bpfAttachedType(bpfCgroupSetsockopt) {
		if s, f, err := t.sockFile(fd); err == nil {
			defer f.DecRef()
			if s.typ == SOCK_STREAM && (s.proto == 0 || s.proto == IPPROTO_TCP) {
				return t.netdSetsockopt(s, val, vlen)
			}
		}
	}
	s, f, err := t.sockFile(fd)
	if err != nil {
		if nf, ok := t.nfFile(fd); ok {
			return nf.setsockopt(t, level, name, val, vlen)
		}
		if m, ok := t.msgFile(fd); ok {
			if s, ok := m.(*icmpSock); ok {
				b := make([]byte, min(vlen, 16))
				if t.P.MM.CopyIn(val, b) != nil {
					return errno(EFAULT)
				}
				s.setsockopt(level, name, b)
			}
			return 0 // filters, rings, TTLs, timestamps: taken
		}
		if nl, ok := t.netlinkFile(fd); ok {
			b := make([]byte, min(vlen, 256))
			if err := t.P.MM.CopyIn(val, b); err != nil {
				return errno(EFAULT)
			}
			nl.setsockopt(level, name, b)
			return 0
		}
		return errno(err)
	}
	defer f.DecRef()
	if int32(vlen) < 0 {
		return errno(EINVAL)
	}
	b := make([]byte, min(vlen, 256))
	if err := t.P.MM.CopyIn(val, b); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	s.mu.Lock()
	defer s.mu.Unlock()
	switch [2]int{level, name} {
	case [2]int{SOL_SOCKET, SO_PASSCRED}:
		if len(b) < 4 {
			return errno(EINVAL)
		}
		s.passCred = le.Uint32(b) != 0
	case [2]int{SOL_SOCKET, SO_RCVTIMEO}, [2]int{SOL_SOCKET, SO_SNDTIMEO},
		[2]int{SOL_SOCKET, SO_RCVTIMEO_NEW}, [2]int{SOL_SOCKET, SO_SNDTIMEO_NEW}:
		if len(b) < 16 {
			return errno(EINVAL)
		}
		sec, usec := int64(le.Uint64(b)), int64(le.Uint64(b[8:]))
		if usec < 0 || usec >= 1e6 {
			return errno(EDOM)
		}
		ns := int64(0)
		if sec >= 0 && sec < 1e9 {
			ns = sec*1e9 + usec*1e3
		}
		if name == SO_RCVTIMEO || name == SO_RCVTIMEO_NEW {
			s.rcvTimeo.Store(ns)
		} else {
			s.sndTimeo.Store(ns)
		}
		return 0
	case [2]int{SOL_SOCKET, SO_LINGER}:
		if len(b) < 8 {
			return errno(EINVAL)
		}
	case [2]int{SOL_SOCKET, SO_TYPE}, [2]int{SOL_SOCKET, SO_ERROR}, [2]int{SOL_SOCKET, SO_DOMAIN},
		[2]int{SOL_SOCKET, SO_PROTOCOL}, [2]int{SOL_SOCKET, SO_ACCEPTCONN}, [2]int{SOL_SOCKET, SO_PEERCRED},
		[2]int{SOL_SOCKET, SO_PEERSEC}, [2]int{SOL_SOCKET, SO_PEERGROUPS}, [2]int{SOL_SOCKET, SO_PEERPIDFD},
		[2]int{SOL_SOCKET, SO_PASSPIDFD}: // the last: messages carry no SCM_PIDFD
		return errno(ENOPROTOOPT)
	case [2]int{IPPROTO_TCP, TCP_KEEPIDLE}, [2]int{IPPROTO_TCP, TCP_KEEPINTVL}, [2]int{IPPROTO_TCP, TCP_KEEPCNT}:
		limit := uint32(32767)
		if name == TCP_KEEPCNT {
			limit = 127
		}
		if len(b) < 4 || le.Uint32(b) < 1 || le.Uint32(b) > limit {
			return errno(EINVAL)
		}
	case [2]int{IPPROTO_IP, IP_ADD_MEMBERSHIP}, [2]int{IPPROTO_IP, IP_DROP_MEMBERSHIP}:
		if len(b) < 8 {
			return errno(EINVAL)
		}
		return errno(s.membership(netip.AddrFrom4([4]byte(b)), name == IP_ADD_MEMBERSHIP))
	case [2]int{IPPROTO_IPV6, IPV6_JOIN_GROUP}, [2]int{IPPROTO_IPV6, IPV6_LEAVE_GROUP}:
		if len(b) < 20 {
			return errno(EINVAL)
		}
		return errno(s.membership(netip.AddrFrom16([16]byte(b)), name == IPV6_JOIN_GROUP))
	case [2]int{IPPROTO_IP, MCAST_JOIN_GROUP}, [2]int{IPPROTO_IP, MCAST_LEAVE_GROUP},
		[2]int{IPPROTO_IPV6, MCAST_JOIN_GROUP}, [2]int{IPPROTO_IPV6, MCAST_LEAVE_GROUP}:
		if len(b) < 8 { // struct group_req: the interface, then the address
			return errno(EINVAL)
		}
		sa, err := parseSockaddr(b[8:])
		if err != nil || !sa.ap.IsValid() {
			return errno(EINVAL)
		}
		return errno(s.membership(sa.ap.Addr(), name == MCAST_JOIN_GROUP))
	}
	s.opts[[2]int{level, name}] = b
	s.applyOpts()
	return 0
}

// membership joins or leaves a multicast group. Called with s.mu held.
func (s *socket) membership(group netip.Addr, join bool) error {
	group = group.Unmap()
	if !group.IsMulticast() || s.family == AF_UNIX {
		return EINVAL
	}
	// A TCP socket may join too, as in Linux, where it means nothing: what it
	// accepts does not inherit the groups (CVE-2017-8890, accept02).
	n := s.k.net()
	n.mu.Lock()
	defer n.mu.Unlock()
	i := slices.Index(s.groups, group)
	switch {
	case join && i >= 0:
		return EADDRINUSE
	case join:
		s.groups = append(s.groups, group)
	case i < 0:
		return EADDRNOTAVAIL
	default:
		s.groups = slices.Delete(s.groups, i, i+1)
	}
	return nil
}

func (t *Thread) sysGetsockopt(fd, level, name int, val, lenp uint64) uint64 {
	if level == SOL_SOCKET && name == netdSockoptMagic && t.P.k.Android && t.P.k.bpfAttachedType(bpfCgroupGetsockopt) {
		return t.netdSockopt(val, lenp)
	}
	if level == IPPROTO_TCP && name == netdSockoptMagic && t.P.k.Android && t.P.k.bpfAttachedType(bpfCgroupGetsockopt) {
		if s, f, err := t.sockFile(fd); err == nil {
			defer f.DecRef()
			if s.typ == SOCK_STREAM && (s.proto == 0 || s.proto == IPPROTO_TCP) {
				return t.netdGetsockopt(s, val, lenp)
			}
		}
	}
	s, f, err := t.sockFile(fd)
	if err != nil {
		if nf, ok := t.nfFile(fd); ok {
			return nf.getsockopt(t, level, name, val, lenp)
		}
		if nl, ok := t.netlinkFile(fd); ok {
			return t.netlinkGetsockopt(nl, level, name, val, lenp)
		}
		if m, ok := t.msgFile(fd); ok {
			// Answered as a netlink socket answers what was not set.
			family, typ, proto := m.sockInfo()
			nl := &netlinkSock{typ: typ, proto: proto}
			v := t.netlinkGetsockopt(nl, level, name, val, lenp)
			if level == SOL_SOCKET && name == SO_DOMAIN {
				t.P.MM.CopyOut(val, binary.LittleEndian.AppendUint32(nil, uint32(family)))
			}
			return v
		}
		return errno(err)
	}
	defer f.DecRef()
	var lb [4]byte
	if err := t.P.MM.CopyIn(lenp, lb[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	max := int(int32(le.Uint32(lb[:])))
	if max < 0 {
		return errno(EINVAL)
	}
	if level == SOL_SOCKET && (name == SO_PEERPIDFD || name == SO_PEERGROUPS) {
		return t.getPeer(s, name, max, val, lenp)
	}
	var out []byte
	i32 := func(v int) []byte { return le.AppendUint32(nil, uint32(v)) }
	s.mu.Lock()
	switch {
	case level == SOL_SOCKET && name == SO_ERROR:
		e := s.soErr
		if e == 0 {
			e = s.connErr
		}
		s.soErr, s.connErr = 0, 0
		out = i32(int(e))
	case level == SOL_SOCKET && name == SO_TYPE:
		out = i32(s.typ)
	case level == SOL_SOCKET && name == SO_DOMAIN:
		out = i32(s.family)
	case level == SOL_SOCKET && name == SO_PROTOCOL:
		p := s.proto
		if p == 0 && s.family != AF_UNIX {
			p = IPPROTO_TCP
			if !s.stream() {
				p = IPPROTO_UDP
			}
		}
		out = i32(p)
	case level == SOL_SOCKET && name == SO_ACCEPTCONN:
		v := 0
		if s.state == ssListening {
			v = 1
		}
		out = i32(v)
	case level == SOL_SOCKET && (name == SO_SNDBUF || name == SO_RCVBUF):
		// Linux doubles what is set, for its bookkeeping.
		if v := s.opt(level, name); v > 0 && v < 1<<30 {
			out = i32(2 * v)
		} else {
			out = i32(sockBufSize)
		}
	case level == SOL_SOCKET && name == SO_PEERCRED:
		for _, v := range s.peerCred {
			out = le.AppendUint32(out, v)
		}
	case level == SOL_SOCKET && (name == SO_RCVTIMEO || name == SO_RCVTIMEO_NEW || name == SO_SNDTIMEO || name == SO_SNDTIMEO_NEW):
		ns := s.rcvTimeo.Load()
		if name == SO_SNDTIMEO || name == SO_SNDTIMEO_NEW {
			ns = s.sndTimeo.Load()
		}
		out = le.AppendUint64(le.AppendUint64(nil, uint64(ns/1e9)), uint64(ns%1e9/1e3))
	case level == SOL_SOCKET && name == SO_LINGER:
		if out = s.opts[[2]int{level, name}]; out == nil {
			out = make([]byte, 8)
		}
	case level == IPPROTO_TCP && name == TCP_INFO && s.stream() && s.family != AF_UNIX:
		out = s.tcpInfo()
	case level == IPPROTO_IP && name == IP_OPTIONS: // none; sshd refuses connections with options
	case level == SOL_SOCKET && name == SO_PEERSEC && t.P.k.Android && s.family == AF_UNIX && s.peerCred[0] != 0:
		// The label of the peer (selinux.go); Android's property service
		// and servicemanager decide by it.
		pid := int(s.peerCred[0])
		s.mu.Unlock()
		label := selinuxKernel
		if p := t.P.k.Process(pid); p != nil {
			c := p.creds()
			label = *c.selinuxCurrent()
		}
		s.mu.Lock()
		out = append([]byte(label), 0)
	case level == SOL_SOCKET && (name == SO_PEERSEC || name == SO_PASSPIDFD):
		// No security module names the peer. A 0 here would be an answer.
		s.mu.Unlock()
		return errno(ENOPROTOOPT)
	default:
		if v, ok := s.opts[[2]int{level, name}]; ok {
			out = v
		} else {
			out = i32(optDefaults[[2]int{level, name}])
		}
	}
	s.mu.Unlock()
	if len(out) > max {
		out = out[:max]
	}
	if err := t.P.MM.CopyOut(val, out); err != nil {
		return errno(EFAULT)
	}
	le.PutUint32(lb[:], uint32(len(out)))
	return errno(t.P.MM.CopyOut(lenp, lb[:]))
}

// getPeer is getsockopt for what SO_PEERCRED does not say about the process
// at the other end: a pidfd of it, and its supplementary groups.
func (t *Thread) getPeer(s *socket, name, max int, val, lenp uint64) uint64 {
	s.mu.Lock()
	pid := int(s.peerCred[0])
	s.mu.Unlock()
	if s.family != AF_UNIX || pid == 0 {
		return errno(ENODATA)
	}
	p := t.P.k.Process(pid)
	if p == nil {
		return errno(ESRCH)
	}
	le := binary.LittleEndian
	var out []byte
	fd := -1
	setLen := func(n int) error { return t.P.MM.CopyOut(lenp, le.AppendUint32(nil, uint32(n))) }
	if name == SO_PEERPIDFD {
		r := t.newFD(newPidFile(p, 0), true)
		if fd = int(int64(r)); fd < 0 {
			return r
		}
		out = le.AppendUint32(nil, uint32(fd))
		out = out[:min(max, len(out))]
	} else {
		for _, g := range p.creds().Groups {
			out = le.AppendUint32(out, g)
		}
		if len(out) > max {
			if setLen(len(out)) != nil {
				return errno(EFAULT)
			}
			return errno(ERANGE)
		}
	}
	if t.P.MM.CopyOut(val, out) != nil || setLen(len(out)) != nil {
		if fd >= 0 {
			t.FDs().Close(fd)
		}
		return errno(EFAULT)
	}
	return 0
}

// tcpInfo is a struct tcp_info with the state and values of a connection
// without trouble. Called with s.mu held.
func (s *socket) tcpInfo() []byte {
	b := make([]byte, 232)
	le := binary.LittleEndian
	s.rx.mu.Lock()
	eof, unread := s.rx.eof, len(s.rx.data)
	s.rx.mu.Unlock()
	switch {
	case s.state == ssListening:
		b[0] = 10
	case s.state == ssConnecting:
		b[0] = 2
	case s.state != ssConnected || eof && s.shutWr:
		b[0] = 7 // CLOSE
	case eof:
		b[0] = 8 // CLOSE_WAIT
	case s.shutWr:
		b[0] = 5 // FIN_WAIT2
	default:
		b[0] = 1 // ESTABLISHED
	}
	for off, v := range map[int]uint32{
		8: 200000, 12: 40000, // rto, ato
		16: 1460, 20: 1460, // snd_mss, rcv_mss
		60: 1500,        // pmtu
		68: 100, 72: 50, // rtt, rttvar
		76: 1 << 30, 80: 10, 84: 1460, // snd_ssthresh, snd_cwnd, advmss
		96: sockBufSize, // rcv_space
	} {
		le.PutUint32(b[off:], v)
	}
	_ = unread
	return b
}

// ---- multicast and broadcast ----
//
// A datagram to a group goes to the sockets of the container and to the
// containers on the same networks, as on a bridge of Docker. It also still
// goes out from the host, so that queries (mDNS, SSDP) reach the local
// network; what others send to groups there does not come in.

// broadcast reports whether a is the broadcast address of a network of the
// container.
func (n *NetConfig) broadcast(a netip.Addr) bool {
	a = a.Unmap()
	if a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return true
	}
	if !a.Is4() {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	last := func(p netip.Prefix) bool {
		if !p.Contains(a) || p.Bits() > 30 {
			return false
		}
		b := a.As4()
		host := uint32(1)<<(32-p.Bits()) - 1
		return binary.BigEndian.Uint32(b[:])&host == host
	}
	for _, o := range n.own {
		if last(o.Prefix) {
			return true
		}
	}
	return len(n.own) == 0 && last(netip.PrefixFrom(n.IP, 16))
}

// sendGroup sends a datagram from s to a multicast group or a broadcast
// address.
func (t *Thread) sendGroup(s *socket, dst netip.AddrPort, data []byte) error {
	n := s.k.net()
	group := dst.Addr().Unmap()
	s.mu.Lock()
	loop := s.opt(IPPROTO_IP, IP_MULTICAST_LOOP) != 0
	if group.Is6() {
		loop = s.opt(IPPROTO_IPV6, IPV6_MULTICAST_LOOP) != 0
	}
	if !group.IsMulticast() {
		if s.opt(SOL_SOCKET, SO_BROADCAST) == 0 {
			s.mu.Unlock()
			return EACCES
		}
		loop = true
	}
	if s.local.ap.Port() == 0 {
		s.openUDP()
	}
	port := s.local.ap.Port()
	s.mu.Unlock()
	if loop {
		n.receiveGroup(netip.AddrPortFrom(n.IP, port), dst, data)
		if group.Is4() {
			n.sendShared(netip.AddrPortFrom(n.IP, port), dst, data)
		}
	}
	if !group.Is4() {
		return nil
	}
	n.mu.Lock()
	peers := make([]netip.Addr, 0, len(n.peers))
	for ip := range n.peers {
		peers = append(peers, ip)
	}
	n.mu.Unlock()
	a := group.As4()
	b := binary.BigEndian.AppendUint16(a[:], dst.Port())
	b = append(b, data...)
	for _, ip := range peers {
		// Port 0 marks it: the group, its port and the data.
		t.P.k.sendPeer(port, netip.AddrPortFrom(ip, 0), b)
	}
	return nil
}

// receiveGroup gives a datagram to the sockets on the port, if the container
// is in the group.
func (n *NetConfig) receiveGroup(from, dst netip.AddrPort, data []byte) {
	group := dst.Addr().Unmap()
	n.mu.Lock()
	member := !group.IsMulticast()
	for _, ss := range n.udp {
		for _, s := range ss {
			member = member || slices.Contains(s.groups, group)
		}
	}
	to := slices.Clone(n.udp[dst.Port()])
	n.mu.Unlock()
	if !member {
		return
	}
	for _, s := range to {
		s.mu.Lock()
		la := s.local.ap.Addr().Unmap()
		other := s.state == ssConnected && netip.AddrPortFrom(s.remote.ap.Addr().Unmap(), s.remote.ap.Port()) != from
		s.mu.Unlock()
		if other || !la.IsUnspecified() && la != group {
			continue
		}
		s.deliver(from, slices.Clone(data))
	}
}

// ---- several sockets on one port ----

var reuseSeed = maphash.MakeSeed()

// shares reports whether two sockets may use the same port: both want to.
func (s *socket) shares(o *socket) bool {
	on := func(s *socket, name int) bool {
		if b := s.opts[[2]int{SOL_SOCKET, name}]; len(b) >= 4 {
			return binary.LittleEndian.Uint32(b) != 0
		}
		return false
	}
	return on(s, SO_REUSEPORT) && on(o, SO_REUSEPORT) ||
		!s.stream() && on(s, SO_REUSEADDR) && on(o, SO_REUSEADDR)
}

// sharesWith is shares without s.mu held.
func (s *socket) sharesWith(o *socket) bool {
	if s == o {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	return s.shares(o)
}

// pick chooses one of several sockets with SO_REUSEPORT, by the address of
// the other side.
func pick(ss []*socket, from netip.AddrPort) *socket {
	switch len(ss) {
	case 0:
		return nil
	case 1:
		return ss[0]
	}
	return ss[maphash.Comparable(reuseSeed, from)%uint64(len(ss))]
}

// udpFor returns the socket that gets a datagram to port.
func (n *NetConfig) udpFor(port uint16, from netip.AddrPort) *socket {
	from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
	n.mu.Lock()
	all := slices.Clone(n.udp[port])
	n.mu.Unlock()
	if len(all) == 1 {
		return all[0]
	}
	var open []*socket
	for _, s := range all {
		s.mu.Lock()
		connected, remote := s.state == ssConnected, s.remote.ap
		s.mu.Unlock()
		if !connected {
			open = append(open, s)
		} else if netip.AddrPortFrom(remote.Addr().Unmap(), remote.Port()) == from {
			return s
		}
	}
	return pick(open, from)
}

// removeUDP takes s off its port. Called with n.mu held.
func (n *NetConfig) removeUDP(s *socket) {
	port := s.local.ap.Port()
	ss := n.udp[port]
	if i := slices.Index(ss, s); i >= 0 {
		ss = slices.Delete(slices.Clone(ss), i, i+1)
	}
	if len(ss) == 0 {
		delete(n.udp, port)
	} else {
		n.udp[port] = ss
	}
}

func (t *Thread) netlinkGetsockopt(nl *netlinkSock, level, name int, val, lenp uint64) uint64 {
	le := binary.LittleEndian
	var lb [4]byte
	if err := t.P.MM.CopyIn(lenp, lb[:]); err != nil {
		return errno(EFAULT)
	}
	max := int(int32(le.Uint32(lb[:])))
	if max < 0 {
		return errno(EINVAL)
	}
	out := nl.getsockopt(level, name)
	if len(out) > max {
		out = out[:max]
	}
	if err := t.P.MM.CopyOut(val, out); err != nil {
		return errno(EFAULT)
	}
	le.PutUint32(lb[:], uint32(len(out)))
	return errno(t.P.MM.CopyOut(lenp, lb[:]))
}
