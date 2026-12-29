package kernel

import (
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/shibukawa/bacon/internal/duplex"
	"github.com/shibukawa/bacon/internal/guestguard"
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	AF_UNSPEC  = 0
	AF_UNIX    = 1
	AF_INET    = 2
	AF_INET6   = 10
	AF_NETLINK = 16

	SOCK_STREAM    = 1
	SOCK_DGRAM     = 2
	SOCK_RAW       = 3
	SOCK_SEQPACKET = 5
	SOCK_TYPE_MASK = 0xf

	SOL_SOCKET   = 1
	IPPROTO_IP   = 0
	IPPROTO_TCP  = 6
	IPPROTO_UDP  = 17
	IPPROTO_IPV6 = 41

	SO_REUSEADDR  = 2
	SO_TYPE       = 3
	SO_ERROR      = 4
	SO_SNDBUF     = 7
	SO_RCVBUF     = 8
	SO_KEEPALIVE  = 9
	SO_LINGER     = 13
	SO_REUSEPORT  = 15
	SO_PASSCRED   = 16
	SO_PEERCRED   = 17
	SO_RCVTIMEO   = 20
	SO_SNDTIMEO   = 21
	SO_ACCEPTCONN = 30
	SO_PEERSEC    = 31
	SO_PROTOCOL   = 38
	SO_DOMAIN     = 39
	SO_PEERGROUPS = 59
	SO_PASSPIDFD  = 76
	SO_PEERPIDFD  = 77

	SCM_RIGHTS      = 1
	SCM_CREDENTIALS = 2

	MSG_OOB          = 0x1
	MSG_PEEK         = 0x2
	MSG_CTRUNC       = 0x8
	MSG_TRUNC        = 0x20
	MSG_DONTWAIT     = 0x40
	MSG_ERRQUEUE     = 0x2000
	MSG_EOR          = 0x80
	MSG_WAITALL      = 0x100
	MSG_NOSIGNAL     = 0x4000
	MSG_WAITFORONE   = 0x10000
	MSG_CMSG_CLOEXEC = 0x40000000

	SHUT_RD   = 0
	SHUT_WR   = 1
	SHUT_RDWR = 2

	sockBufSize = 256 << 10
)

// The buffer sizes beyond the limit, for privileged programs (ueventd).
const (
	SO_SNDBUFFORCE = 32
	SO_RCVBUFFORCE = 33
)

// NetConfig describes the container's network view.
type NetConfig struct {
	IP      netip.Addr        // main container address (e.g. 10.89.0.2)
	Gateway netip.Addr        // host.docker.internal
	Publish map[uint16]string // container TCP port -> host listen address
	// PublishUDP maps container UDP ports to host addresses to receive on.
	PublishUDP map[uint16]string
	Isolated   bool // no traffic leaves the container (--network=none)
	// HostNetwork is the address of the host on which every port that the
	// container listens on is published as the same port, and connections to
	// the loopback network that no program of the container takes go to the
	// host's (docker run --network host); "" for none. Set before the first
	// process starts.
	HostNetwork string
	DNS         []netip.Addr // servers for other names instead of DNSServers
	// LinkDNS is a DNS server on the link (Android's, from DHCP: see
	// dhcp.go), which forwards as the one of a network does.
	LinkDNS   netip.Addr
	mu        sync.Mutex
	listeners map[uint16][]*socket // TCP listeners by port
	bound     map[uint16]string    // published port -> host address listened on
	boundUDP  map[uint16]string    // the same for UDP
	udp       map[uint16][]*socket // bound UDP sockets
	unixAbs   map[string]*socket   // abstract unix namespace
	nextPort  uint16
	turn      uint32 // see turnLocked

	// See JoinNetwork.
	joined bool
	peerLn net.Listener
	own    []ownAddr                // all addresses of the container, the main one first
	peers  map[netip.Addr]Peer      // without the container itself
	names  map[string][]netip.Addr  // for the DNS server
	links  map[*peerLink]struct{}   // open for datagrams
	routes map[netip.Addr]*peerLink // those to send to a peer

	// See shared.go.
	shared      []Peer                 // other containers with this network
	sharedLinks map[string]*sharedLink // by Peer.Addr
}

func NewNetConfig() *NetConfig {
	return &NetConfig{
		IP:         netip.MustParseAddr("10.89.0.2"),
		Gateway:    netip.MustParseAddr("10.89.255.254"),
		Publish:    map[uint16]string{},
		PublishUDP: map[uint16]string{},
		boundUDP:   map[uint16]string{},
		listeners:  map[uint16][]*socket{},
		udp:        map[uint16][]*socket{},
		unixAbs:    map[string]*socket{},
		nextPort:   32768,
	}
}

func (n *NetConfig) ephemeral() uint16 {
	for i := 0; i < 28000; i++ {
		p := n.nextPort
		n.nextPort++
		if n.nextPort >= 60999 {
			n.nextPort = 32768
		}
		if len(n.listeners[p]) == 0 && len(n.udp[p]) == 0 {
			return p
		}
	}
	return 0
}

// sockAddr is a parsed socket address.
type sockAddr struct {
	family int
	ap     netip.AddrPort
	path   string // unix (abstract names start with \x00)
	raw    []byte
	// vsock
	cid, port uint32
}

func parseSockaddr(b []byte) (sockAddr, error) {
	if len(b) < 2 {
		return sockAddr{}, EINVAL
	}
	fam := int(binary.LittleEndian.Uint16(b))
	sa := sockAddr{family: fam, raw: b}
	switch fam {
	case AF_INET:
		if len(b) < 8 {
			return sa, EINVAL
		}
		port := binary.BigEndian.Uint16(b[2:])
		sa.ap = netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[4:8])), port)
	case AF_INET6:
		if len(b) < 24 {
			return sa, EINVAL
		}
		port := binary.BigEndian.Uint16(b[2:])
		sa.ap = netip.AddrPortFrom(netip.AddrFrom16([16]byte(b[8:24])), port)
	case AF_UNIX:
		p := b[2:]
		if len(p) > 0 && p[0] == 0 {
			sa.path = string(p) // abstract: keep full length
			for len(sa.path) > 1 && sa.path[len(sa.path)-1] == 0 && len(b) == 110 {
				sa.path = sa.path[:len(sa.path)-1]
			}
		} else {
			sa.path = cstring(p)
		}
	case AF_VSOCK:
		if err := parseVsockAddr(b, &sa); err != nil {
			return sa, err
		}
	case AF_UNSPEC:
	default:
		return sa, EAFNOSUPPORT
	}
	return sa, nil
}

func encodeSockaddr(family int, ap netip.AddrPort, path string) []byte {
	switch family {
	case AF_INET:
		b := make([]byte, 16)
		binary.LittleEndian.PutUint16(b, AF_INET)
		binary.BigEndian.PutUint16(b[2:], ap.Port())
		a := ap.Addr().Unmap()
		if a.Is4() {
			a4 := a.As4()
			copy(b[4:], a4[:])
		}
		return b
	case AF_INET6:
		b := make([]byte, 28)
		binary.LittleEndian.PutUint16(b, AF_INET6)
		binary.BigEndian.PutUint16(b[2:], ap.Port())
		a := ap.Addr()
		if a.Is4() {
			a = netip.AddrFrom16(a.As16())
		}
		a16 := a.As16()
		copy(b[8:], a16[:])
		return b
	case AF_UNIX:
		b := make([]byte, 2, 2+len(path)+1)
		binary.LittleEndian.PutUint16(b, AF_UNIX)
		b = append(b, path...)
		if len(path) > 0 && path[0] != 0 {
			b = append(b, 0)
		}
		return b
	}
	return nil
}

// ---- buffers ----

type rights struct {
	at    int // byte offset in the stream where these fds arrive
	files []*File
	cred  *[3]uint32
}

type streamBuf struct {
	mu   sync.Mutex
	data []byte
	eof  bool
	// hup is that the peer, a Unix socket, is closed: Linux shuts both
	// directions of the socket then, and poll says POLLHUP.
	hup bool
	anc []rights
	// sizes are the lengths of the messages in data, for SOCK_SEQPACKET.
	sizes []int
	q     *WaitQueue
}

func (b *streamBuf) space() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return sockBufSize - len(b.data)
}

type datagram struct {
	data []byte
	from sockAddr
	anc  []*File
	cred *[3]uint32 // of the sender, for SO_PASSCRED
}

// ---- socket ----

type sockState int

const (
	ssNew sockState = iota
	ssBound
	ssListening
	ssConnecting
	ssConnected
	ssClosed
)

type socket struct {
	fileBase
	k       *Kernel
	family  int
	typ     int
	proto   int
	errq    []sockErr   // ICMP errors (IP_RECVERR, sockerr.go); under mu
	netdOff atomic.Bool // the byte that netd's sockopt programs keep is 0 (netdGetsockopt)

	mu       sync.Mutex
	state    sockState
	local    sockAddr
	remote   sockAddr
	q        WaitQueue
	rx       *streamBuf // incoming stream data
	peer     *socket    // in-kernel peer
	conn     net.Conn   // host connection
	tx       chan []byte
	txLen    int
	lingered bool // close has waited for SO_LINGER, or was not to (lingerClose)
	connErr  Errno
	// connFailed is that the last connect failed: the socket is closed,
	// as Linux's (TCP_CLOSE, shut both ways), until it connects again.
	connFailed     bool
	dialing        chan struct{} // a connect that a signal interrupted; closed when it is through
	shutRd, shutWr bool
	allSent        bool // writeLoop ended, and conn is a duplex.Conn
	soErr          Errno

	// listening
	backlog   []*socket
	hostLn    net.Listener
	hostServe func(net.Conn) // answered by the host (ServeUnix, ServeTCP)
	hostPeer  bool           // connected to host code by connectHostTCP: no network traffic
	incoming  bool           // accepted from outside of the container
	tap       atomic.Pointer[Tap]
	bound     *vfs.Inode
	flow      flow // while the kernel is watched

	// datagram
	dgrams    []datagram // pushDgram, popDgram
	dgramSize int        // bytes in dgrams, about: what a restore queued is not
	// dgramFull is dgramsFull(0), for the Readiness of the sockets that
	// are connected to this one, which do not take s.mu (the two ends
	// of a pair are polled at once). Senders that found the queue full
	// are in waitSend, notified when there is room or s closes.
	dgramFull atomic.Bool
	waitSend  map[*socket]struct{}
	udp       *net.UDPConn
	// pubPeers has the senders of datagrams to a published UDP port, by
	// source port, while the container sees them come from the host's
	// gateway address like the clients of published TCP ports. nil: the port
	// is not published.
	pubPeers map[uint16]netip.AddrPort

	opts     map[[2]int][]byte
	ino      atomic.Uint64 // its number; 0 until it has a descriptor
	cred     [3]uint32     // pid, uid, gid of creator
	peerCred [3]uint32
	passCred bool
	file     *File
	rcvTimeo atomic.Int64 // SO_RCVTIMEO in ns; 0: none
	sndTimeo atomic.Int64
	groups   []netip.Addr // multicast; under NetConfig.mu
}

