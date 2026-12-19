package kernel

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"

	. "github.com/shibukawa/bacon/internal/linux"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// Multicast on UDP sockets.
//
// A socket that joins a group gets the group's datagrams that are sent to
// its port from within the container (IP_MULTICAST_LOOP of the sender, on
// by default) and from the host's networks: for each membership the host
// listens on the group and port with a socket of its own, which shares the
// port with other programs of the host. Datagrams that the container sends
// to a group go to the host's network with the sender's IP_MULTICAST_TTL;
// the host's own programs do not see them. With a TTL of 1 or more, IPv4
// ones also go to the other containers of the sender's network, over the
// links between containers (peers.go), and reach the sockets of those that
// joined the group.
const (
	IP_MULTICAST_IF    = 32
	IP_MULTICAST_TTL   = 33
	IP_MULTICAST_LOOP  = 34
	IP_ADD_MEMBERSHIP  = 35
	IP_DROP_MEMBERSHIP = 36
	IP_MULTICAST_ALL   = 49

	IPV6_MULTICAST_IF   = 17
	IPV6_MULTICAST_HOPS = 18
	IPV6_MULTICAST_LOOP = 19
	IPV6_JOIN_GROUP     = 20
	IPV6_LEAVE_GROUP    = 21
)

// mcastGroup is a membership of a socket.
type mcastGroup struct {
	group   netip.Addr
	iface   netip.Addr // IPv4: the interface's address, as given
	ifindex int
	host    *net.UDPConn // receives the group from the host's networks
}

// mcastSockopt handles the multicast options of setsockopt. handled is
// false for other options. b is normalized for storing.
func (t *Thread) mcastSockopt(s *socket, level, name int, b []byte) (out []byte, handled bool, err error) {
	if s.family == AF_UNIX || s.stream() {
		return b, false, nil
	}
	intOpt := func(lo, hi, dflt int) ([]byte, bool, error) {
		var v int
		switch {
		case len(b) >= 4:
			v = int(int32(binary.LittleEndian.Uint32(b)))
		case len(b) >= 1 && level == IPPROTO_IP:
			v = int(b[0])
		default:
			return nil, true, EINVAL
		}
		if v == -1 && dflt >= 0 {
			v = dflt
		}
		if v < lo || v > hi {
			return nil, true, EINVAL
		}
		r := make([]byte, 4)
		binary.LittleEndian.PutUint32(r, uint32(v))
		return r, true, nil
	}
	switch {
	case level == IPPROTO_IP && name == IP_MULTICAST_TTL:
		return intOpt(0, 255, 1)
	case level == IPPROTO_IP && (name == IP_MULTICAST_LOOP || name == IP_MULTICAST_ALL):
		r, h, err := intOpt(-1<<31, 1<<31-1, -1)
		if err == nil && binary.LittleEndian.Uint32(r) != 0 {
			binary.LittleEndian.PutUint32(r, 1)
		}
		return r, h, err
	case level == IPPROTO_IPV6 && name == IPV6_MULTICAST_HOPS:
		return intOpt(0, 255, 1)
	case level == IPPROTO_IPV6 && name == IPV6_MULTICAST_LOOP:
		return intOpt(0, 1, -1)
	case level == IPPROTO_IP && (name == IP_ADD_MEMBERSHIP || name == IP_DROP_MEMBERSHIP):
		if len(b) < 8 {
			return nil, true, EINVAL
		}
		g := mcastGroup{group: netip.AddrFrom4([4]byte(b[0:4])), iface: netip.AddrFrom4([4]byte(b[4:8]))}
		if len(b) >= 12 {
			g.ifindex = int(int32(binary.LittleEndian.Uint32(b[8:])))
		}
		if !g.group.IsMulticast() {
			return nil, true, EINVAL
		}
		if name == IP_ADD_MEMBERSHIP {
			return nil, true, s.joinGroup(g)
		}
		return nil, true, s.leaveGroup(g.group)
	case level == IPPROTO_IPV6 && (name == IPV6_JOIN_GROUP || name == IPV6_LEAVE_GROUP):
		if s.family != AF_INET6 {
			return nil, true, ENOPROTOOPT
		}
		if len(b) < 20 {
			return nil, true, EINVAL
		}
		g := mcastGroup{group: netip.AddrFrom16([16]byte(b[0:16])), ifindex: int(int32(binary.LittleEndian.Uint32(b[16:])))}
		if !g.group.IsMulticast() {
			return nil, true, EINVAL
		}
		if name == IPV6_JOIN_GROUP {
			return nil, true, s.joinGroup(g)
		}
		return nil, true, s.leaveGroup(g.group)
	}
	return b, false, nil
}

func (s *socket) joinGroup(g mcastGroup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.groups {
		if o.group == g.group {
			return EADDRINUSE
		}
	}
	if len(s.groups) >= 20 { // net.ipv4.igmp_max_memberships
		return ENOBUFS
	}
	ng := &g
	s.groups = append(s.groups, ng)
	n := s.k.net()
	n.mu.Lock()
	if n.mcast == nil {
		n.mcast = map[netip.Addr]int{}
	}
	n.mcast[g.group]++
	n.mu.Unlock()
	if s.udp != nil {
		s.listenGroup(ng)
	}
	return nil
}

