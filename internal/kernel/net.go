package kernel

import (
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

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
	SO_PROTOCOL   = 38
	SO_DOMAIN     = 39

	SCM_RIGHTS      = 1
	SCM_CREDENTIALS = 2

	MSG_OOB          = 0x1
	MSG_PEEK         = 0x2
	MSG_CTRUNC       = 0x8
	MSG_TRUNC        = 0x20
	MSG_DONTWAIT     = 0x40
	MSG_EOR          = 0x80
	MSG_WAITALL      = 0x100
	MSG_NOSIGNAL     = 0x4000
	MSG_CMSG_CLOEXEC = 0x40000000

	SHUT_RD   = 0
	SHUT_WR   = 1
	SHUT_RDWR = 2

	sockBufSize = 256 << 10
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
	// DNSServers are those of the container (docker run --dns); nil for
	// the default ones. Set before the first process starts.
	DNSServers []netip.Addr
	mu         sync.Mutex
	listeners  map[uint16][]*socket // TCP listeners by port
	bound      map[uint16]string    // published port -> host address listened on
	boundUDP   map[uint16]string    // the same for UDP
	udp        map[uint16]*socket   // bound UDP sockets
	unixAbs    map[string]*socket   // abstract unix namespace
	nextPort   uint16

	// See JoinNetwork.
	joined bool
	peerLn net.Listener
	own    []ownAddr                // all addresses of the container, the main one first
	peers  map[netip.Addr]Peer      // without the container itself
	names  map[string][]netip.Addr  // for the DNS server
	links  map[*peerLink]struct{}   // open for datagrams
	routes map[netip.Addr]*peerLink // those to send to a peer
	groups map[netip.Addr]*peerLink // likewise, for datagrams to groups (peerGroup)

	mcast map[netip.Addr]int // multicast groups joined, by how many sockets
}