// NetConfig returns the container network configuration.
func (k *Kernel) NetConfig() *NetConfig { return k.net() }

func (k *Kernel) net() *NetConfig {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.Net == nil {
		k.Net = NewNetConfig()
	}
	return k.Net
}

func (t *Thread) newSocket(family, typ, proto int) *socket {
	s := &socket{k: t.P.k, family: family, typ: typ, proto: proto, opts: map[[2]int][]byte{}}
	s.rx = &streamBuf{q: &s.q}
	s.cred = [3]uint32{uint32(t.P.PID), t.P.Creds.EUID, t.P.Creds.EGID}
	return s
}

func (s *socket) Queue() *WaitQueue { return &s.q }

func (s *socket) Stat(*File) (Stat, error) {
	return Stat{Dev: 0x8, Ino: s.ino.Load(), Mode: S_IFSOCK | 0o777, Nlink: 1, Blksize: 4096}, nil
}

func (s *socket) stream() bool { return s.typ == SOCK_STREAM || s.typ == SOCK_SEQPACKET }

func (s *socket) Readiness(mask uint32) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var r uint32
	switch s.state {
	case ssListening:
		if len(s.backlog) > 0 {
			r |= POLLIN
		}
	case ssConnecting:
		// not writable yet
	case ssConnected:
		s.rx.mu.Lock()
		if len(s.rx.data) > 0 || len(s.rx.sizes) > 0 || s.rx.eof || s.shutRd {
			r |= POLLIN
		}
		if s.rx.eof || s.shutRd {
			r |= POLLRDHUP // as tcp_poll: the peer's shutdown or our own SHUT_RD
		}
		hup := s.rx.hup
		s.rx.mu.Unlock()
		if hup {
			r |= POLLHUP
		}
		if !s.shutWr {
			if s.peer != nil {
				if s.peer.rx.space() > 0 {
					r |= POLLOUT
				}
			} else if s.conn != nil {
				if s.txLen < sockBufSize {
					r |= POLLOUT
				}
			} else {
				r |= POLLOUT
			}
		}
		if s.rx.eof && (s.shutWr || s.peer == nil && s.conn == nil) {
			r |= POLLHUP
		}
	case ssNew, ssBound:
		if !s.stream() {
			r |= POLLOUT
			if len(s.dgrams) > 0 {
				r |= POLLIN
			}
		} else if s.connFailed {
			r |= POLLIN | POLLRDHUP | POLLHUP // closed both ways: no POLLOUT
		} else {
			r |= POLLOUT | POLLHUP
		}
	case ssClosed:
		r |= POLLHUP | POLLIN
	}
	if !s.stream() && s.state == ssConnected {
		r = POLLOUT
		if p := s.peer; p != nil && p.dgramFull.Load() {
			r = 0 // as in Linux: until the peer's queue has room
		}
		if len(s.dgrams) > 0 {
			r |= POLLIN
		}
	}
	if s.soErr != 0 || s.connErr != 0 || len(s.errq) > 0 {
		r |= POLLERR
	}
	return r & (mask | POLLERR | POLLHUP)
}

func (s *socket) Release() {
	s.mu.Lock()
	wait, linger := s.linger()
	if linger && wait > 0 && s.state == ssConnected && s.conn != nil && !s.lingered {
		s.waitSent(wait)
	}
	abort := linger && wait <= 0 && s.state == ssConnected && s.stream() && s.family != AF_UNIX
	st := s.state
	s.state = ssClosed
	peer := s.peer
	conn := s.conn
	ln := s.hostLn
	udp := s.udp
	backlog := s.backlog
	s.backlog = nil
	tx, sending := s.tx, s.shutWr && !s.allSent
	s.tx = nil
	s.wakeSenders() // they get ECONNREFUSED now
	s.mu.Unlock()
	n := s.k.net()
	n.mu.Lock()
	if st == ssListening && s.family != AF_UNIX {
		n.removeListener(s)
		if ln != nil && n.bound[s.local.ap.Port()] == ln.Addr().String() {
			delete(n.bound, s.local.ap.Port())
		}
	}
	if s.family != AF_UNIX && !s.stream() {
		n.removeUDP(s)
		if udp != nil && n.boundUDP[s.local.ap.Port()] == udp.LocalAddr().String() {
			delete(n.boundUDP, s.local.ap.Port())
		}
	}
	if s.family == AF_UNIX && len(s.local.path) > 0 && s.local.path[0] == 0 {
		if n.unixAbs[s.local.path] == s {
			delete(n.unixAbs, s.local.path)
		}
	}
	n.mu.Unlock()
	if s.bound != nil && s.bound.Socket == s {
		s.bound.Socket = nil
	}
	if peer != nil && s.stream() {
		if abort {
			peer.mu.Lock()
			peer.soErr = ECONNRESET
			peer.mu.Unlock()
		}
		peer.rx.mu.Lock()
		peer.rx.eof = true
		peer.rx.hup = s.family == AF_UNIX
		peer.rx.mu.Unlock()
		peer.q.Notify()
	}
	if tc, ok := conn.(*net.TCPConn); ok && abort {
		tc.SetLinger(0) // resets the connection
		tc.Close()
	}
	if tx != nil {
		close(tx)
	} else if conn != nil && !sending {
		conn.Close() // else writeLoop does it, after the rest of the data
	}
	if ln != nil {
		ln.Close()
		n.mu.Lock()
		rest := slices.Clone(n.listeners[s.local.ap.Port()])
		n.mu.Unlock()
		for _, o := range rest {
			o.mu.Lock()
			if o.state == ssListening && o.hostLn == nil {
				o.publish(n)
			}
			o.mu.Unlock()
		}
	}
	if udp != nil {
		udp.Close()
	}
	for _, c := range backlog {
		c.Release()
	}
	s.q.Notify()
}

// waitSent waits until the host has taken the data of s, for at most d. It is
// called with s.mu held, and gives it up meanwhile.
func (s *socket) waitSent(d time.Duration) {
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	end := time.After(d)
	for s.txLen > 0 && s.soErr == 0 {
		s.mu.Unlock()
		select {
		case <-ch:
		case <-end:
			s.mu.Lock()
			return
		}
		s.mu.Lock()
	}
}

// ---- host connection plumbing ----

// CloseHost ends what of the host is left in the kernel once its processes
// have ended, which would otherwise keep the kernel, and with it all its
// memory, after a stop. The connections to the host of sockets that no
// process has open any more, but that are in flight in the queue of another
// socket (SCM_RIGHTS; Linux's garbage collection of Unix sockets would end
// them), lose their read loops. The sockets of ServeUnix in the root file
// system, which outlives the kernel, stay as files that refuse connections,
// as those of a server that ended do on Linux; the next start makes them
// again.
func (k *Kernel) CloseHost() {
	k.hostConns.Range(func(c, _ any) bool {
		c.(net.Conn).Close()
		return true
	})
	k.served.Range(func(n, s any) bool {
		if n := n.(*vfs.Inode); n.Socket == s {
			n.Socket = nil
		}
		k.served.Delete(n)
		return true
	})
}

func (s *socket) attachConn(c net.Conn) {
	if s.k != nil {
		s.k.hostConns.Store(c, struct{}{})
	}
	s.conn = c
	s.tx = make(chan []byte, 64)
	s.state = ssConnected
	s.applyOpts()
	go s.readLoop(c)
	go s.writeLoop(c, s.tx)
}

func (s *socket) readLoop(c net.Conn) {
	rd := newHostReader(c)
	defer rd.close()
	if s.k != nil {
		defer s.k.hostConns.Delete(c)
	}
	watch := s.incoming && s.k.OnSighting != nil
	tap := s.incoming && s.k.NewTap != nil
	defer func() {
		if t := s.tap.Load(); t != nil {
			(*t).EndReceived()
		}
	}()
	sn := sniffer{all: true}
	for {
		// Back-pressure.
		for s.rx.space() <= 0 {
			ch := make(chan struct{}, 1)
			s.q.Subscribe(ch)
			select {
			case <-ch:
			case <-time.After(100 * time.Millisecond):
			}
			s.q.Unsubscribe(ch)
			s.mu.Lock()
			closed := s.state == ssClosed
			s.mu.Unlock()
			if closed {
				return
			}
		}
		bp, n, err := rd.read()
		var buf []byte
		if bp != nil {
			buf = *bp
		}
		if n > 0 {
			if s.family != AF_UNIX && !s.hostPeer {
				s.k.traffic.rx(n)
			}
			s.carried(false, buf[:n], preciseNow())
			if watch {
				if s.k.watched() {
					sn.feed(buf[:n], func(x Sighting) {
						x.At, x.From = preciseNow(), s.remote.ap.Addr().Unmap()
						if sn.h2 == nil {
							x.Conn = s.flowConn()
						}
						s.k.OnSighting(x)
					})
				} else if sn.state != snLost {
					sn.lose()
				}
			}
			if tap {
				s.tapReceived(buf[:n])
			}
			s.rx.mu.Lock()
			s.rx.data = append(s.rx.data, buf[:n]...)
			s.rx.mu.Unlock()
			s.q.Notify()
		}
		rd.done(bp)
		if err != nil {
			s.rx.mu.Lock()
			s.rx.eof = true
			s.rx.mu.Unlock()
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.mu.Lock()
				s.soErr = ECONNRESET
				s.mu.Unlock()
			}
			s.q.Notify()
			return
		}
	}
}

func (s *socket) writeLoop(c net.Conn, tx chan []byte) {
	for b := range tx {
		s.tapSent(b)
		start := preciseNow()
		n, err := c.Write(b)
		s.carried(true, b[:max(n, 0)], start)
		if s.family != AF_UNIX && !s.hostPeer {
			s.k.traffic.tx(n)
		}
		s.mu.Lock()
		s.txLen -= len(b)
		if err != nil && s.soErr == 0 {
			s.soErr = EPIPE
		}
		s.mu.Unlock()
		s.q.Notify()
	}
	if t := s.tap.Load(); t != nil {
		(*t).EndSent()
	}
	if d, ok := c.(*duplex.Conn); ok {
		// Like a unix socket: the other side may go on until s is closed.
		d.CloseWrite()
		s.mu.Lock()
		s.allSent = true
		closed := s.state == ssClosed
		s.mu.Unlock()
		if closed {
			d.Close()
		}
	} else if tc, ok := c.(*net.TCPConn); ok {
		tc.CloseWrite()
		// Give the reader a moment to drain the peer's final data.
		time.AfterFunc(30*time.Second, func() { c.Close() })
	} else {
		c.Close()
	}
}

