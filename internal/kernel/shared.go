package kernel

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
)

// Containers can share one network (--network=container:NAME, or
// network_mode: service:NAME in compose): they have the same addresses, the
// same loopback interface and the same ports. Each still has its kernel in a
// process of its own, so what finds no socket here is offered to the others:
// a connection to an address of the container itself, and what arrives from
// other containers. They reach each other like peers do (see peers.go), with
// kinds of their own. What came in that way is not passed on again.

const (
	sharedTCP     = 'T' // like peerTCP; from 127.0.0.1 it goes to the loopback interface
	sharedUDP     = 'U' // datagrams in one direction, see sharedHeaderLen
	sharedTCPPort = 'p' // asks whether the source IP and the destination port are free
	sharedUDPPort = 'q'

	// The addresses and ports of the source and the destination, and the
	// length (uint16) of the data.
	sharedHeaderLen = 2*(4+2) + 2
)

var loopback4 = netip.MustParseAddr("127.0.0.1")

// sharedLink carries datagrams to a container that shares the network.
type sharedLink struct {
	out    chan []byte
	done   chan struct{}
	closed sync.Once
}

func (l *sharedLink) close() { l.closed.Do(func() { close(l.done) }) }

// setSharedLocked replaces the containers that share the network.
func (n *NetConfig) setSharedLocked(peers []Peer) {
	for addr, l := range n.sharedLinks {
		if !slices.ContainsFunc(peers, func(p Peer) bool { return p.Addr == addr }) {
			l.close()
			delete(n.sharedLinks, addr)
		}
	}
	n.shared = peers
}

func (n *NetConfig) sharers() []Peer {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.shared
}

// sharedSource is the address that a connection from this container to its own
// address dst comes from.
func (n *NetConfig) sharedSource(dst netip.Addr) netip.Addr {
	if dst = dst.Unmap(); n.isOwn(dst) {
		return dst
	}
	return loopback4
}

// dialShared connects to port in one of the other containers that share the
// network. src says where the connection comes from.
func (n *NetConfig) dialShared(src netip.AddrPort, port uint16) (net.Conn, error) {
	for _, p := range n.sharers() {
		if c, err := dialPeer(p, sharedTCP, src, port); err == nil {
			return c, nil
		}
	}
	return nil, errPeerRefused
}

// takenByShared reports whether a container that shares the network listens on
// the port. kind is sharedTCPPort or sharedUDPPort.
func (n *NetConfig) takenByShared(kind byte, a netip.Addr, port uint16) bool {
	a = a.Unmap()
	switch {
	case !a.IsValid() || a.IsUnspecified():
		a = netip.IPv4Unspecified()
	case a.Is6(): // ::1
		a = loopback4
	}
	for _, p := range n.sharers() {
		c, err := dialPeer(p, kind, netip.AddrPortFrom(a, 0), port)
		if err == errPeerRefused {
			return true
		}
		if err == nil {
			c.Close()
		}
	}
	return false
}

// uses answers takenByShared.
func (n *NetConfig) uses(kind byte, a netip.Addr, port uint16) bool {
	n.mu.Lock()
	ss := n.listeners[port]
	if kind == sharedUDPPort {
		ss = n.udp[port]
	}
	ss = slices.Clone(ss)
	n.mu.Unlock()
	return slices.ContainsFunc(ss, func(s *socket) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		la := s.local.ap.Addr().Unmap()
		return a.IsUnspecified() || !la.IsValid() || la.IsUnspecified() || la == a || la.IsLoopback() && a.IsLoopback()
	})
}

// sendShared offers a datagram to the containers that share the network, and
// reports whether there are any. Like on any network it may get lost.
func (n *NetConfig) sendShared(from, to netip.AddrPort, data []byte) bool {
	src, dst := from.Addr().Unmap(), to.Addr().Unmap()
	if !src.Is4() {
		src = loopback4
	}
	if !dst.Is4() {
		dst = loopback4
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.shared) == 0 || len(data) > 65535 {
		return false
	}
	s4, d4 := src.As4(), dst.As4()
	b := make([]byte, 0, sharedHeaderLen+len(data))
	b = binary.BigEndian.AppendUint16(append(b, s4[:]...), from.Port())
	b = binary.BigEndian.AppendUint16(append(b, d4[:]...), to.Port())
	b = append(binary.BigEndian.AppendUint16(b, uint16(len(data))), data...)
	for _, p := range n.shared {
		l := n.sharedLinks[p.Addr]
		if l == nil {
			l = &sharedLink{out: make(chan []byte, peerQueue), done: make(chan struct{})}
			if n.sharedLinks == nil {
				n.sharedLinks = map[string]*sharedLink{}
			}
			n.sharedLinks[p.Addr] = l
			go n.runShared(p, l)
		}
		select {
		case l.out <- b:
		default:
		}
	}
	return true
}

// runShared sends the datagrams of a link until one side ends it.
func (n *NetConfig) runShared(p Peer, l *sharedLink) {
	defer func() {
		l.close()
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.sharedLinks[p.Addr] == l {
			delete(n.sharedLinks, p.Addr)
		}
	}()
	c, err := dialPeer(p, sharedUDP, netip.AddrPortFrom(loopback4, 0), 0)
	if err != nil {
		return
	}
	defer c.Close()
	go func() { // nothing comes back but the end
		io.Copy(io.Discard, c)
		l.close()
	}()
	for {
		select {
		case b := <-l.out:
			if _, err := c.Write(b); err != nil {
				return
			}
		case <-l.done:
			return
		}
	}
}

// serveShared receives the datagrams of runShared.
func (k *Kernel) serveShared(c net.Conn) {
	defer c.Close()
	n := k.net()
	r := bufio.NewReaderSize(c, 64<<10)
	for {
		var h [sharedHeaderLen]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return
		}
		data := make([]byte, binary.BigEndian.Uint16(h[12:]))
		if _, err := io.ReadFull(r, data); err != nil {
			return
		}
		from := netip.AddrPortFrom(netip.AddrFrom4([4]byte(h[0:])), binary.BigEndian.Uint16(h[4:]))
		to := netip.AddrPortFrom(netip.AddrFrom4([4]byte(h[6:])), binary.BigEndian.Uint16(h[10:]))
		if a := to.Addr(); a.IsMulticast() || n.broadcast(a) {
			n.receiveGroup(from, to, data)
		} else {
			n.receiveUDP(from, to, data)
		}
	}
}

// splice passes everything on between two connections until both directions
// have ended.
func splice(a, b net.Conn) {
	var wg sync.WaitGroup
	pass := func(to, from net.Conn) {
		defer wg.Done()
		_, err := io.Copy(to, from)
		if t, ok := to.(*net.TCPConn); ok && err == nil {
			t.CloseWrite()
		} else {
			to.Close()
			from.Close()
		}
	}
	wg.Add(2)
	go pass(a, b)
	pass(b, a)
	wg.Wait()
	a.Close()
	b.Close()
}
