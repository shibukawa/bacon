package kernel

import (
	"bufio"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// Containers that share a network reach each other without published ports.
// Each runs in a process of its own (see package shim), which listens on a
// loopback port for the others. A connection starts with a header that names
// the port in the container, and then carries either one TCP connection or
// the UDP datagrams between the two containers.
//
// Guests can connect to loopback ports of the host as well, so the header
// also has the token of the container. Only processes whose container shares a
// network with it get to know that.

// Peer is an address of a container that can be reached, or of the container
// itself. One with several addresses has a Peer for each.
type Peer struct {
	IP    netip.Addr
	Names []string `json:",omitempty"` // for the DNS server, in lower case
	Addr  string   `json:",omitempty"` // loopback address of its process; empty for the container itself
	Token string   `json:",omitempty"`
	// Shared says that the container with Addr shares the network of this one
	// (see shared.go). It has no IP and no names of its own.
	Shared bool `json:",omitempty"`

	// Only for the container itself: the length of the subnet's prefix (0: 16)
	// and the address of the host there, if it is not only NetConfig.Gateway.
	Bits    int        `json:",omitempty"`
	Gateway netip.Addr `json:",omitzero"`
}

// ownAddr is an address of the container.
type ownAddr struct {
	netip.Prefix            // not masked
	gateway      netip.Addr // the host; may be invalid
}

// ownAddrs returns the addresses of the container itself.
func ownAddrs(peers []Peer) []ownAddr {
	var own []ownAddr
	for _, p := range peers {
		if p.Addr != "" || !p.IP.IsValid() {
			continue
		}
		bits := p.Bits
		if bits == 0 {
			bits = 16
		}
		own = append(own, ownAddr{netip.PrefixFrom(p.IP, bits), p.Gateway})
	}
	return own
}

// isLocal reports whether a refers to this container.
func (n *NetConfig) isLocal(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsUnspecified() || n.isOwn(a)
}

// isOwn reports whether a is one of the addresses of the container.
func (n *NetConfig) isOwn(a netip.Addr) bool {
	a = a.Unmap()
	n.mu.Lock()
	defer n.mu.Unlock()
	return a == n.IP || slices.ContainsFunc(n.own, func(o ownAddr) bool { return o.Addr() == a })
}

// isHost reports whether a is the host as seen from the container.
func (n *NetConfig) isHost(a netip.Addr) bool {
	a = a.Unmap()
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.isHostLocked(a)
}

func (n *NetConfig) isHostLocked(a netip.Addr) bool {
	return a == n.Gateway || slices.ContainsFunc(n.own, func(o ownAddr) bool { return o.gateway == a })
}

// sourceFor returns the container's address on the network that a is on, or
// its main address. Peers always use this one, so that the two ends agree on
// the network although it is not part of the header.
func (n *NetConfig) sourceFor(a netip.Addr) netip.Addr {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sourceForLocked(a)
}

func (n *NetConfig) sourceForLocked(a netip.Addr) netip.Addr {
	a = a.Unmap()
	for _, o := range n.own {
		if o.Contains(a) {
			return o.Addr()
		}
	}
	return n.IP
}

// NetworkSpec connects a container to others.
type NetworkSpec struct {
	IP    netip.Addr
	Token string // of this container: PeerTokenLen random bytes in hex
	Peers []Peer
	// Loopback says that there is no network with others: only containers that
	// share this one's network connect (--network=none and host).
	Loopback bool `json:",omitempty"`
}

// PeerTokenLen is the length of a token in bytes.
const PeerTokenLen = 32

const (
	peerHeaderLen = PeerTokenLen + 1 + 4 + 2 + 2 // token, kind, source IP and port, destination port

	peerTCP = 't'
	peerUDP = 'u'

	peerOK      = 0
	peerRefused = 1 // nothing listens on the port

	peerTimeout = 10 * time.Second

	// peerQueue is how many datagrams may wait for one container, and
	// dgramQueue for one socket; more are dropped.
	peerQueue  = 256
	dgramQueue = 1024
)

var errPeerRefused = errors.New("connection refused by the container")

// JoinNetwork connects the container to others. It must be called before any
// process runs.
func (k *Kernel) JoinNetwork(spec *NetworkSpec) error {
	token, err := hex.DecodeString(spec.Token)
	if err != nil || len(token) != PeerTokenLen {
		return errors.New("invalid network token")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("container network: %w", err)
	}
	n := k.net()
	n.mu.Lock()
	n.IP, n.peerLn, n.joined = spec.IP, ln, !spec.Loopback
	n.links, n.routes = map[*peerLink]struct{}{}, map[netip.Addr]*peerLink{}
	if slices.ContainsFunc(spec.Peers, func(p Peer) bool { return p.Shared }) {
		// The containers choose free ports on their own: start somewhere else.
		n.nextPort = 32768 + uint16(rand.IntN(28000))
	}
	n.mu.Unlock()
	n.SetPeers(spec.Peers)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go k.acceptPeer(c, token)
		}
	}()
	return nil
}

