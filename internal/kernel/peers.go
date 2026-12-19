package kernel

import (
	"bufio"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
// the port in the container, and then carries either one TCP connection, the
// UDP datagrams between the two containers, or the UDP datagrams that one
// sends to multicast groups (on a link of their own, so that a container
// of an older bacon, which refuses the kind, keeps its link of datagrams).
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
}

// PeerTokenLen is the length of a token in bytes.
const PeerTokenLen = 32

const (
	peerHeaderLen = PeerTokenLen + 1 + 4 + 2 + 2 // token, kind, source IP and port, destination port

	peerTCP   = 't'
	peerUDP   = 'u'
	peerGroup = 'g' // datagrams to IPv4 multicast groups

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
	n.IP, n.peerLn, n.joined = spec.IP, ln, true
	n.links, n.routes, n.groups = map[*peerLink]struct{}{}, map[netip.Addr]*peerLink{}, map[netip.Addr]*peerLink{}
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
	for _, p := range peers {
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
	status := byte(peerOK)
	switch kind {
	case peerTCP:
		if l = n.findListener(netip.AddrPortFrom(n.sourceFor(src.Addr()), port)); l == nil {
			status = peerRefused
		}
	case peerUDP, peerGroup:
	default:
		status = peerRefused
	}
	if _, err := c.Write([]byte{status}); err != nil || status != peerOK {
		c.Close()
		return
	}
	c.SetDeadline(time.Time{})
	if kind == peerTCP {
		l.accepted(c, src)
		return
	}
	n.mu.Lock()
	if !n.joined {
		n.mu.Unlock()
		c.Close()
		return
	}
	pl := n.addLinkLocked(src.Addr(), kind == peerGroup)
	n.mu.Unlock()
	k.serveLink(pl, c)
}

// ---- datagrams ----

// peerLink carries datagrams to and from one container, whoever opened it.
type peerLink struct {
	ip     netip.Addr
	group  bool // carries datagrams to groups (peerGroup)
	out    chan []byte
	done   chan struct{}
	closed sync.Once
}

// addLinkLocked adds a link. The first one to a container is used for sending;
// when both open one at the same time, the other only receives.
func (n *NetConfig) addLinkLocked(ip netip.Addr, group bool) *peerLink {
	l := &peerLink{ip: ip, group: group, out: make(chan []byte, peerQueue), done: make(chan struct{})}
	n.links[l] = struct{}{}
	if routes := n.routesLocked(group); routes[ip] == nil {
		routes[ip] = l
	}
	return l
}

// routesLocked returns the links to send on, for datagrams to groups if
// group is set.
func (n *NetConfig) routesLocked(group bool) map[netip.Addr]*peerLink {
	if group {
		if n.groups == nil {
			n.groups = map[netip.Addr]*peerLink{}
		}
		return n.groups
	}
	return n.routes
}

func (n *NetConfig) dropLinkLocked(l *peerLink) {
	l.closed.Do(func() { close(l.done) })
	delete(n.links, l)
	if routes := n.routesLocked(l.group); routes[l.ip] == l {
		delete(routes, l.ip)
	}
}

func (n *NetConfig) dropLink(l *peerLink) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dropLinkLocked(l)
}

// On a link a datagram is the source port, the destination port, the length
// (uint16, big endian) and the data. On a link of datagrams to groups, the
// group (IPv4) comes before the data.
const (
	dgramHeaderLen = 6
	groupHeaderLen = dgramHeaderLen + 4
)

// sendPeer sends a datagram to the container with address dst. Like on any
// network it may get lost.
func (k *Kernel) sendPeer(srcPort uint16, dst netip.AddrPort, data []byte) error {
	if len(data) > 65507 {
		return EMSGSIZE
	}
	n := k.net()
	ip := dst.Addr().Unmap()
	n.mu.Lock()
	l := n.linkLocked(k, ip, false)
	n.mu.Unlock()
	if l == nil {
		return EHOSTUNREACH
	}
	b := make([]byte, dgramHeaderLen, dgramHeaderLen+len(data))
	binary.BigEndian.PutUint16(b[0:], srcPort)
	binary.BigEndian.PutUint16(b[2:], dst.Port())
	binary.BigEndian.PutUint16(b[4:], uint16(len(data)))
	l.send(k, append(b, data...), len(data))
	return nil
}