func (s *socket) leaveGroup(group netip.Addr) error {
	s.mu.Lock()
	var g *mcastGroup
	for i, o := range s.groups {
		if o.group == group {
			g = o
			s.groups = append(s.groups[:i:i], s.groups[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	if g == nil {
		return EADDRNOTAVAIL
	}
	s.k.net().forgetGroup(g)
	return nil
}

// leaveGroups ends the memberships of a socket that is closed.
func (s *socket) leaveGroups() {
	s.mu.Lock()
	gs := s.groups
	s.groups = nil
	s.mu.Unlock()
	n := s.k.net()
	for _, g := range gs {
		n.forgetGroup(g)
	}
}

func (n *NetConfig) forgetGroup(g *mcastGroup) {
	n.mu.Lock()
	if n.mcast[g.group]--; n.mcast[g.group] <= 0 {
		delete(n.mcast, g.group)
	}
	n.mu.Unlock()
	if g.host != nil {
		g.host.Close()
	}
}

// listenGroup receives the group on the host for s, once s has a port.
// Called with s.mu held.
func (s *socket) listenGroup(g *mcastGroup) {
	port := s.local.ap.Port()
	n := s.k.net()
	if g.host != nil || port == 0 || n.Isolated {
		return
	}
	network := "udp4"
	if !g.group.Is4() {
		network = "udp6"
	}
	lc := net.ListenConfig{Control: reuseControl}
	pc, err := lc.ListenPacket(context.Background(), network, mcastBind(g.group, port).String())
	if err != nil {
		s.k.Unsupported("multicast " + g.group.String() + ": " + err.Error())
		return
	}
	c := pc.(*net.UDPConn)
	ga := &net.UDPAddr{IP: g.group.AsSlice()}
	if g.group.Is4() {
		err = ipv4.NewPacketConn(c).JoinGroup(nil, ga)
	} else {
		err = ipv6.NewPacketConn(c).JoinGroup(nil, ga)
	}
	if err != nil {
		s.k.Unsupported("multicast " + g.group.String() + ": " + err.Error())
		c.Close()
		return
	}
	g.host = c
	go func() {
		buf := make([]byte, 65536)
		for {
			k, from, err := c.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			s.k.traffic.rx(k)
			s.deliver(netip.AddrPortFrom(from.Addr().Unmap(), from.Port()), append([]byte(nil), buf[:k]...))
		}
	}()
}

// sendMulticast sends a datagram to a group: to the container's socket on
// the port, if the container is a member and the sender loops, and to the
// host's networks.
func (t *Thread) sendMulticast(s *socket, data []byte, dst netip.AddrPort) (int, error) {
	n := t.P.k.net()
	t.ensureUDP(s) // gives it a port
	group := dst.Addr().Unmap()
	s.mu.Lock()
	loop, ttl := s.optInt(IPPROTO_IP, IP_MULTICAST_LOOP, 1), s.optInt(IPPROTO_IP, IP_MULTICAST_TTL, 1)
	if !group.Is4() {
		loop, ttl = s.optInt(IPPROTO_IPV6, IPV6_MULTICAST_LOOP, 1), s.optInt(IPPROTO_IPV6, IPV6_MULTICAST_HOPS, 1)
	}
	src := netip.AddrPortFrom(n.IP, s.local.ap.Port())
	if ifa := s.opts[[2]int{IPPROTO_IP, IP_MULTICAST_IF}]; group.Is4() && len(ifa) >= 4 {
		if len(ifa) >= 8 {
			ifa = ifa[4:] // struct ip_mreqn: imr_address
		}
		if a := netip.AddrFrom4([4]byte(ifa[:4])); n.isOwn(a) {
			src = netip.AddrPortFrom(a, src.Port())
		}
	}
	udp := s.udp
	s.mu.Unlock()
	if !n.Isolated && ttl > 0 {
		t.P.k.sendPeerGroup(src, netip.AddrPortFrom(group, dst.Port()), data)
	}
	if loop != 0 {
		n.mu.Lock()
		target := n.udp[dst.Port()]
		member := n.mcast[group] > 0
		n.mu.Unlock()
		if target != nil && member {
			target.mu.Lock()
			la := target.local.ap.Addr().Unmap()
			target.mu.Unlock()
			if !la.IsValid() || la.IsUnspecified() || la == group || n.isOwn(la) {
				target.deliver(src, append([]byte(nil), data...))
			}
		}
	}
	if n.Isolated || ttl == 0 || udp == nil {
		return len(data), nil
	}
	if group.Is4() {
		p := ipv4.NewPacketConn(udp)
		p.SetMulticastTTL(ttl)
		p.SetMulticastLoopback(false)
	}
	p6 := ipv6.NewPacketConn(udp)
	p6.SetMulticastHopLimit(ttl)
	p6.SetMulticastLoopback(false)
	k, err := udp.WriteToUDPAddrPort(data, netip.AddrPortFrom(group, dst.Port()))
	if err != nil {
		if loop != 0 {
			return len(data), nil // the container got it
		}
		return 0, hostErrno(err)
	}
	s.k.traffic.tx(k)
	return k, nil
}