// PeerAddr is the address that peers connect to; empty without JoinNetwork.
func (n *NetConfig) PeerAddr() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.peerLn == nil {
		return ""
	}
	return n.peerLn.Addr().String()
}

// SetPeers replaces the containers that can be reached and the addresses of
// the container itself. TCP connections that are already open stay.
func (n *NetConfig) SetPeers(peers []Peer) {
	byIP, names := map[netip.Addr]Peer{}, map[string][]netip.Addr{}
	var shared []Peer
	for _, p := range peers {
		if p.Shared {
			shared = append(shared, p)
			continue
		}
		if p.Addr != "" {
			byIP[p.IP] = p
		}
		for _, name := range p.Names {
			if !slices.Contains(names[name], p.IP) {
				names[name] = append(names[name], p.IP)
			}
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for l := range n.links {
		_, had := n.peers[l.ip]
		if _, has := byIP[l.ip]; had && !has {
			n.dropLinkLocked(l)
		}
	}
	n.peers, n.names, n.own = byIP, names, ownAddrs(peers)
	n.setSharedLocked(shared)
}

// CloseNetwork ends what JoinNetwork started.
func (n *NetConfig) CloseNetwork() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.peerLn == nil {
		return
	}
	n.peerLn.Close()
	n.peerLn, n.joined, n.peers, n.names, n.own = nil, false, nil, nil, nil
	n.setSharedLocked(nil)
	for l := range n.links {
		n.dropLinkLocked(l)
	}
}

// peer finds the container with address a. inNet reports whether a belongs to
// a container network, so that it must not be looked for elsewhere.
func (n *NetConfig) peer(a netip.Addr) (p Peer, ok, inNet bool) {
	a = a.Unmap()
	n.mu.Lock()
	defer n.mu.Unlock()
	// All networks without a subnet of their own share that of the gateway.
	if !n.joined || n.isHostLocked(a) || !netip.PrefixFrom(n.Gateway, 16).Contains(a) &&
		!slices.ContainsFunc(n.own, func(o ownAddr) bool { return o.Contains(a) }) {
		return Peer{}, false, false
	}
	p, ok = n.peers[a]
	return p, ok, true
}

// dialPeer opens a connection to port of p. src is the address in this
// container.
func dialPeer(p Peer, kind byte, src netip.AddrPort, port uint16) (net.Conn, error) {
	token, err := hex.DecodeString(p.Token)
	if err != nil || len(token) != PeerTokenLen {
		return nil, errors.New("invalid network token")
	}
	c, err := net.DialTimeout("tcp", p.Addr, peerTimeout)
	if err != nil {
		return nil, err
	}
	ip := src.Addr().Unmap().As4()
	h := append(append(token, kind), ip[:]...)
	h = binary.BigEndian.AppendUint16(h, src.Port())
	h = binary.BigEndian.AppendUint16(h, port)
	c.SetDeadline(time.Now().Add(peerTimeout))
	var status [1]byte
	if _, err = c.Write(h); err == nil {
		_, err = io.ReadFull(c, status[:])
	}
	if err == nil && status[0] != peerOK {
		err = errPeerRefused
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return c, nil
}

// acceptPeer serves a connection made by dialPeer.
func (k *Kernel) acceptPeer(c net.Conn, token []byte) {
	var h [peerHeaderLen]byte
	c.SetDeadline(time.Now().Add(peerTimeout))
	if _, err := io.ReadFull(c, h[:]); err != nil || subtle.ConstantTimeCompare(h[:PeerTokenLen], token) != 1 {
		c.Close()
		return
	}
	b := h[PeerTokenLen:]
	kind, src, port := b[0], netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[1:5])), binary.BigEndian.Uint16(b[5:])), binary.BigEndian.Uint16(b[7:])
	n := k.net()
	var l *socket
	var next net.Conn // to a container that shares the network
	status := byte(peerOK)
	switch kind {
	case peerTCP, sharedTCP:
		dst := n.sourceFor(src.Addr())
		if src.Addr().IsLoopback() {
			dst = loopback4
		}
		if l = n.findListener(netip.AddrPortFrom(dst, port)); l != nil {
			break
		}
		if kind == peerTCP {
			next, _ = n.dialShared(src, port)
		}
		if next == nil {
			status = peerRefused
		}
	case sharedTCPPort, sharedUDPPort:
		if n.uses(kind, src.Addr(), port) {
			status = peerRefused
		}
	case peerUDP, sharedUDP:
	default:
		status = peerRefused
	}
	if _, err := c.Write([]byte{status}); err != nil || status != peerOK {
		c.Close()
		if next != nil {
			next.Close()
		}
		return
	}
	c.SetDeadline(time.Time{})
	switch {
	case next != nil:
		splice(c, next)
		return
	case l != nil:
		l.accepted(c, src)
		return
	case kind == sharedUDP:
		k.serveShared(c)
		return
	case kind != peerUDP:
		c.Close()
		return
	}
	n.mu.Lock()
	if !n.joined {
		n.mu.Unlock()
		c.Close()
		return
	}
	pl := n.addLinkLocked(src.Addr())
	n.mu.Unlock()
	k.serveLink(pl, c)
}

// ---- datagrams ----