func hostErrno(err error) Errno {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case 10061: // WSAECONNREFUSED
			return ECONNREFUSED
		case 10060: // WSAETIMEDOUT
			return ETIMEDOUT
		case 10065: // WSAEHOSTUNREACH
			return EHOSTUNREACH
		case 10051:
			return ENETUNREACH
		case 10048:
			return EADDRINUSE
		case 10049:
			return EADDRNOTAVAIL
		case 10054:
			return ECONNRESET
		}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ETIMEDOUT
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return EHOSTUNREACH
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ETIMEDOUT
	}
	return ECONNREFUSED
}

// ---- syscalls ----

func (t *Thread) installSocket(s *socket, flags int) uint64 {
	s.ino.Store(sockIDs.next())
	f := NewFile(s, nil, O_RDWR|flags&O_NONBLOCK, "socket:["+strconv.FormatUint(s.ino.Load(), 10)+"]")
	s.file = f
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

// sockCounter hands out the numbers of sockets.
type sockCounter struct {
	mu   sync.Mutex
	last uint64
}

var sockIDs = sockCounter{last: 20000}

func (c *sockCounter) next() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last++
	return c.last
}

// reserve keeps next from returning the number of a restored socket.
func (c *sockCounter) reserve(n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last = max(c.last, n)
}

func (t *Thread) sysSocket(family, typ, proto int) uint64 {
	flags := typ &^ SOCK_TYPE_MASK
	typ &= SOCK_TYPE_MASK
	switch family {
	case AF_UNIX:
		if typ != SOCK_STREAM && typ != SOCK_DGRAM && typ != SOCK_SEQPACKET {
			return errno(EPROTONOSUPPORT)
		}
	case AF_INET, AF_INET6:
		if icmp := ipprotoICMP; family == AF_INET6 && proto == ipprotoICMPv6 || family == AF_INET && proto == icmp {
			if typ == SOCK_DGRAM || typ == SOCK_RAW {
				return t.newICMPSock(family, typ, flags) // ping
			}
		}
		if typ == SOCK_RAW {
			// IPPROTO_RAW is how iptables reaches its tables (netfilter.go).
			const IPPROTO_RAW = 255
			if t.P.k.Android && proto == IPPROTO_RAW && t.capable(capNetRaw) {
				f := NewFile(&nfSock{family: family}, nil, O_RDWR|flags&O_NONBLOCK, "socket:[raw]")
				return t.newFD(f, flags&O_CLOEXEC != 0)
			}
			t.P.k.Unsupported("raw sockets")
			return errno(EPERM)
		}
		if typ != SOCK_STREAM && typ != SOCK_DGRAM {
			return errno(EPROTONOSUPPORT)
		}
	case AF_NETLINK:
		return t.newNetlink(typ, proto, flags)
	case AF_VSOCK:
		return t.newVsock(typ, flags)
	case afPacket:
		return t.newPacketSock(typ, proto, flags)
	case 15: // AF_KEY
		// netd opens and closes one to wait for an RCU grace period of the
		// kernel (synchronizeKernelRCU); nothing is done with it.
		if t.P.k.Android && typ == SOCK_RAW {
			f := NewFile(&nfSock{family: family}, nil, O_RDWR|flags&O_NONBLOCK, "socket:[key]")
			return t.newFD(f, flags&O_CLOEXEC != 0)
		}
		t.P.k.Unsupported("socket family " + itoa(family))
		return errno(EAFNOSUPPORT)
	default:
		t.P.k.Unsupported("socket family " + itoa(family))
		return errno(EAFNOSUPPORT)
	}
	s := t.newSocket(family, typ, proto)
	return t.installSocket(s, flags)
}

func (t *Thread) sysSocketpair(family, typ, proto int, sv uint64) uint64 {
	if family != AF_UNIX {
		return errno(EOPNOTSUPP)
	}
	flags := typ &^ SOCK_TYPE_MASK
	typ &= SOCK_TYPE_MASK
	a := t.newSocket(family, typ, proto)
	b := t.newSocket(family, typ, proto)
	a.peer, b.peer = b, a
	a.state, b.state = ssConnected, ssConnected
	a.peerCred, b.peerCred = b.cred, a.cred
	fa := t.installSocket(a, flags)
	if int64(fa) < 0 {
		return fa
	}
	fb := t.installSocket(b, flags)
	if int64(fb) < 0 {
		t.FDs().Close(int(fa))
		return fb
	}
	var buf [8]byte
	binary.LittleEndian.PutUint32(buf[0:], uint32(fa))
	binary.LittleEndian.PutUint32(buf[4:], uint32(fb))
	if err := t.P.MM.CopyOut(sv, buf[:]); err != nil {
		return errno(EFAULT)
	}
	return 0
}

func (t *Thread) sockFile(fd int) (*socket, *File, error) {
	f, err := t.getIOFile(fd) // O_PATH: EBADF, as Linux's sockfd_lookup
	if err != nil {
		return nil, nil, err
	}
	return sockOf(f)
}

// sockOf is the socket of f, which it releases if it is none.
func sockOf(f *File) (*socket, *File, error) {
	s, ok := f.Ops.(*socket)
	if !ok {
		f.DecRef()
		return nil, nil, ENOTSOCK
	}
	return s, f, nil
}

func (t *Thread) readSockaddr(addr, alen uint64) (sockAddr, error) {
	if alen > 128 || alen < 2 {
		return sockAddr{}, EINVAL
	}
	b := make([]byte, alen)
	if err := t.P.MM.CopyIn(addr, b); err != nil {
		return sockAddr{}, EFAULT
	}
	return parseSockaddr(b)
}

func (t *Thread) writeSockaddr(addr, lenp uint64, sa []byte) error {
	if addr == 0 || lenp == 0 {
		return nil
	}
	var lb [4]byte
	if err := t.P.MM.CopyIn(lenp, lb[:]); err != nil {
		return EFAULT
	}
	n := int(binary.LittleEndian.Uint32(lb[:]))
	if n > len(sa) {
		n = len(sa)
	}
	if err := t.P.MM.CopyOut(addr, sa[:n]); err != nil {
		return EFAULT
	}
	binary.LittleEndian.PutUint32(lb[:], uint32(len(sa)))
	return t.P.MM.CopyOut(lenp, lb[:])
}

func (t *Thread) sysBind(fd int, addr, alen uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	sa, err := t.readSockaddr(addr, alen)
	if err != nil {
		return errno(err)
	}
	if s.family == AF_VSOCK {
		return bindVsock(s, sa)
	}
	n := t.P.k.net()
	shared := s.family != AF_UNIX && n.sharedHas(s, sa.ap) // may take a moment
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != ssNew {
		return errno(EINVAL)
	}
	if shared {
		return errno(EADDRINUSE)
	}
	switch s.family {
	case AF_UNIX:
		if sa.path == "" {
			return errno(EINVAL)
		}
		if sa.path[0] == 0 {
			n.mu.Lock()
			if n.unixAbs[sa.path] != nil {
				n.mu.Unlock()
				return errno(EADDRINUSE)
			}
			n.unixAbs[sa.path] = s
			n.mu.Unlock()
		} else {
			dir, name, child, err := t.parentAt(AT_FDCWD, sa.path)
			if err != nil {
				return errno(err)
			}
			if child != nil {
				return errno(EADDRINUSE)
			}
			if err := t.mayCreate(dir); err != nil {
				return errno(err)
			}
			uid, gid := t.creds()
			ino, err := dir.Create(name, S_IFSOCK|0o777&^t.P.FS.Umask, uid, gid)
			if err != nil {
				return errno(err)
			}
			ino.Socket = s
			s.bound = ino
			t.P.k.entryEvent(dir, name, ino, IN_CREATE)
		}
		s.local = sa
	case AF_INET, AF_INET6:
		if sa.family != s.family && !(s.family == AF_INET6 && sa.family == AF_INET) {
			return errno(EAFNOSUPPORT)
		}
		if !s.mayBindAddr(n, sa.ap.Addr()) {
			return errno(EADDRNOTAVAIL)
		}
		port := sa.ap.Port()
		n.mu.Lock()
		if port == 0 {
			port = n.ephemeral()
		} else if s.stream() && n.conflicts(s, sa.ap.Addr(), port) || !s.stream() && slices.ContainsFunc(n.udp[port], func(o *socket) bool { return !s.shares(o) }) {
			n.mu.Unlock()
			return errno(EADDRINUSE)
		}
		if !s.stream() {
			n.udp[port] = append(n.udp[port], s)
		}
		n.mu.Unlock()
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(sa.ap.Addr(), port)}
		if !s.stream() {
			t.ensureUDP(s)
		}
	}
	s.state = ssBound
	return 0
}

func (t *Thread) sysListen(fd, backlog int) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if s.family == AF_VSOCK {
		return listenVsock(s)
	}
	if !s.stream() {
		return errno(EOPNOTSUPP)
	}
	n := t.P.k.net()
	s.mu.Lock()
	local, listening := s.local.ap, s.state == ssListening
	s.mu.Unlock()
	if s.family != AF_UNIX && !listening && n.sharedHas(s, local) {
		return errno(EADDRINUSE)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == ssListening {
		return 0
	}
	if s.family != AF_UNIX {
		if s.state == ssNew {
			n.mu.Lock()
			port := n.ephemeral()
			n.mu.Unlock()
			s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(unspecified(s.family), port)}
		}
		port := s.local.ap.Port()
		n.mu.Lock()
		if n.conflicts(s, s.local.ap.Addr(), port) {
			n.mu.Unlock()
			return errno(EADDRINUSE)
		}
		n.listeners[port] = append(n.listeners[port], s)
		n.mu.Unlock()
		s.publish(n)
	} else if s.state != ssBound {
		return errno(EINVAL)
	}
	s.state = ssListening
	return 0
}

func unspecified(family int) netip.Addr {
	if family == AF_INET6 {
		return netip.IPv6Unspecified()
	}
	return netip.IPv4Unspecified()
}