// linkLocked returns the link to send to the container with address ip on,
// opening one if there is none; nil if no container has the address.
func (n *NetConfig) linkLocked(k *Kernel, ip netip.Addr, group bool) *peerLink {
	// A container that just started may have opened a link before it is known.
	if l := n.routesLocked(group)[ip]; l != nil {
		return l
	}
	p, ok := n.peers[ip]
	if !ok {
		return nil
	}
	l := n.addLinkLocked(ip, group)
	src := netip.AddrPortFrom(n.sourceForLocked(ip), 0)
	kind := byte(peerUDP)
	if group {
		kind = peerGroup
	}
	go func() {
		c, err := dialPeer(p, kind, src, 0)
		if err != nil {
			n.dropLink(l)
			return
		}
		k.serveLink(l, c)
	}()
	return l
}

// send queues b, a datagram with its header; a full queue drops it.
func (l *peerLink) send(k *Kernel, b []byte, n int) {
	select {
	case l.out <- b:
		k.traffic.tx(n)
	default:
	}
}

// sendPeerGroup sends a datagram to an IPv4 group to the other containers
// on the network of the container's address src: links between containers
// are like a bridge that floods multicast, as Docker's does without a
// multicast querier. Each one gives it to its members (receiveGroup).
func (k *Kernel) sendPeerGroup(src netip.AddrPort, group netip.AddrPort, data []byte) {
	if len(data) > 65507 || !group.Addr().Is4() {
		return
	}
	n := k.net()
	b := make([]byte, groupHeaderLen, groupHeaderLen+len(data))
	binary.BigEndian.PutUint16(b[0:], src.Port())
	binary.BigEndian.PutUint16(b[2:], group.Port())
	binary.BigEndian.PutUint16(b[4:], uint16(len(data)))
	g := group.Addr().As4()
	copy(b[dgramHeaderLen:], g[:])
	b = append(b, data...)
	n.mu.Lock()
	if !n.joined {
		n.mu.Unlock()
		return
	}
	var links []*peerLink
	seen := map[string]bool{}
	for ip, p := range n.peers {
		// One copy for each container, on the sender's network.
		if seen[p.Addr] || n.sourceForLocked(ip) != src.Addr() {
			continue
		}
		seen[p.Addr] = true
		if l := n.linkLocked(k, ip, true); l != nil {
			links = append(links, l)
		}
	}
	n.mu.Unlock()
	for _, l := range links {
		l.send(k, b, len(data))
	}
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
	hlen := dgramHeaderLen
	if l.group {
		hlen = groupHeaderLen
	}
	for {
		var h [groupHeaderLen]byte
		if _, err := io.ReadFull(r, h[:hlen]); err != nil {
			return
		}
		data := make([]byte, binary.BigEndian.Uint16(h[4:]))
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		k.traffic.rx(len(data))
		from, port := netip.AddrPortFrom(l.ip, binary.BigEndian.Uint16(h[0:])), binary.BigEndian.Uint16(h[2:])
		if l.group {
			k.receiveGroup(from, netip.AddrFrom4([4]byte(h[dgramHeaderLen:])), port, data)
		} else {
			k.receivePeer(from, port, data)
		}
	}
}

// receiveGroup gives a datagram to a group from another container to the
// socket bound to port, if the container is a member of the group (as with
// IP_MULTICAST_ALL, which is on by default) and the socket is bound to no
// address or to the group.
func (k *Kernel) receiveGroup(from netip.AddrPort, group netip.Addr, port uint16, data []byte) {
	if !group.IsMulticast() {
		return
	}
	n := k.net()
	n.mu.Lock()
	s := n.udp[port]
	member := n.mcast[group] > 0
	n.mu.Unlock()
	if s == nil || !member {
		return
	}
	s.mu.Lock()
	la := s.local.ap.Addr().Unmap()
	other := s.state == ssConnected && netip.AddrPortFrom(s.remote.ap.Addr().Unmap(), s.remote.ap.Port()) != from
	s.mu.Unlock()
	if other || la.IsValid() && !la.IsUnspecified() && la != group {
		return
	}
	s.deliver(from, data)
}

// receivePeer gives a datagram to the socket bound to port, if any.
func (k *Kernel) receivePeer(from netip.AddrPort, port uint16, data []byte) {
	n := k.net()
	n.mu.Lock()
	s := n.udp[port]
	n.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	la := s.local.ap.Addr().Unmap()
	other := s.state == ssConnected && netip.AddrPortFrom(s.remote.ap.Addr().Unmap(), s.remote.ap.Port()) != from
	s.mu.Unlock()
	if other || la.IsValid() && !la.IsUnspecified() && !n.isOwn(la) {
		return
	}
	s.deliver(from, data)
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