// peerLink carries datagrams to and from one container, whoever opened it.
type peerLink struct {
	ip     netip.Addr
	out    chan []byte
	done   chan struct{}
	closed sync.Once
}

// addLinkLocked adds a link. The first one to a container is used for sending;
// when both open one at the same time, the other only receives.
func (n *NetConfig) addLinkLocked(ip netip.Addr) *peerLink {
	l := &peerLink{ip: ip, out: make(chan []byte, peerQueue), done: make(chan struct{})}
	n.links[l] = struct{}{}
	if n.routes[ip] == nil {
		n.routes[ip] = l
	}
	return l
}

func (n *NetConfig) dropLinkLocked(l *peerLink) {
	l.closed.Do(func() { close(l.done) })
	delete(n.links, l)
	if n.routes[l.ip] == l {
		delete(n.routes, l.ip)
	}
}

func (n *NetConfig) dropLink(l *peerLink) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dropLinkLocked(l)
}

// On a link a datagram is the source port, the destination port, the length
// (uint16, big endian) and the data.
const dgramHeaderLen = 6

// sendPeer sends a datagram to the container with address dst. Like on any
// network it may get lost.
func (k *Kernel) sendPeer(srcPort uint16, dst netip.AddrPort, data []byte) error {
	if len(data) > 65507 {
		return EMSGSIZE
	}
	n := k.net()
	ip := dst.Addr().Unmap()
	n.mu.Lock()
	// A container that just started may have opened a link before it is known.
	l := n.routes[ip]
	if l == nil {
		p, ok := n.peers[ip]
		if !ok {
			n.mu.Unlock()
			return EHOSTUNREACH
		}
		l = n.addLinkLocked(ip)
		src := netip.AddrPortFrom(n.sourceForLocked(ip), 0)
		go func() {
			c, err := dialPeer(p, peerUDP, src, 0)
			if err != nil {
				n.dropLink(l)
				return
			}
			k.serveLink(l, c)
		}()
	}
	n.mu.Unlock()
	b := make([]byte, dgramHeaderLen, dgramHeaderLen+len(data))
	binary.BigEndian.PutUint16(b[0:], srcPort)
	binary.BigEndian.PutUint16(b[2:], dst.Port())
	binary.BigEndian.PutUint16(b[4:], uint16(len(data)))
	select {
	case l.out <- append(b, data...):
		k.traffic.tx(len(data))
	default:
	}
	return nil
}

// serveLink transfers datagrams until either side closes the connection.
func (k *Kernel) serveLink(l *peerLink, c net.Conn) {
	n := k.net()
	go func() {
		defer c.Close()
		for {
			select {
			case b := <-l.out:
				if _, err := c.Write(b); err != nil {
					n.dropLink(l)
					return
				}
			case <-l.done:
				return
			}
		}
	}()
	defer n.dropLink(l)
	r := bufio.NewReaderSize(c, 64<<10)
	for {
		var h [dgramHeaderLen]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return
		}
		data := make([]byte, binary.BigEndian.Uint16(h[4:]))
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		k.traffic.rx(len(data))
		k.receivePeer(netip.AddrPortFrom(l.ip, binary.BigEndian.Uint16(h[0:])), binary.BigEndian.Uint16(h[2:]), data)
	}
}

// receivePeer gives a datagram to the socket bound to port, if any.
func (k *Kernel) receivePeer(from netip.AddrPort, port uint16, data []byte) {
	n := k.net()
	if port == 0 { // see sendGroup
		if len(data) >= 6 {
			group := netip.AddrFrom4([4]byte(data))
			to := netip.AddrPortFrom(group, binary.BigEndian.Uint16(data[4:]))
			n.receiveGroup(from, to, data[6:])
			n.sendShared(from, to, data[6:])
		}
		return
	}
	if to := netip.AddrPortFrom(n.sourceFor(from.Addr()), port); !n.receiveUDP(from, to, data) {
		n.sendShared(from, to, data)
	}
}

// receiveUDP gives a datagram to the socket that is bound to its destination,
// an address of the container, and reports whether there is one. It takes
// over data.
func (n *NetConfig) receiveUDP(from, to netip.AddrPort, data []byte) bool {
	s := n.udpFor(to.Port(), from)
	if s == nil {
		return false
	}
	s.mu.Lock()
	la := s.local.ap.Addr().Unmap()
	other := s.state == ssConnected && netip.AddrPortFrom(s.remote.ap.Addr().Unmap(), s.remote.ap.Port()) != from
	s.mu.Unlock()
	if other || la.IsValid() && !la.IsUnspecified() && !n.isOwn(la) && !(la.IsLoopback() && to.Addr().IsLoopback()) {
		return false
	}
	s.deliver(from, data)
	return true
}

// deliver queues a datagram for the guest. It takes over data.
func (s *socket) deliver(from netip.AddrPort, data []byte) {
	s.mu.Lock()
	if len(s.dgrams) < dgramQueue {
		s.dgrams = append(s.dgrams, datagram{data: data, from: sockAddr{family: s.family, ap: from}})
	}
	s.mu.Unlock()
	s.q.Notify()
}