// publish listens on the host for a listening socket whose port is
// published. Called with s.mu held.
func (s *socket) publish(n *NetConfig) {
	port := s.local.ap.Port()
	n.mu.Lock()
	hostAddr, published := n.Publish[port]
	taken := n.bound[port] != ""
	n.mu.Unlock()
	if !published && n.HostNetwork != "" {
		hostAddr, published = net.JoinHostPort(n.HostNetwork, strconv.Itoa(int(port))), true
	}
	if !published || taken { // another listener on the port shares what comes in
		return
	}
	ln, err := net.Listen("tcp", hostAddr)
	if err != nil {
		s.k.Unsupported("publish " + hostAddr + ": " + err.Error())
		return
	}
	s.hostLn = ln
	n.mu.Lock()
	if n.bound == nil {
		n.bound = map[uint16]string{}
	}
	n.bound[port] = ln.Addr().String()
	n.mu.Unlock()
	go s.acceptLoop(ln)
}

// PublishedAddrs returns the host addresses listening for published ports,
// by container port, for TCP and UDP. A port appears once the container
// listens on it (TCP) or binds a socket to it (UDP).
func (n *NetConfig) PublishedAddrs() (tcp, udp map[uint16]string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return maps.Clone(n.bound), maps.Clone(n.boundUDP)
}

// acceptLoop feeds host connections into a listening socket.
func (s *socket) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		var port uint16
		if ra, ok := c.RemoteAddr().(*net.TCPAddr); ok {
			port = ra.AddrPort().Port()
		}
		n := s.k.net()
		from := netip.AddrPortFrom(n.Gateway, port)
		l := n.findListener(netip.AddrPortFrom(n.IP, s.local.ap.Port()))
		if l == nil || l != s && !l.sharesWith(s) {
			l = s
		}
		if !l.accepted(c, from) && l == s {
			return
		}
	}
}

// accepted adds a connection from outside to the backlog of a listening
// socket. It closes c and returns false if s does not listen any more.
func (s *socket) accepted(c net.Conn, remote netip.AddrPort) bool {
	if s.hostServe != nil {
		go s.hostServe(c)
		return true
	}
	ns := &socket{k: s.k, family: s.family, typ: s.typ, proto: s.proto, opts: map[[2]int][]byte{}}
	ns.rx = &streamBuf{q: &ns.q}
	ns.cred = s.cred
	ns.local = s.local
	if s.local.ap.Addr().IsUnspecified() {
		at := loopback4
		if !remote.Addr().IsLoopback() { // else from a container that shares the network
			at = s.k.net().sourceFor(remote.Addr())
		}
		ns.local.ap = netip.AddrPortFrom(at, s.local.ap.Port())
	}
	ns.remote = sockAddr{family: s.family, ap: remote}
	ns.incoming = s.family != AF_UNIX
	s.mu.Lock()
	ns.inheritOpts(s)
	s.mu.Unlock()
	ns.attachConn(c)
	s.mu.Lock()
	if s.state != ssListening {
		s.mu.Unlock()
		c.Close()
		return false
	}
	s.backlog = append(s.backlog, ns)
	s.mu.Unlock()
	s.q.Notify()
	return true
}

func (t *Thread) sysAccept(fd int, addr, lenp uint64, flags int) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if !s.stream() {
		return errno(EOPNOTSUPP)
	}
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	for {
		s.mu.Lock()
		if s.state != ssListening {
			s.mu.Unlock()
			return errno(EINVAL)
		}
		if len(s.backlog) > 0 {
			ns := s.backlog[0]
			s.backlog = s.backlog[1:]
			s.mu.Unlock()
			if addr != 0 {
				var sa []byte
				if s.family == AF_UNIX {
					sa = encodeSockaddr(AF_UNIX, netip.AddrPort{}, "")
				} else {
					sa = encodeSockaddr(s.family, ns.remote.ap, "")
				}
				t.writeSockaddr(addr, lenp, sa)
			}
			return t.installSocket(ns, flags)
		}
		s.mu.Unlock()
		if f.NonBlock() {
			return errno(EAGAIN)
		}
		if err := t.Block(ch, sockTimeout(s.rcvTimeo.Load())); err == EINTR {
			return errno(sockInterrupted(s.rcvTimeo.Load()))
		} else if err == ETIMEDOUT {
			return errno(EAGAIN)
		}
	}
}

func (t *Thread) sysConnect(fd int, addr, alen uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		if _, ok := t.netlinkFile(fd); ok {
			return 0 // to the kernel: where its messages go anyway
		}
		if m, ok := t.msgFile(fd); ok {
			return m.connect(t, addr, alen)
		}
		return errno(err)
	}
	defer f.DecRef()
	sa, err := t.readSockaddr(addr, alen)
	if err != nil {
		return errno(err)
	}
	switch s.family {
	case AF_UNIX:
		return t.connectUnix(s, sa)
	case AF_VSOCK:
		return t.connectVsock(s, sa)
	case AF_INET, AF_INET6:
		if !s.stream() {
			if sa.family == AF_UNSPEC {
				s.mu.Lock()
				s.state = ssBound
				s.remote = sockAddr{}
				s.mu.Unlock()
				return 0
			}
			t.ensureUDP(s)
			s.mu.Lock()
			s.remote = sa
			s.state = ssConnected
			s.mu.Unlock()
			return 0
		}
		return t.connectTCP(s, f, sa)
	}
	return errno(EAFNOSUPPORT)
}

func (t *Thread) connectUnix(s *socket, sa sockAddr) uint64 {
	var target *socket
	if sa.path == "" {
		return errno(EINVAL)
	}
	if sa.path[0] == 0 {
		n := t.P.k.net()
		n.mu.Lock()
		target = n.unixAbs[sa.path]
		n.mu.Unlock()
	} else {
		ino, err := t.lookupAt(AT_FDCWD, sa.path, true, 0)
		if err != nil {
			return errno(err)
		}
		if err := t.access(ino, 2); err != nil {
			return errno(err)
		}
		if ino.Mode&S_IFMT != S_IFSOCK {
			return errno(ECONNREFUSED)
		}
		target, _ = ino.Socket.(*socket)
	}
	if target == nil {
		return errno(ECONNREFUSED)
	}
	if target.typ != s.typ {
		return errno(EPROTOTYPE) // a datagram socket to a stream one, or the other way
	}
	if !s.stream() {
		s.mu.Lock()
		s.remote = sa
		s.peer = target
		s.state = ssConnected
		s.mu.Unlock()
		return 0
	}
	if target.hostServe != nil {
		return s.connectHost(target, sa)
	}
	return t.connectInKernel(s, target, sa)
}

// connectInKernel connects s to a listening socket in this kernel.
func (t *Thread) connectInKernel(s, target *socket, sa sockAddr) uint64 {
	target.mu.Lock()
	if target.state != ssListening {
		target.mu.Unlock()
		return errno(ECONNREFUSED)
	}
	ns := &socket{k: target.k, family: target.family, typ: target.typ, proto: target.proto, opts: map[[2]int][]byte{}}
	ns.rx = &streamBuf{q: &ns.q}
	ns.local = target.local
	ns.cred = target.cred
	ns.inheritOpts(target)
	if a := sa.ap.Addr(); target.family != AF_UNIX && target.local.ap.Addr().IsUnspecified() {
		// The connection has the address that it was made to.
		if a.IsUnspecified() {
			a = netip.MustParseAddr("127.0.0.1")
		}
		ns.local.ap = netip.AddrPortFrom(a, target.local.ap.Port())
	}
	s.mu.Lock()
	if s.family != AF_UNIX && (s.local.ap.Port() == 0 || s.local.ap.Addr().IsUnspecified()) {
		port := s.local.ap.Port() // bound to a port only
		if port == 0 {
			n := t.P.k.net()
			n.mu.Lock()
			port = n.ephemeral()
			n.mu.Unlock()
		}
		src := sa.ap.Addr()
		if src.IsUnspecified() {
			src = netip.MustParseAddr("127.0.0.1")
		}
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(src, port)}
	}
	ns.remote = s.local
	ns.peer, s.peer = s, ns
	ns.state, s.state = ssConnected, ssConnected
	ns.peerCred, s.peerCred = s.cred, target.cred
	s.remote = sa
	s.mu.Unlock()
	target.backlog = append(target.backlog, ns)
	target.mu.Unlock()
	target.q.Notify()
	s.q.Notify()
	return 0
}

func (t *Thread) connectTCP(s *socket, f *File, sa sockAddr) uint64 {
	n := t.P.k.net()
	s.mu.Lock()
	if d := s.dialing; d != nil {
		// The call again after a signal: as in Linux, it waits for the
		// connection that is being made, and tells how that went.
		select {
		case <-d:
		default:
			if f.NonBlock() {
				s.mu.Unlock()
				return errno(EALREADY)
			}
		}
		s.mu.Unlock()
		return t.waitConnect(s, d, EALREADY)
	}
	switch s.state {
	case ssConnected:
		s.mu.Unlock()
		return errno(EISCONN)
	case ssConnecting:
		s.mu.Unlock()
		return errno(EALREADY)
	}
	s.mu.Unlock()
	dst := sa.ap
	dns := n.isDNS(dst)
	var shared bool          // ask the containers that share the network
	var serve func(net.Conn) // host code for the port
	if n.isLocal(dst.Addr()) && !dns {
		l := n.findListener(dst)
		relay := dst.Addr().Unmap() == RelayAddr
		if l == nil || relay {
			serve = t.P.k.hostPort(dst)
		}
		shared = l == nil && len(n.sharers()) > 0 && !(relay && serve != nil)
		if !shared {
			if serve != nil {
				return t.connectHostTCP(s, serve, sa)
			}
			if l != nil {
				if l.hostServe != nil {
					return t.connectHostTCP(s, l.hostServe, sa)
				}
				return t.connectInKernel(s, l, sa)
			}
			// With the network of the host, its loopback is the
			// container's: on to the host's.
			if n.HostNetwork == "" || !dst.Addr().Unmap().IsLoopback() {
				return errno(ECONNREFUSED)
			}
		}
	}
	if n.Isolated && !shared {
		return errno(ENETUNREACH)
	}
	// This is the only way for a guest to open a TCP connection on the host.
	// The mark lets the Docker Engine API refuse it.
	if err := guestguard.MarkProcess(); err != nil {
		t.P.k.Unsupported("connect: " + err.Error())
		return errno(EACCES)
	}
	hostDst := dst
	if dns { // large answers; the names of containers never need it
		hostDst = n.upstreamDNS("")[0] // the name is not known yet
	} else if n.isHost(dst.Addr()) {
		hostDst = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), dst.Port())
	}
	peer, isPeer, inNet := n.peer(dst.Addr())
	if inNet && !isPeer && !shared {
		return errno(EHOSTUNREACH)
	}
	own := n.sourceFor(dst.Addr())
	if shared {
		own = n.sharedSource(dst.Addr())
	}
	s.mu.Lock()
	s.state = ssConnecting
	s.connFailed = false
	s.remote = sa
	if port := s.local.ap.Port(); port == 0 || s.local.ap.Addr().IsUnspecified() {
		if port == 0 {
			n.mu.Lock()
			port = n.ephemeral()
			n.mu.Unlock()
		}
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(own, port)}
		if s.family == AF_INET6 && own.Is4() {
			s.local.ap = netip.AddrPortFrom(netip.AddrFrom16(own.As16()), port)
		}
	}
	src := s.local.ap
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		var c net.Conn
		var err error
		if shared {
			if c, err = n.dialShared(netip.AddrPortFrom(own, src.Port()), dst.Port()); err != nil && serve != nil {
				var host net.Conn
				c, host = net.Pipe()
				err = nil
				s.mu.Lock()
				s.hostPeer = true
				s.mu.Unlock()
				go serve(host)
			}
		} else if isPeer {
			c, err = dialPeer(peer, peerTCP, netip.AddrPortFrom(own, src.Port()), dst.Port())
		} else {
			d := net.Dialer{Timeout: 75 * time.Second}
			c, err = d.Dial("tcp", hostDst.String())
		}
		s.mu.Lock()
		if s.state == ssClosed {
			s.mu.Unlock()
			if c != nil {
				c.Close()
			}
			close(done)
			return
		}
		if err != nil {
			s.connErr = hostErrno(err)
			s.soErr = s.connErr
			s.state = ssBound
			s.connFailed = true
		} else {
			if tc, ok := c.(*net.TCPConn); ok {
				tc.SetNoDelay(true)
			}
			s.attachConn(c)
		}
		s.mu.Unlock()
		s.q.Notify()
		close(done)
	}()
	if f.NonBlock() {
		return errno(EINPROGRESS)
	}
	return t.waitConnect(s, done, EINPROGRESS)
}