func NewNetConfig() *NetConfig {
	return &NetConfig{
		IP:         netip.MustParseAddr("10.89.0.2"),
		Gateway:    netip.MustParseAddr("10.89.255.254"),
		Publish:    map[uint16]string{},
		PublishUDP: map[uint16]string{},
		boundUDP:   map[uint16]string{},
		listeners:  map[uint16][]*socket{},
		udp:        map[uint16]*socket{},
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
		if len(n.listeners[p]) == 0 && n.udp[p] == nil {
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
	anc  []rights
	q    *WaitQueue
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
	cred *[3]uint32 // SCM_CREDENTIALS (SOCK_SEQPACKET)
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
	k      *Kernel
	family int
	typ    int
	proto  int

	mu             sync.Mutex
	state          sockState
	local          sockAddr
	remote         sockAddr
	q              WaitQueue
	rx             *streamBuf // incoming stream data
	peer           *socket    // in-kernel peer
	conn           net.Conn   // host connection
	tx             chan []byte
	txLen          int
	txDone         chan struct{} // closed when writeLoop has written all and ended
	connErr        Errno
	shutRd, shutWr bool
	soErr          Errno

	// listening
	backlog   []*socket
	hostLn    net.Listener
	hostServe func(net.Conn) // answered by the host (ServeUnix)
	hostPeer  bool           // connected to host code by connectHostTCP: no network traffic
	incoming  bool           // accepted from outside of the container
	tap       atomic.Pointer[Tap]
	bound     *vfs.Inode
	flow      flow // while the kernel is watched

	// datagram
	dgrams []datagram
	udp    *net.UDPConn
	// pubPeers has the senders of datagrams to a published UDP port, by
	// source port, while the container sees them come from the host's
	// gateway address like the clients of published TCP ports. nil: the port
	// is not published.
	pubPeers map[uint16]netip.AddrPort
	groups   []*mcastGroup // multicast memberships
	queued   atomic.Int64  // bytes in dgrams of a SOCK_SEQPACKET socket

	opts     map[[2]int][]byte
	ino      atomic.Uint64 // its number; 0 until it has a descriptor
	cred     [3]uint32     // pid, uid, gid of creator
	peerCred [3]uint32
	passCred bool
	file     *File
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

// records reports whether a connected socket keeps the boundaries of what
// is sent (SOCK_SEQPACKET): its data is in dgrams, not in rx.
func (s *socket) records() bool { return s.typ == SOCK_SEQPACKET }

// queuedSpace is how many bytes of records may still be queued for s.
func (s *socket) queuedSpace() int { return sockBufSize - int(s.queued.Load()) }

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
		if len(s.rx.data) > 0 || s.rx.eof || s.shutRd || s.records() && len(s.dgrams) > 0 {
			r |= POLLIN
		}
		if s.rx.eof {
			r |= POLLRDHUP
		}
		s.rx.mu.Unlock()
		if !s.shutWr {
			if s.peer != nil && s.records() {
				if s.peer.queuedSpace() > 0 {
					r |= POLLOUT
				}
			} else if s.peer != nil {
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
		} else {
			r |= POLLOUT | POLLHUP
		}
	case ssClosed:
		r |= POLLHUP | POLLIN
	}
	if !s.stream() && s.state == ssConnected {
		r = POLLOUT
		if len(s.dgrams) > 0 {
			r |= POLLIN
		}
	}
	if s.soErr != 0 || s.connErr != 0 {
		r |= POLLERR
	}
	return r & (mask | POLLERR | POLLHUP)
}

func (s *socket) Release() {
	s.mu.Lock()
	st := s.state
	s.state = ssClosed
	peer := s.peer
	conn := s.conn
	ln := s.hostLn
	udp := s.udp
	backlog := s.backlog
	s.backlog = nil
	tx, sending := s.tx, s.shutWr
	s.tx = nil
	abort := st == ssConnected && s.abortive()
	s.mu.Unlock()
	s.leaveGroups()
	n := s.k.net()
	n.mu.Lock()
	if st == ssListening && s.family != AF_UNIX {
		n.removeListener(s)
		if ln != nil && n.bound[s.local.ap.Port()] == ln.Addr().String() {
			delete(n.bound, s.local.ap.Port())
		}
	}
	if s.family != AF_UNIX && !s.stream() {
		if n.udp[s.local.ap.Port()] == s {
			delete(n.udp, s.local.ap.Port())
		}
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
	if peer != nil {
		if abort { // SO_LINGER with no time: the peer gets a reset
			peer.mu.Lock()
			peer.soErr = ECONNRESET
			peer.mu.Unlock()
		}
		peer.rx.mu.Lock()
		peer.rx.eof = true
		peer.rx.mu.Unlock()
		peer.q.Notify()
	}
	if tx != nil {
		close(tx)
	}
	if conn != nil && (abort || tx == nil && !sending) {
		// Else writeLoop closes it, after the rest of the data. A reset
		// (SO_LINGER on with a time of 0, which the host connection has
		// too) drops that data.
		conn.Close()
	}
	if ln != nil {
		ln.Close()
	}
	if udp != nil {
		udp.Close()
	}
	for _, c := range backlog {
		c.Release()
	}
	s.q.Notify()
}

// ---- host connection plumbing ----

func (s *socket) attachConn(c net.Conn) {
	s.conn = c
	s.tx = make(chan []byte, 64)
	s.txDone = make(chan struct{})
	s.state = ssConnected
	s.applyConnOpts(c)
	go s.readLoop(c)
	go s.writeLoop(c, s.tx, s.txDone)
}

func (s *socket) readLoop(c net.Conn) {
	buf := make([]byte, 64<<10)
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
		n, err := c.Read(buf)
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

func (s *socket) writeLoop(c net.Conn, tx chan []byte, done chan struct{}) {
	defer close(done)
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
	if tc, ok := c.(*net.TCPConn); ok {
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
		if typ == SOCK_RAW {
			t.P.k.Unsupported("raw sockets")
			return errno(EPERM)
		}
		if typ != SOCK_STREAM && typ != SOCK_DGRAM {
			return errno(EPROTONOSUPPORT)
		}
	case AF_NETLINK:
		return t.newNetlink(typ, proto, flags)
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
		t.P.FDs.Close(int(fa))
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
	f, err := t.getFile(fd)
	if err != nil {
		return nil, nil, err
	}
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
	n := t.P.k.net()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != ssNew {
		return errno(EINVAL)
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
		port := sa.ap.Port()
		n.mu.Lock()
		if port == 0 {
			port = n.ephemeral()
		} else if s.stream() && n.conflicts(s, sa.ap.Addr(), port) || !s.stream() && n.udp[port] != nil {
			n.mu.Unlock()
			return errno(EADDRINUSE)
		}
		if !s.stream() {
			n.udp[port] = s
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
	if !s.stream() {
		return errno(EOPNOTSUPP)
	}
	n := t.P.k.net()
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
	n.mu.Unlock()
	if !published && n.HostNetwork != "" {
		hostAddr, published = net.JoinHostPort(n.HostNetwork, strconv.Itoa(int(port))), true
	}
	if !published {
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
		if !s.accepted(c, netip.AddrPortFrom(s.k.net().Gateway, port)) {
			return
		}
	}
}

// accepted adds a connection from outside to the backlog of a listening
// socket. It closes c and returns false if s does not listen any more.
func (s *socket) accepted(c net.Conn, remote netip.AddrPort) bool {
	ns := &socket{k: s.k, family: s.family, typ: s.typ, proto: s.proto, opts: map[[2]int][]byte{}}
	ns.rx = &streamBuf{q: &ns.q}
	ns.cred = s.cred
	ns.local = s.local
	if s.local.ap.Addr().IsUnspecified() {
		ns.local.ap = netip.AddrPortFrom(s.k.net().sourceFor(remote.Addr()), s.local.ap.Port())
	}
	ns.remote = sockAddr{family: s.family, ap: remote}
	ns.incoming = s.family != AF_UNIX
	s.mu.Lock()
	ns.opts = maps.Clone(s.opts) // a connection has the options of its listener
	ns.attachConn(c)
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
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	dl := deadlineFrom(s.sockTimeout(SO_RCVTIMEO))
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
		if err := t.sockWait(ch, dl); err != nil {
			return errno(err)
		}
	}
}

func (t *Thread) sysConnect(fd int, addr, alen uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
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
	if !s.stream() {
		s.mu.Lock()
		s.remote = sa
		s.peer = target
		s.state = ssConnected
		s.mu.Unlock()
		return 0
	}
	if target.typ != s.typ {
		return errno(EPROTOTYPE)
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
	ns.opts = maps.Clone(target.opts) // a connection has the options of its listener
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
	if n.isLocal(dst.Addr()) && !dns {
		l := n.findListener(dst)
		if l == nil || dst.Addr().Unmap() == RelayAddr {
			if serve := t.P.k.hostPort(dst); serve != nil {
				return t.connectHostTCP(s, serve, sa)
			}
		}
		if l != nil {
			return t.connectInKernel(s, l, sa)
		}
		// With the network of the host, its loopback is the container's.
		if n.HostNetwork == "" || !dst.Addr().Unmap().IsLoopback() {
			return errno(ECONNREFUSED)
		}
	}
	if n.Isolated {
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
	if inNet && !isPeer {
		return errno(EHOSTUNREACH)
	}
	own := n.sourceFor(dst.Addr())
	s.mu.Lock()
	s.state = ssConnecting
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
		if isPeer {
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
		} else {
			s.attachConn(c)
		}
		s.mu.Unlock()
		s.q.Notify()
		close(done)
	}()
	if f.NonBlock() {
		return errno(EINPROGRESS)
	}
	// With SO_SNDTIMEO the connection goes on in the background after the
	// time, as with a socket that does not block.
	dl := deadlineFrom(s.sockTimeout(SO_SNDTIMEO))
	ch := make(chan struct{}, 1)
	for {
		select {
		case <-done:
			s.mu.Lock()
			e := s.connErr
			s.connErr = 0
			s.soErr = 0
			s.mu.Unlock()
			if e != 0 {
				return errno(e)
			}
			return 0
		default:
		}
		wait := 50 * time.Millisecond
		if rem := dl.remaining(); rem == 0 {
			return errno(EINPROGRESS)
		} else if rem > 0 {
			wait = min(wait, rem)
		}
		if err := t.Block(ch, wait); err == EINTR {
			return errno(EINTR)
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
		n.udp[port] = s
		n.mu.Unlock()
		s.local = sockAddr{family: s.family, ap: netip.AddrPortFrom(n.IP, port)}
	}
	for _, g := range s.groups {
		s.listenGroup(g)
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
			if len(s.dgrams) < 1024 {
				s.dgrams = append(s.dgrams, d)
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
		return t.sendDgram(s, data, to, anc)
	}
	s.mu.Lock()
	if s.state != ssConnected {
		st := s.state
		s.mu.Unlock()
		if st == ssConnecting {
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
	dl := deadlineFrom(s.timeoutLocked(SO_SNDTIMEO))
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
			if err := t.sockWait(ch, dl); err != nil {
				return 0, err
			}
		}
	}
	if peer == nil {
		return 0, ENOTCONN
	}
	if s.records() {
		return t.sendRecord(s, peer, data, flags, anc, nonblock, dl)
	}
	rx := peer.rx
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
		if err := t.sockWait(ch, dl); err != nil {
			if sent > 0 {
				return sent, nil
			}
			return 0, err
		}
	}
	return sent, nil
}

func (t *Thread) sendDgram(s *socket, data []byte, to *sockAddr, anc []*File) (int, error) {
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
		peer.mu.Lock()
		peer.dgrams = append(peer.dgrams, datagram{data: append([]byte(nil), data...), from: s.local, anc: anc})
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
	if dst.ap.Addr().IsMulticast() {
		return t.sendMulticast(s, data, dst.ap)
	}
	if n.isDNS(dst.ap) {
		t.ensureUDP(s) // gives it a port
		n.queryDNS(s, append([]byte(nil), data...))
		return len(data), nil
	}
	if n.isLocal(dst.ap.Addr()) {
		n.mu.Lock()
		target := n.udp[dst.ap.Port()]
		n.mu.Unlock()
		if target != nil {
			if s.local.ap.Port() == 0 {
				t.ensureUDP(s)
			}
			target.mu.Lock()
			target.dgrams = append(target.dgrams, datagram{data: append([]byte(nil), data...), from: sockAddr{family: target.family, ap: netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), s.local.ap.Port())}})
			target.mu.Unlock()
			target.q.Notify()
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
	k, err := s.udp.WriteToUDPAddrPort(data, hostDst)
	if err != nil {
		return 0, hostErrno(err)
	}
	s.k.traffic.tx(k)
	return k, nil
}

// sockRecv receives into p. Returns bytes, source address, ancillary files.
func (t *Thread) sockRecv(s *socket, f *File, p []byte, flags int) (int, *sockAddr, []rights, int, error) {
	nonblock := f.NonBlock() || flags&MSG_DONTWAIT != 0
	ch := make(chan struct{}, 1)
	s.q.Subscribe(ch)
	defer s.q.Unsubscribe(ch)
	dl := deadlineFrom(s.sockTimeout(SO_RCVTIMEO))
	for {
		s.mu.Lock()
		if !s.stream() {
			if len(s.dgrams) > 0 {
				d := s.dgrams[0]
				if flags&MSG_PEEK == 0 {
					s.dgrams = s.dgrams[1:]
				}
				s.mu.Unlock()
				n, rf, anc := takeRecord(p, d, flags)
				from := d.from
				return n, &from, anc, rf, nil
			}
			s.mu.Unlock()
		} else {
			st := s.state
			if st != ssConnected && st != ssClosed {
				s.mu.Unlock()
				if st == ssConnecting && !nonblock {
					goto wait
				}
				if st == ssConnecting {
					return 0, nil, nil, 0, EAGAIN
				}
				return 0, nil, nil, 0, ENOTCONN
			}
			if e := s.soErr; e == ECONNRESET {
				s.soErr = 0
				s.mu.Unlock()
				return 0, nil, nil, 0, e
			}
			if s.records() && len(s.dgrams) > 0 {
				d := s.dgrams[0]
				if flags&MSG_PEEK == 0 {
					s.dgrams = s.dgrams[1:]
					s.queued.Add(-int64(len(d.data)))
				}
				peer := s.peer
				s.mu.Unlock()
				s.q.Notify() // room to send, for the peer
				if peer != nil {
					peer.q.Notify()
				}
				n, rf, anc := takeRecord(p, d, flags)
				return n, nil, anc, rf, nil
			}
			s.mu.Unlock()
			rx := s.rx
			rx.mu.Lock()
			if len(rx.data) > 0 {
				n := copy(p, rx.data)
				// Don't merge across an ancillary boundary.
				var anc []rights
				for len(rx.anc) > 0 && rx.anc[0].at < n {
					if rx.anc[0].at > 0 && len(anc) == 0 {
						n = rx.anc[0].at
						break
					}
					anc = append(anc, rx.anc[0])
					rx.anc = rx.anc[1:]
					if len(rx.anc) > 0 && rx.anc[0].at < n {
						n = rx.anc[0].at
						break
					}
				}
				if flags&MSG_PEEK == 0 {
					rx.data = rx.data[n:]
					for i := range rx.anc {
						rx.anc[i].at -= n
					}
				}
				rx.mu.Unlock()
				s.q.Notify()
				if s.peer != nil {
					s.peer.q.Notify()
				}
				return n, nil, anc, 0, nil
			}
			eof := rx.eof || s.shutRd || st == ssClosed
			rx.mu.Unlock()
			if eof {
				return 0, nil, nil, 0, nil
			}
		}
	wait:
		if nonblock {
			return 0, nil, nil, 0, EAGAIN
		}
		if err := t.sockWait(ch, dl); err != nil {
			return 0, nil, nil, 0, err
		}
	}
}

func (s *socket) Read(t *Thread, f *File, p []byte) (int, error) {
	n, _, anc, _, err := t.sockRecv(s, f, p, 0)
	dropRights(anc)
	return n, err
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
		if (!s.stream() || s.records()) && len(s.dgrams) > 0 {
			n = len(s.dgrams[0].data)
		}
		s.mu.Unlock()
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(n))
		return 0, t.P.MM.CopyOut(arg, b[:])
	case 0x8912, 0x8915, 0x8913, 0x8927, 0x8921, 0x8933, 0x8942, 0x891b, 0x8919: // SIOCGIFCONF/ADDR/FLAGS/HWADDR/MTU/INDEX
		return t.ifIoctl(cmd, arg)
	}
	return 0, ENOTTY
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
	p := make([]byte, min(length, 1<<20))
	n, from, anc, _, err := t.sockRecv(s, f, p, flags)
	dropRights(anc)
	if err != nil {
		return errno(err)
	}
	if err := t.P.MM.CopyOut(buf, p[:min(n, len(p))]); err != nil {
		return errno(EFAULT)
	}
	if from != nil && addr != 0 {
		t.writeSockaddr(addr, lenp, encodeSockaddr(from.family, from.ap, from.path))
	} else if addr != 0 && lenp != 0 {
		t.P.MM.CopyOut(lenp, []byte{0, 0, 0, 0})
	}
	return uint64(n) // with MSG_TRUNC, the whole length of a datagram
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
	var data []byte
	for _, v := range vec {
		b := make([]byte, v[1])
		if err := t.P.MM.CopyIn(v[0], b); err != nil {
			return errno(EFAULT)
		}
		data = append(data, b...)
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
	n, from, anc, rf, err := t.sockRecv(s, f, p, flags)
	if err != nil {
		return errno(err)
	}
	off, got := 0, min(n, len(p))
	for _, v := range vec {
		if off >= got {
			break
		}
		k := min(int(v[1]), got-off)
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
				nfd, err := t.P.FDs.Install(af, 0, cloexec, t.P.fdLimit())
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
	mflags := uint32(rf)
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
	return uint64(n)
}

// MSG_WAITFORONE makes recvmmsg wait for the first message only.
const MSG_WAITFORONE = 0x10000

// sysRecvmmsg receives up to vlen messages. As on Linux, the timeout is
// looked at after each message: it does not end a wait for one.
func (t *Thread) sysRecvmmsg(fd int, vec uint64, vlen uint32, flags int, timeout uint64) uint64 {
	vlen = min(vlen, 1024) // UIO_MAXIOV
	d, err := t.readTimeout(timeout)
	if err != nil {
		return errno(err)
	}
	dl := deadlineFrom(d)
	cnt := uint64(0)
	for j := uint64(0); j < uint64(vlen); j++ {
		r := t.sysRecvmsg(fd, vec+j*64, flags&^MSG_WAITFORONE)
		if int64(r) < 0 {
			if cnt == 0 {
				return r
			}
			break // the error comes with the next call, as on Linux
		}
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], uint32(r))
		if err := t.P.MM.CopyOut(vec+j*64+56, b[:]); err != nil {
			return errno(EFAULT)
		}
		cnt++
		if flags&MSG_WAITFORONE != 0 {
			flags |= MSG_DONTWAIT
		}
		if timeout != 0 && dl.remaining() == 0 {
			break
		}
	}
	if timeout != 0 {
		left := max(dl.remaining(), 0)
		var b [16]byte
		binary.LittleEndian.PutUint64(b[0:], uint64(left/time.Second))
		binary.LittleEndian.PutUint64(b[8:], uint64(left%time.Second))
		t.P.MM.CopyOut(timeout, b[:])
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
	} else {
		ap := sa.ap
		if !ap.IsValid() {
			ap = netip.AddrPortFrom(unspecified(fam), 0)
		}
		b = encodeSockaddr(fam, ap, "")
	}
	return errno(t.writeSockaddr(addr, lenp, b))
}

func (t *Thread) sysSetsockopt(fd, level, name int, val, vlen uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		if nl, ok := t.netlinkFile(fd); ok {
			_ = nl
			return 0
		}
		return errno(err)
	}
	defer f.DecRef()
	b := make([]byte, min(vlen, 256))
	if err := t.P.MM.CopyIn(val, b); err != nil {
		return errno(EFAULT)
	}
	b, handled, err := t.mcastSockopt(s, level, name, b)
	if err != nil {
		return errno(err)
	}
	if handled && b == nil {
		return 0 // memberships are not options to read back
	}
	if !handled {
		if b, err = s.checkSockopt(level, name, b); err != nil {
			return errno(err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts[[2]int{level, name}] = b
	if level == SOL_SOCKET && name == SO_PASSCRED && len(b) >= 4 {
		s.passCred = binary.LittleEndian.Uint32(b) != 0
	}
	if s.conn != nil {
		s.applyConnOpts(s.conn)
	}
	return 0
}

func (t *Thread) sysGetsockopt(fd, level, name int, val, lenp uint64) uint64 {
	s, f, err := t.sockFile(fd)
	if err != nil {
		return errno(err)
	}
	defer f.DecRef()
	var lb [4]byte
	if err := t.P.MM.CopyIn(lenp, lb[:]); err != nil {
		return errno(EFAULT)
	}
	max := int(binary.LittleEndian.Uint32(lb[:]))
	var out []byte
	i32 := func(v int) []byte {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, uint32(v))
		return b
	}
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
	case level == SOL_SOCKET && name == SO_PEERCRED:
		out = make([]byte, 12)
		binary.LittleEndian.PutUint32(out[0:], s.peerCred[0])
		binary.LittleEndian.PutUint32(out[4:], s.peerCred[1])
		binary.LittleEndian.PutUint32(out[8:], s.peerCred[2])
	case level == 0 && name == 4: // IP_OPTIONS: none; sshd refuses connections with options
	default:
		if v, ok := s.opts[[2]int{level, name}]; ok {
			out = v
		} else {
			out = s.sockoptDefault(level, name)
		}
	}
	s.mu.Unlock()
	if len(out) > max {
		out = out[:max]
	}
	if err := t.P.MM.CopyOut(val, out); err != nil {
		return errno(EFAULT)
	}
	binary.LittleEndian.PutUint32(lb[:], uint32(len(out)))
	return errno(t.P.MM.CopyOut(lenp, lb[:]))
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
		return t.sysGetsockname(i(a0), a1, a2, false), true
	case SYS_GETPEERNAME:
		return t.sysGetsockname(i(a0), a1, a2, true), true
	case SYS_SENDTO:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.sendto(t, a1, a2), true
		}
		return t.sysSendto(i(a0), a1, a2, i(a3), a4, a5), true
	case SYS_RECVFROM:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.recvfrom(t, t.fdNonBlock(i(a0)), i(a3), a1, a2, a4, a5), true
		}
		return t.sysRecvfrom(i(a0), a1, a2, i(a3), a4, a5), true
	case SYS_SENDMSG:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.sendmsg(t, a1), true
		}
		return t.sysSendmsg(i(a0), a1, i(a2)), true
	case SYS_RECVMSG:
		if nl, ok := t.netlinkFile(i(a0)); ok {
			return nl.recvmsg(t, t.fdNonBlock(i(a0)), i(a2), a1), true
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
		return t.sysRecvmmsg(i(a0), a1, uint32(a2), i(a3), a4), true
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
		if oa.IsUnspecified() || addr.IsUnspecified() || oa.Unmap() == addr.Unmap() {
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
	var fallback *socket
	for _, l := range n.listeners[dst.Port()] {
		la := l.local.ap.Addr()
		if !la.IsUnspecified() && la.Unmap() != want && !(la.IsLoopback() && want.IsLoopback()) {
			continue
		}
		if want.Is4() == (l.family == AF_INET) {
			return l
		}
		if l.family == AF_INET6 && !l.v6only() {
			fallback = l
		} else if fallback == nil {
			fallback = l
		}
	}
	return fallback
}