// waitConnect waits until the connection that s makes is there or failed
// (done). It returns late when SO_SNDTIMEO is up first. A signal interrupts
// it, not the connection: the next connect waits on (socket.dialing).
func (t *Thread) waitConnect(s *socket, done chan struct{}, late Errno) uint64 {
	dl := deadlineFrom(sockTimeout(s.sndTimeo.Load()))
	for {
		select {
		case <-done:
			s.mu.Lock()
			e := s.connErr
			s.connErr, s.soErr, s.dialing = 0, 0, nil
			if e == 0 && s.state != ssConnected {
				e = ECONNABORTED // SO_ERROR told why already
			}
			s.mu.Unlock()
			if e != 0 {
				return errno(e)
			}
			return 0
		default:
		}
		wait := dl.remaining()
		if wait == 0 {
			return errno(late)
		}
		if err := t.Block(done, wait); err == EINTR {
			s.mu.Lock()
			s.dialing = done
			s.mu.Unlock()
			return errno(sockInterrupted(s.sndTimeo.Load()))
		}
	}
}

// ensureUDP opens the host UDP socket backing s.
func (t *Thread) ensureUDP(s *socket) { s.openUDP() }

func (s *socket) openUDP() {
	if s.udp != nil {
		return
	}
	c, pub := s.listenPublishedUDP()
	if c == nil {
		var err error
		if c, err = net.ListenUDP("udp", nil); err != nil {
			return
		}
	}
	s.udp = c
	if pub {
		s.pubPeers = map[uint16]netip.AddrPort{}
	}
	if s.local.ap.Port() == 0 {
		n := s.k.net()
		n.mu.Lock()
		port := n.ephemeral()
		n.udp[port] = append(n.udp[port], s)
		n.mu.Unlock()
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(n.IP, port)}
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			k, from, err := c.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			s.k.traffic.rx(k)
			var gw netip.Addr
			if pub {
				gw = s.k.net().Gateway
			}
			s.mu.Lock()
			if pub {
				if len(s.pubPeers) >= maxPubPeers {
					clear(s.pubPeers)
				}
				s.pubPeers[from.Port()] = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
				from = netip.AddrPortFrom(gw, from.Port())
			}
			d := datagram{data: append([]byte(nil), buf[:k]...), from: sockAddr{family: s.family, ap: from}}
			if !s.dgramsFull(k) {
				s.pushDgram(d)
			}
			s.mu.Unlock()
			s.q.Notify()
		}
	}()
}

// maxPubPeers bounds socket.pubPeers. When it is full it starts over, and
// answers to the clients that it forgot go nowhere, as with a NAT that
// forgets.
const maxPubPeers = 4096

// listenPublishedUDP opens the host socket for a UDP socket whose port is
// published, and records its address. It returns nil if the port is not
// published or cannot be listened on.
func (s *socket) listenPublishedUDP() (*net.UDPConn, bool) {
	port := s.local.ap.Port()
	if port == 0 {
		return nil, false
	}
	n := s.k.net()
	n.mu.Lock()
	hostAddr, published := n.PublishUDP[port]
	n.mu.Unlock()
	if !published {
		return nil, false
	}
	a, err := net.ResolveUDPAddr("udp", hostAddr)
	if err != nil {
		s.k.Unsupported("publish " + hostAddr + "/udp: " + err.Error())
		return nil, false
	}
	c, err := net.ListenUDP("udp", a)
	if err != nil {
		s.k.Unsupported("publish " + hostAddr + "/udp: " + err.Error())
		return nil, false
	}
	n.mu.Lock()
	n.boundUDP[port] = c.LocalAddr().String()
	n.mu.Unlock()
	return c, true
}

// publishedPeer returns the client that sent a datagram to a published UDP
// port from dst, which is where the container saw it come from.
func (s *socket) publishedPeer(n *NetConfig, dst netip.AddrPort) (netip.AddrPort, bool) {
	if !n.isHost(dst.Addr()) {
		return netip.AddrPort{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	to, ok := s.pubPeers[dst.Port()]
	return to, ok && s.udp != nil
}

// send transmits data on a socket.
func (t *Thread) sockSend(s *socket, f *File, data []byte, flags int, to *sockAddr, anc []*File) (int, error) {
	nonblock := f.NonBlock() || flags&MSG_DONTWAIT != 0
	if !s.stream() {
		return t.sendDgram(s, data, to, anc, nonblock)
	}
	s.mu.Lock()
	if s.state != ssConnected {
		st, failed := s.state, s.connFailed
		var e Errno
		if failed {
			// The error of the connect once (ECONNREFUSED...), then
			// EPIPE, as on a closed socket. Not ENOTCONN, which TLS
			// libraries take for a connect still going and try again.
			e, s.soErr, s.connErr = s.soErr, 0, 0
		}
		s.mu.Unlock()
		switch {
		case failed && e != 0:
			return 0, e
		case failed:
			if flags&MSG_NOSIGNAL == 0 {
				t.signalThread(SigInfo{Signo: SIGPIPE})
			}
			return 0, EPIPE
		case st == ssConnecting:
			return 0, EAGAIN
		}
		return 0, ENOTCONN
	}
	if s.shutWr {
		s.mu.Unlock()
		if flags&MSG_NOSIGNAL == 0 {
			t.signalThread(SigInfo{Signo: SIGPIPE})
		}
		return 0, EPIPE
	}
	peer, conn := s.peer, s.conn
	s.mu.Unlock()
	if conn != nil {
		ch := make(chan struct{}, 1)
		s.q.Subscribe(ch)
		defer s.q.Unsubscribe(ch)
		for {
			s.mu.Lock()
			if s.soErr != 0 {
				e := s.soErr
				s.mu.Unlock()
				if e == EPIPE && flags&MSG_NOSIGNAL == 0 {
					t.signalThread(SigInfo{Signo: SIGPIPE})
				}
				return 0, e
			}
			if s.txLen < sockBufSize && s.tx != nil {
				s.txLen += len(data)
				s.tx <- append([]byte(nil), data...)
				s.mu.Unlock()
				return len(data), nil
			}
			s.mu.Unlock()
			if nonblock {
				return 0, EAGAIN
			}
			if err := t.Block(ch, sockTimeout(s.sndTimeo.Load())); err == EINTR {
				return 0, sockInterrupted(s.sndTimeo.Load())
			} else if err == ETIMEDOUT {
				return 0, EAGAIN
			}
		}
	}
	if peer == nil {
		return 0, ENOTCONN
	}
	rx := peer.rx
	packets := s.typ == SOCK_SEQPACKET
	if packets && len(data) > sockBufSize {
		return 0, EMSGSIZE
	}
	ch := make(chan struct{}, 1)
	peer.q.Subscribe(ch)
	defer peer.q.Unsubscribe(ch)
	sent := 0
	for sent < len(data) || len(data) == 0 {
		peer.mu.Lock()
		closed := peer.state == ssClosed || peer.shutRd
		peer.mu.Unlock()
		if closed {
			if sent > 0 {
				return sent, nil
			}
			if flags&MSG_NOSIGNAL == 0 {
				t.signalThread(SigInfo{Signo: SIGPIPE})
			}
			return 0, EPIPE
		}
		rx.mu.Lock()
		space := sockBufSize - len(rx.data)
		if packets && space < len(data) {
			space = 0 // a message is never split
		}
		if space > 0 || len(data) == 0 {
			k := min(space, len(data)-sent)
			if len(anc) > 0 || (s.family == AF_UNIX && peer.passCred) {
				r := rights{at: len(rx.data), files: anc}
				if peer.passCred {
					c := s.cred
					r.cred = &c
				}
				rx.anc = append(rx.anc, r)
				anc = nil
			}
			rx.data = append(rx.data, data[sent:sent+k]...)
			if packets {
				rx.sizes = append(rx.sizes, k)
			}
			rx.mu.Unlock()
			sent += k
			peer.q.Notify()
			if len(data) == 0 {
				break
			}
			continue
		}
		rx.mu.Unlock()
		if nonblock {
			if sent > 0 {
				return sent, nil
			}
			return 0, EAGAIN
		}
		if err := t.Block(ch, sockTimeout(s.sndTimeo.Load())); err != nil {
			if sent > 0 {
				return sent, nil
			}
			if err == ETIMEDOUT {
				return 0, EAGAIN
			}
			return 0, sockInterrupted(s.sndTimeo.Load())
		}
	}
	return sent, nil
}

func (t *Thread) sendDgram(s *socket, data []byte, to *sockAddr, anc []*File, nonblock bool) (int, error) {
	s.mu.Lock()
	dst := s.remote
	connected := s.state == ssConnected
	peer := s.peer
	s.mu.Unlock()
	if to != nil && to.family != AF_UNSPEC {
		dst = *to
		peer = nil
	} else if !connected {
		return 0, EDESTADDRREQ
	}
	if s.family == AF_UNIX {
		if peer == nil {
			if dst.path == "" {
				return 0, ENOTCONN
			}
			if dst.path[0] == 0 {
				n := t.P.k.net()
				n.mu.Lock()
				peer = n.unixAbs[dst.path]
				n.mu.Unlock()
			} else {
				ino, err := t.lookupAt(AT_FDCWD, dst.path, true, 0)
				if err != nil {
					return 0, err
				}
				if err := t.access(ino, 2); err != nil {
					return 0, err
				}
				peer, _ = ino.Socket.(*socket)
			}
		}
		if peer == nil {
			return 0, ECONNREFUSED
		}
		// A receiver that does not read makes the sender wait, as in
		// Linux; it is woken when one is taken (popDgram).
		var ch chan struct{}
		for {
			peer.mu.Lock()
			if peer.state == ssClosed {
				peer.mu.Unlock()
				return 0, ECONNREFUSED
			}
			if !peer.dgramsFull(len(data)) {
				break
			}
			if peer.waitSend == nil {
				peer.waitSend = map[*socket]struct{}{}
			}
			peer.waitSend[s] = struct{}{} // for poll and epoll too
			peer.mu.Unlock()
			if nonblock {
				return 0, EAGAIN
			}
			if ch == nil {
				ch = make(chan struct{}, 1)
				peer.q.Subscribe(ch)
				defer peer.q.Unsubscribe(ch)
				continue // it may have been read meanwhile
			}
			if err := t.Block(ch, sockTimeout(s.sndTimeo.Load())); err == EINTR {
				return 0, sockInterrupted(s.sndTimeo.Load())
			} else if err == ETIMEDOUT {
				return 0, EAGAIN
			}
		}
		d := datagram{data: append([]byte(nil), data...), from: s.local, anc: anc}
		if peer.passCred {
			d.cred = &[3]uint32{uint32(t.P.PID), t.P.Creds.UID, t.P.Creds.GID}
		}
		peer.pushDgram(d)
		peer.mu.Unlock()
		peer.q.Notify()
		return len(data), nil
	}
	n := t.P.k.net()
	if to, ok := s.publishedPeer(n, dst.ap); ok { // an answer to a client of a published port
		k, err := s.udp.WriteToUDPAddrPort(data, to)
		if err != nil {
			return 0, hostErrno(err)
		}
		s.k.traffic.tx(k)
		return k, nil
	}
	if n.isDNS(dst.ap) {
		t.ensureUDP(s) // gives it a port
		n.queryDNS(s, dst.ap, append([]byte(nil), data...))
		return len(data), nil
	}
	if a := dst.ap.Addr().Unmap(); a.IsMulticast() || n.broadcast(a) {
		err := t.sendGroup(s, dst.ap, data)
		if err != nil || !a.IsMulticast() || a.Is6() || n.Isolated {
			return len(data), err
		}
		// The host's network too, as far as it takes it.
		t.ensureUDP(s)
		if s.udp != nil {
			if k, err := s.udp.WriteToUDPAddrPort(data, netip.AddrPortFrom(a, dst.ap.Port())); err == nil {
				s.k.traffic.tx(k)
			}
		}
		return len(data), nil
	}
	if n.isLocal(dst.ap.Addr()) {
		target := n.udpFor(dst.ap.Port(), netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), s.local.ap.Port()))
		if target != nil {
			if s.local.ap.Port() == 0 {
				t.ensureUDP(s)
			}
			target.mu.Lock()
			if !target.dgramsFull(len(data)) { // else lost, as UDP is
				target.pushDgram(datagram{data: append([]byte(nil), data...), from: sockAddr{family: target.family, ap: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), s.local.ap.Port())}})
			}
			target.mu.Unlock()
			target.q.Notify()
			return len(data), nil
		}
		t.ensureUDP(s) // gives it a port
		if n.sendShared(netip.AddrPortFrom(n.sharedSource(dst.ap.Addr()), s.local.ap.Port()), dst.ap, data) {
			return len(data), nil
		}
	}
	if n.Isolated {
		return 0, ENETUNREACH
	}
	t.ensureUDP(s)
	if s.udp == nil {
		return 0, ENETUNREACH
	}
	if _, _, inNet := n.peer(dst.ap.Addr()); inNet {
		if err := t.P.k.sendPeer(s.local.ap.Port(), dst.ap, data); err != nil {
			return 0, err
		}
		return len(data), nil
	}
	hostDst := dst.ap
	if n.isHost(hostDst.Addr()) {
		hostDst = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), hostDst.Port())
	}
	hostDst = netip.AddrPortFrom(hostDst.Addr().Unmap(), hostDst.Port())
	s.mu.Lock()
	tooBig := s.pmtuError(dst.ap, len(data))
	s.mu.Unlock()
	if tooBig {
		return 0, EMSGSIZE
	}
	k, err := s.udp.WriteToUDPAddrPort(data, hostDst)
	if err != nil {
		return 0, hostErrno(err)
	}
	s.k.traffic.tx(k)
	s.mu.Lock()
	ttl := s.probeTTL(dst.ap.Addr())
	s.mu.Unlock()
	if ttl > 0 {
		go s.probeUDP(dst.ap, data, ttl) // a traceroute's: what it meets on the way
	}
	return k, nil
}

// received is what sockRecv returns.
type received struct {
	n     int       // bytes in the buffer
	full  int       // length of the message, which may not have fit
	from  *sockAddr // of a datagram
	anc   []rights
	flags int // for msg_flags
}

// sockRecv receives into p.
func (t *Thread) sockRecv(s *socket, f *File, p []byte, flags int) (received, error) {
	r, err := t.sockRecvSome(s, f, p, flags)
	if flags&MSG_WAITALL == 0 || flags&MSG_PEEK != 0 || s.typ != SOCK_STREAM || err != nil || r.n == 0 {
		return r, err
	}
	for r.n < len(p) && len(r.anc) == 0 {
		more, err := t.sockRecvSome(s, f, p[r.n:], flags)
		if err != nil || more.n == 0 {
			break // a later call reports the error
		}
		r.n, r.full, r.anc = r.n+more.n, r.full+more.n, more.anc
	}
	return r, nil
}

func (t *Thread) sockRecvSome(s *socket, f *File, p []byte, flags int) (received, error) {
	nonblock := f.NonBlock() || flags&MSG_DONTWAIT != 0
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	// Files that are only looked at get descriptors of their own.
	peeked := func(anc []rights) []rights {
		if flags&MSG_PEEK != 0 {
			for _, r := range anc {
				for _, f := range r.files {
					f.IncRef()
				}
			}
		}
		return anc
	}
	for {
		s.mu.Lock()
		if !s.stream() {
			if len(s.dgrams) > 0 {
				d := s.dgrams[0]
				if flags&MSG_PEEK == 0 {
					s.popDgram()
				}
				s.mu.Unlock()
				if flags&MSG_PEEK == 0 {
					s.q.Notify() // senders that wait for room
				}
				r := received{n: copy(p, d.data), full: len(d.data), from: &d.from}
				if r.n < r.full {
					r.flags |= MSG_TRUNC
				}
				if len(d.anc) > 0 || d.cred != nil {
					r.anc = peeked([]rights{{files: d.anc, cred: d.cred}})
				}
				return r, nil
			}
			if e := s.soErr; e != 0 {
				s.soErr = 0
				s.mu.Unlock()
				return received{}, e
			}
			s.mu.Unlock()
		} else {
			st := s.state
			s.mu.Unlock()
			if st != ssConnected && st != ssClosed {
				if st == ssConnecting && !nonblock {
					goto wait
				}
				if st == ssConnecting {
					return received{}, EAGAIN
				}
				return received{}, ENOTCONN
			}
			rx := s.rx
			rx.mu.Lock()
			if len(rx.data) > 0 || len(rx.sizes) > 0 {
				var r received
				taken := 0
				if len(rx.sizes) > 0 { // SOCK_SEQPACKET: a message, all of it
					taken = rx.sizes[0]
					r.n, r.full = copy(p, rx.data[:taken]), taken
					if r.n < taken {
						r.flags |= MSG_TRUNC
					}
					k := 0
					for k < len(rx.anc) && rx.anc[k].at == 0 {
						k++
					}
					if r.anc = rx.anc[:k:k]; flags&MSG_PEEK == 0 {
						rx.anc, rx.sizes = rx.anc[k:], rx.sizes[1:]
					}
				} else {
					n := copy(p, rx.data)
					// Don't merge across an ancillary boundary.
					left := rx.anc
					for len(left) > 0 && left[0].at < n {
						if left[0].at > 0 && len(r.anc) == 0 {
							n = left[0].at
							break
						}
						r.anc = append(r.anc, left[0])
						left = left[1:]
						if len(left) > 0 && left[0].at < n {
							n = left[0].at
							break
						}
					}
					r.n, r.full, taken = n, n, n
					if flags&MSG_PEEK == 0 {
						rx.anc = left
					}
				}
				if flags&MSG_PEEK == 0 {
					rx.data = rx.data[taken:]
					for i := range rx.anc {
						rx.anc[i].at -= taken
					}
				}
				r.anc = peeked(r.anc)
				rx.mu.Unlock()
				s.q.Notify()
				if s.peer != nil {
					s.peer.q.Notify()
				}
				return r, nil
			}
			rx.mu.Unlock()
			s.mu.Lock()
			if e := s.soErr; e == ECONNRESET {
				s.soErr = 0
				s.mu.Unlock()
				return received{}, e
			}
			s.mu.Unlock()
			rx.mu.Lock()
			eof := len(rx.data) == 0 && len(rx.sizes) == 0 && (rx.eof || s.shutRd || st == ssClosed)
			rx.mu.Unlock()
			if eof {
				return received{}, nil
			}
		}
	wait:
		if nonblock {
			return received{}, EAGAIN
		}
		if err := t.Block(ch, sockTimeout(s.rcvTimeo.Load())); err != nil {
			if err == ETIMEDOUT {
				return received{}, EAGAIN
			}
			return received{}, sockInterrupted(s.rcvTimeo.Load())
		}
	}
}

func (s *socket) Read(t *Thread, f *File, p []byte) (int, error) {
	r, err := t.sockRecv(s, f, p, 0)
	dropRights(r.anc)
	return r.n, err
}

func (s *socket) Write(t *Thread, f *File, p []byte) (int, error) {
	return t.sockSend(s, f, p, 0, nil, nil)
}

func dropRights(anc []rights) {
	for _, r := range anc {
		for _, f := range r.files {
			f.DecRef()
		}
	}
}

func (s *socket) Ioctl(t *Thread, f *File, cmd, arg uint64) (uint64, error) {
	switch cmd {
	case FIONREAD:
		s.rx.mu.Lock()
		n := len(s.rx.data)
		s.rx.mu.Unlock()
		s.mu.Lock()
		if !s.stream() && len(s.dgrams) > 0 {
			n = len(s.dgrams[0].data)
		}
		s.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	case TIOCOUTQ: // SIOCOUTQ
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(s.unsent()))
		return 0, t.P.MM.CopyOut(arg, b[:])
	case 0x8912, 0x8915, 0x8913, 0x8927, 0x8921, 0x8933, 0x8942, 0x891b, 0x8919, // SIOCGIFCONF/ADDR/FLAGS/HWADDR/MTU/INDEX
		0x8910,                                         // SIOCGIFNAME
		0x8914, 0x8916, 0x891c, 0x8922, 0x8924, 0x8943: // SIOCSIF*
		return t.ifIoctl(cmd, arg)
	}
	return 0, ENOTTY
}

// unsent is SIOCOUTQ: what was written and the other end has not received
// yet. To the host, the data that bacon has still to hand over and the host
// socket's own queue (what close with SO_LINGER waits for); in the kernel,
// what the peer has not read, as for Linux's Unix sockets.
func (s *socket) unsent() int {
	s.mu.Lock()
	n, conn, peer := s.txLen, s.conn, s.peer
	s.mu.Unlock()
	if conn != nil {
		if q, ok := hostUnsent(conn); ok {
			n += q
		}
	} else if peer != nil && s.stream() {
		peer.rx.mu.Lock()
		n += len(peer.rx.data)
		peer.rx.mu.Unlock()
	}
	return n
}

func (t *Thread) sysSendto(fd int, buf, length uint64, flags int, addr, alen uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	data := make([]byte, min(length, 1<<20))
	if err := t.P.MM.CopyIn(buf, data); err != nil {
		return errno(EFAULT)
	}
	var to *sockAddr
	if addr != 0 {
		sa, err := t.readSockaddr(addr, alen)
		if err != nil {
			return errno(err)
		}
		to = &sa
	}
	n, err := t.sockSend(s, f, data, flags, to, nil)
	if err != nil {
		return errno(err)
	}
	return uint64(n)
}

func (t *Thread) sysRecvfrom(fd int, buf, length uint64, flags int, addr, lenp uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if flags&MSG_ERRQUEUE != 0 {
		// The data of the first error, without its address (sockerr.go).
		s.mu.Lock()
		if len(s.errq) == 0 {
			s.mu.Unlock()
			return errno(EAGAIN)
		}
		e := s.errq[0]
		s.errq = s.errq[1:]
		s.mu.Unlock()
		n := min(uint64(len(e.data)), length)
		if t.P.MM.CopyOut(buf, e.data[:n]) != nil {
			return errno(EFAULT)
		}
		return n
	}
	p := make([]byte, min(length, 1<<20))
	r, err := t.sockRecv(s, f, p, flags)
	dropRights(r.anc)
	if err != nil {
		return errno(err)
	}
	if err := t.P.MM.CopyOut(buf, p[:r.n]); err != nil {
		return errno(EFAULT)
	}
	if from := r.from; from != nil && addr != 0 {
		t.writeSockaddr(addr, lenp, encodeSockaddr(from.family, from.ap, from.path))
	} else if addr != 0 && lenp != 0 {
		t.P.MM.CopyOut(lenp, []byte{0, 0, 0, 0})
	}
	if flags&MSG_TRUNC != 0 {
		return uint64(r.full)
	}
	return uint64(r.n)
}

func (t *Thread) sysSendmsg(fd int, msg uint64, flags int) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	var h [56]byte
	if err := t.P.MM.CopyIn(msg, h[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	name, namelen := le.Uint64(h[0:]), uint64(le.Uint32(h[8:]))
	iov, iovlen := le.Uint64(h[16:]), le.Uint64(h[24:])
	ctl, ctllen := le.Uint64(h[32:]), le.Uint64(h[40:])
	vec, err := t.readIovec(iov, int(iovlen))
	if err != nil {
		return errno(err)
	}
	data, err := t.gather(vec, 1<<20) // as much as sendto takes
	if err != nil {
		return errno(err)
	}
	var to *sockAddr
	if name != 0 && namelen > 0 {
		sa, err := t.readSockaddr(name, namelen)
		if err != nil {
			return errno(err)
		}
		to = &sa
	}
	var anc []*File
	if ctl != 0 && ctllen > 0 {
		cb := make([]byte, min(ctllen, 1<<16))
		if err := t.P.MM.CopyIn(ctl, cb); err != nil {
			return errno(EFAULT)
		}
		for off := 0; off+16 <= len(cb); {
			clen := int(le.Uint64(cb[off:]))
			level := int(int32(le.Uint32(cb[off+8:])))
			typ := int(int32(le.Uint32(cb[off+12:])))
			if clen < 16 || off+clen > len(cb) {
				break
			}
			if level == SOL_SOCKET && typ == SCM_RIGHTS {
				for p := off + 16; p+4 <= off+clen; p += 4 {
					cf, err := t.getFile(int(int32(le.Uint32(cb[p:]))))
					if err != nil {
						for _, x := range anc {
							x.DecRef()
						}
						return errno(EBADF)
					}
					anc = append(anc, cf)
				}
			}
			off += (clen + 7) &^ 7
		}
	}
	n, err := t.sockSend(s, f, data, flags, to, anc)
	if err != nil {
		for _, x := range anc {
			x.DecRef()
		}
		return errno(err)
	}
	return uint64(n)
}

func (t *Thread) sysRecvmsg(fd int, msg uint64, flags int) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	if flags&MSG_ERRQUEUE != 0 {
		return t.recvErr(&s.errq, s.mu.Lock, s.mu.Unlock, msg)
	}
	var h [56]byte
	if err := t.P.MM.CopyIn(msg, h[:]); err != nil {
		return errno(EFAULT)
	}
	le := binary.LittleEndian
	name, namelen := le.Uint64(h[0:]), le.Uint32(h[8:])
	iov, iovlen := le.Uint64(h[16:]), le.Uint64(h[24:])
	ctl, ctllen := le.Uint64(h[32:]), le.Uint64(h[40:])
	vec, err := t.readIovec(iov, int(iovlen))
	if err != nil {
		return errno(err)
	}
	total := uint64(0)
	for _, v := range vec {
		total += v[1]
	}
	p := make([]byte, min(total, 1<<20))
	r, err := t.sockRecv(s, f, p, flags)
	if err != nil {
		return errno(err)
	}
	n, from, anc := r.n, r.from, r.anc
	off := 0
	for _, v := range vec {
		if off >= n {
			break
		}
		k := min(int(v[1]), n-off)
		if err := t.P.MM.CopyOut(v[0], p[off:off+k]); err != nil {
			dropRights(anc)
			return errno(EFAULT)
		}
		off += k
	}
	if name != 0 {
		var sa []byte
		if from != nil {
			sa = encodeSockaddr(from.family, from.ap, from.path)
		} else if s.family == AF_UNIX {
			sa = encodeSockaddr(AF_UNIX, netip.AddrPort{}, "")
		}
		k := min(len(sa), int(namelen))
		t.P.MM.CopyOut(name, sa[:k])
		le.PutUint32(h[8:], uint32(len(sa)))
	}
	// Ancillary data.
	var cbuf []byte
	cloexec := flags&MSG_CMSG_CLOEXEC != 0
	for _, r := range anc {
		if len(r.files) > 0 {
			var fds []byte
			for _, af := range r.files {
				nfd, err := t.FDs().Install(af, 0, cloexec, t.P.fdLimit())
				if err != nil {
					continue
				}
				var b [4]byte
				le.PutUint32(b[:], uint32(nfd))
				fds = append(fds, b[:]...)
			}
			c := make([]byte, 16+len(fds))
			le.PutUint64(c[0:], uint64(16+len(fds)))
			le.PutUint32(c[8:], SOL_SOCKET)
			le.PutUint32(c[12:], SCM_RIGHTS)
			copy(c[16:], fds)
			for len(c)%8 != 0 {
				c = append(c, 0)
			}
			cbuf = append(cbuf, c...)
		}
		if r.cred != nil {
			c := make([]byte, 32)
			le.PutUint64(c[0:], 28)
			le.PutUint32(c[8:], SOL_SOCKET)
			le.PutUint32(c[12:], SCM_CREDENTIALS)
			le.PutUint32(c[16:], r.cred[0])
			le.PutUint32(c[20:], r.cred[1])
			le.PutUint32(c[24:], r.cred[2])
			cbuf = append(cbuf, c...)
		}
	}
	mflags := uint32(r.flags)
	if uint64(len(cbuf)) > ctllen {
		cbuf = cbuf[:ctllen]
		mflags |= MSG_CTRUNC
	}
	if ctl != 0 && len(cbuf) > 0 {
		t.P.MM.CopyOut(ctl, cbuf)
	}
	le.PutUint64(h[40:], uint64(len(cbuf)))
	le.PutUint32(h[48:], mflags)
	t.P.MM.CopyOut(msg, h[:])
	if flags&MSG_TRUNC != 0 {
		return uint64(r.full)
	}
	return uint64(n)
}

// sysRecvmmsg receives several messages. The timeout is only looked at after
// each of them, as on Linux.
func (t *Thread) sysRecvmmsg(fd int, vec, vlen uint64, flags int, timeout uint64) uint64 {
	d, err := t.readTimeout(timeout)
	if err != nil {
		return errno(err)
	}
	if timeout == 0 {
		d = -1
	}
	dl := deadlineFrom(d)
	one := flags&MSG_WAITFORONE != 0
	flags &^= MSG_WAITFORONE
	cnt := uint64(0)
	for cnt < min(vlen, 1024) {
		r := t.sysRecvmsg(fd, vec+cnt*64, flags)
		if int64(r) < 0 {
			if cnt == 0 {
				return r
			}
			break
		}
		if t.P.MM.CopyOut(vec+cnt*64+56, binary.LittleEndian.AppendUint32(nil, uint32(r))) != nil {
			return errno(EFAULT)
		}
		cnt++
		if one {
			flags |= MSG_DONTWAIT
		}
		if d >= 0 && dl.remaining() == 0 {
			break
		}
	}
	if timeout != 0 && d >= 0 {
		// The time that is left, as Linux's __sys_recvmmsg writes back.
		left := max(dl.remaining(), 0)
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:], uint64(left/time.Second))
		binary.LittleEndian.PutUint64(b[8:], uint64(left%time.Second))
		if t.P.MM.CopyOut(timeout, b[:]) != nil {
			return errno(EFAULT)
		}
	}
	return cnt
}

func (t *Thread) sysShutdown(fd, how int) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	s.mu.Lock()
	if s.state != ssConnected {
		s.mu.Unlock()
		return errno(ENOTCONN)
	}
	if how == SHUT_RD || how == SHUT_RDWR {
		s.shutRd = true
	}
	var peer *socket
	var tx chan []byte
	if how == SHUT_WR || how == SHUT_RDWR {
		if !s.shutWr {
			s.shutWr = true
			peer = s.peer
			tx = s.tx
			s.tx = nil
		}
	}
	s.mu.Unlock()
	if peer != nil {
		peer.rx.mu.Lock()
		peer.rx.eof = true
		peer.rx.mu.Unlock()
		peer.q.Notify()
	}
	if tx != nil {
		close(tx)
	}
	s.q.Notify()
	return 0
}

func (t *Thread) sysGetsockname(fd int, addr, lenp uint64, peer bool) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	s.mu.Lock()
	sa := s.local
	if peer {
		if s.state != ssConnected {
			s.mu.Unlock()
			return errno(ENOTCONN)
		}
		sa = s.remote
	}
	fam := s.family
	s.mu.Unlock()
	var b []byte
	if fam == AF_UNIX {
		b = encodeSockaddr(AF_UNIX, netip.AddrPort{}, sa.path)
	} else if fam == AF_VSOCK {
		b = encodeVsockAddr(sa)
	} else {
		ap := sa.ap
		if !ap.IsValid() {
			ap = netip.AddrPortFrom(unspecified(fam), 0)
		}
		b = encodeSockaddr(fam, ap, "")
	}
	return errno(t.writeSockaddr(addr, lenp, b))
}

func (t *Thread) netSyscall(nr, a0, a1, a2, a3, a4, a5 uint64) (uint64, bool) {
	i := func(v uint64) int { return int(int32(v)) }
	switch nr {
	case SYS_SOCKET:
		return t.sysSocket(i(a0), i(a1), i(a2)), true
	case SYS_SOCKETPAIR:
		return t.sysSocketpair(i(a0), i(a1), i(a2), a3), true
	case SYS_BIND:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.bind(t, a1, a2), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.bind(t, a1, a2), true
		}
		return t.sysBind(i(a0), a1, a2), true
	case SYS_LISTEN:
		return t.sysListen(i(a0), i(a1)), true
	case SYS_ACCEPT:
		return t.sysAccept(i(a0), a1, a2, 0), true
	case SYS_ACCEPT4:
		return t.sysAccept(i(a0), a1, a2, i(a3)), true
	case SYS_CONNECT:
		return t.sysConnect(i(a0), a1, a2), true
	case SYS_GETSOCKNAME:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.getsockname(t, a1, a2), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.getsockname(t, a1, a2), true
		}
		return t.sysGetsockname(i(a0), a1, a2, false), true
	case SYS_GETPEERNAME:
		return t.sysGetsockname(i(a0), a1, a2, true), true
	case SYS_SENDTO:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.sendto(t, a1, a2), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.sendto(t, a1, a2, a4, a5), true
		}
		return t.sysSendto(i(a0), a1, a2, i(a3), a4, a5), true
	case SYS_RECVFROM:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.recvfrom(t, a1, a2, a4, a5, i(a3), t.fdNonBlock(i(a0))), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.recvfrom(t, a1, a2, a4, a5, i(a3), t.fdNonBlock(i(a0))), true
		}
		return t.sysRecvfrom(i(a0), a1, a2, i(a3), a4, a5), true
	case SYS_SENDMSG:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.sendmsg(t, a1), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.sendmsg(t, a1), true
		}
		return t.sysSendmsg(i(a0), a1, i(a2)), true
	case SYS_RECVMSG:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.recvmsg(t, a1, i(a2), t.fdNonBlock(i(a0))), true
		}
		if p, ok := t.msgFile(i(a0)); ok {
			return p.recvmsg(t, a1, i(a2), t.fdNonBlock(i(a0))), true
		}
		return t.sysRecvmsg(i(a0), a1, i(a2)), true
	case SYS_SENDMMSG:
		// Send each message; return how many were sent.
		cnt := 0
		for j := uint64(0); j < a2; j++ {
			r := t.sysSendmsg(i(a0), a1+j*64, i(a3))
			if int64(r) < 0 {
				if cnt == 0 {
					return r, true
				}
				break
			}
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], uint32(r))
			t.P.MM.CopyOut(a1+j*64+56, b[:])
			cnt++
		}
		return uint64(cnt), true
	case SYS_RECVMMSG:
		return t.sysRecvmmsg(i(a0), a1, a2, i(a3), a4), true
	case SYS_SHUTDOWN:
		return t.sysShutdown(i(a0), i(a1)), true
	case SYS_SETSOCKOPT:
		return t.sysSetsockopt(i(a0), i(a1), i(a2), a3, a4), true
	case SYS_GETSOCKOPT:
		return t.sysGetsockopt(i(a0), i(a1), i(a2), a3, a4), true
	}
	return 0, false
}

func (s *socket) v6only() bool {
	if s.family != AF_INET6 {
		return false
	}
	b, ok := s.opts[[2]int{IPPROTO_IPV6, 26}]
	return ok && len(b) >= 4 && binary.LittleEndian.Uint32(b) != 0
}

// sharedHas reports whether a container that shares the network uses the
// address already. Sockets that share their port are not asked about.
func (n *NetConfig) sharedHas(s *socket, ap netip.AddrPort) bool {
	if ap.Port() == 0 || len(n.sharers()) == 0 {
		return false
	}
	s.mu.Lock()
	reuse := s.opt(SOL_SOCKET, SO_REUSEPORT) != 0 || !s.stream() && s.opt(SOL_SOCKET, SO_REUSEADDR) != 0
	s.mu.Unlock()
	if reuse {
		return false
	}
	kind := byte(sharedTCPPort)
	if !s.stream() {
		kind = sharedUDPPort
	}
	return n.takenByShared(kind, ap.Addr(), ap.Port())
}

// conflicts reports whether s may not listen on addr:port. Called with n.mu held.
func (n *NetConfig) conflicts(s *socket, addr netip.Addr, port uint16) bool {
	for _, o := range n.listeners[port] {
		if o == s {
			continue
		}
		oa := o.local.ap.Addr()
		sameFamily := o.family == s.family
		if !sameFamily {
			// Dual-stack v6 sockets also own the v4 port.
			v6 := o
			if s.family == AF_INET6 {
				v6 = s
			}
			if v6.v6only() {
				continue
			}
		}
		if (oa.IsUnspecified() || addr.IsUnspecified() || oa.Unmap() == addr.Unmap()) && !s.shares(o) {
			return true
		}
	}
	return false
}

func (n *NetConfig) removeListener(s *socket) {
	port := s.local.ap.Port()
	ls := n.listeners[port]
	for i, o := range ls {
		if o == s {
			ls = append(ls[:i:i], ls[i+1:]...)
			break
		}
	}
	if len(ls) == 0 {
		delete(n.listeners, port)
	} else {
		n.listeners[port] = ls
	}
}

// findListener picks the listener that accepts a connection to dst.
func (n *NetConfig) findListener(dst netip.AddrPort) *socket {
	n.mu.Lock()
	defer n.mu.Unlock()
	want := dst.Addr().Unmap()
	var exact, fallback []*socket
	for _, l := range n.listeners[dst.Port()] {
		la := l.local.ap.Addr()
		if !la.IsUnspecified() && la.Unmap() != want && !(la.IsLoopback() && want.IsLoopback()) {
			continue
		}
		if want.Is4() == (l.family == AF_INET) {
			exact = append(exact, l)
		} else if l.family == AF_INET6 && !l.v6only() {
			fallback = append([]*socket{l}, fallback...)
		} else {
			fallback = append(fallback, l)
		}
	}
	if len(exact) > 0 {
		return exact[n.turnLocked(len(exact))]
	}
	if len(fallback) > 0 {
		return fallback[0]
	}
	return nil
}

// turnLocked shares connections out among listeners with SO_REUSEPORT.
func (n *NetConfig) turnLocked(of int) int {
	n.turn++
	return int(n.turn % uint32(of))
}

// dgramBytes is how many bytes of datagrams may wait for one socket, with
// at most dgramQueue datagrams. One alone may be larger.
const dgramBytes = 4 * sockBufSize

// dgramsFull reports whether a datagram of n bytes finds no room in the
// queue of s. Called with s.mu held.
func (s *socket) dgramsFull(n int) bool {
	return len(s.dgrams) >= dgramQueue || len(s.dgrams) > 0 && s.dgramSize+n > dgramBytes
}

// pushDgram queues d. Called with s.mu held.
func (s *socket) pushDgram(d datagram) {
	s.dgrams = append(s.dgrams, d)
	s.dgramSize += len(d.data)
	s.dgramFull.Store(s.dgramsFull(0))
}

// popDgram takes the first datagram off the queue. Called with s.mu held.
func (s *socket) popDgram() {
	s.dgramSize = max(s.dgramSize-len(s.dgrams[0].data), 0)
	s.dgrams[0] = datagram{} // not kept by the array
	s.dgrams = s.dgrams[1:]
	if len(s.dgrams) == 0 {
		s.dgrams, s.dgramSize = nil, 0
	}
	if full := s.dgramsFull(0); full != s.dgramFull.Load() {
		s.dgramFull.Store(full)
	}
	if !s.dgramsFull(1) {
		s.wakeSenders()
	}
}

// wakeSenders notifies the senders that found the queue of s full. Called
// with s.mu held.
func (s *socket) wakeSenders() {
	for w := range s.waitSend {
		w.q.Notify()
	}
	s.waitSend = nil
}

// mayBindAddr reports whether bind may take address a: one of the container,
// unless the socket has IP_FREEBIND or IP_TRANSPARENT, as Linux without
// ip_nonlocal_bind. Multicast and broadcast addresses are for UDP to
// receive on. With the host's network, the container has the addresses of
// the host, which bacon does not know: any goes. With s.mu held.
func (s *socket) mayBindAddr(n *NetConfig, a netip.Addr) bool {
	a = a.Unmap()
	if n.HostNetwork != "" || !n.IP.IsValid() || n.isLocal(a) || a.IsMulticast() {
		return true
	}
	if a.Is4() && a.As4()[3] == 255 {
		return true // broadcast of a /24 or all
	}
	const SOL_IP, IP_FREEBIND, IP_TRANSPARENT = 0, 15, 19
	const SOL_IPV6, IPV6_TRANSPARENT, IPV6_FREEBIND = 41, 75, 78
	for _, o := range [][2]int{{SOL_IP, IP_FREEBIND}, {SOL_IP, IP_TRANSPARENT}, {SOL_IPV6, IPV6_FREEBIND}, {SOL_IPV6, IPV6_TRANSPARENT}} {
		if v := s.opts[o]; len(v) > 0 && v[0] != 0 {
			return true
		}
	}
	return false
}
