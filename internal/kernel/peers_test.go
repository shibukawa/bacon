package kernel

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	. "github.com/shibukawa/bacon/internal/linux"
)

// joined returns a kernel without a machine on a network of its own.
func joined(t *testing.T, ip, token string) (*Kernel, Peer) {
	t.Helper()
	k := &Kernel{procs: map[int]*Process{}}
	p := Peer{IP: netip.MustParseAddr(ip), Token: strings.Repeat(token, 2*PeerTokenLen)}
	if err := k.JoinNetwork(&NetworkSpec{IP: p.IP, Token: p.Token}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.net().CloseNetwork)
	p.Addr = k.net().PeerAddr()
	return k, p
}

func testSocket(k *Kernel, typ int, state sockState, local string) *socket {
	s := &socket{k: k, family: AF_INET, typ: typ, state: state, opts: map[[2]int][]byte{}}
	s.rx = &streamBuf{q: &s.q}
	s.local.ap = netip.MustParseAddrPort(local)
	n := k.net()
	if typ == SOCK_STREAM {
		n.listeners[s.local.ap.Port()] = append(n.listeners[s.local.ap.Port()], s)
	} else {
		n.udp[s.local.ap.Port()] = s
	}
	return s
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no " + what)
		}
	}
}

func TestPeerTCP(t *testing.T) {
	k, p := joined(t, "10.89.0.3", "a")
	l := testSocket(k, SOCK_STREAM, ssListening, "0.0.0.0:80")
	testSocket(k, SOCK_STREAM, ssListening, "127.0.0.1:81")
	src := netip.MustParseAddrPort("10.89.0.2:40000")

	c, err := dialPeer(p, peerTCP, src, 80)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var s *socket
	waitFor(t, "connection", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(l.backlog) > 0 {
			s = l.backlog[0]
		}
		return s != nil
	})
	if s.remote.ap != src || s.local.ap.String() != "10.89.0.3:80" {
		t.Error(s.remote.ap, s.local.ap)
	}
	io.WriteString(c, "ping")
	waitFor(t, "data", func() bool { s.rx.mu.Lock(); defer s.rx.mu.Unlock(); return string(s.rx.data) == "ping" })
	s.mu.Lock()
	s.tx <- []byte("pong")
	s.mu.Unlock()
	b := make([]byte, 4)
	if _, err := io.ReadFull(c, b); err != nil || string(b) != "pong" {
		t.Errorf("%q %v", b, err)
	}

	for _, port := range []uint16{81, 82} { // only for the container itself; nobody
		if _, err := dialPeer(p, peerTCP, src, port); !errors.Is(err, errPeerRefused) {
			t.Error(port, err)
		}
	}
	wrong := p
	wrong.Token = strings.Repeat("b", 2*PeerTokenLen)
	if _, err := dialPeer(wrong, peerTCP, src, 80); err == nil {
		t.Error("connected with a wrong token")
	}
}

func TestPeerUDP(t *testing.T) {
	ka, a := joined(t, "10.89.0.2", "a")
	kb, b := joined(t, "10.89.0.3", "b")
	sa, sb := testSocket(ka, SOCK_DGRAM, ssBound, "10.89.0.2:1000"), testSocket(kb, SOCK_DGRAM, ssBound, "0.0.0.0:53")
	got := func(s *socket) (data, from string) {
		t.Helper()
		waitFor(t, "datagram", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.dgrams) > 0 })
		s.mu.Lock()
		defer s.mu.Unlock()
		d := s.dgrams[0]
		s.dgrams = s.dgrams[1:]
		return string(d.data), d.from.ap.String()
	}
	dst := netip.AddrPortFrom(b.IP, 53)
	if err := ka.sendPeer(1000, dst, nil); err != EHOSTUNREACH {
		t.Error("unknown peer:", err)
	}
	ka.net().SetPeers([]Peer{a, b})
	big := strings.Repeat("x", 65507)
	for _, want := range []string{"query", "", big} {
		if err := ka.sendPeer(1000, dst, []byte(want)); err != nil {
			t.Fatal(err)
		}
		if data, from := got(sb); data != want || from != "10.89.0.2:1000" {
			t.Errorf("%d bytes from %s, want %d", len(data), from, len(want))
		}
	}
	// b does not know a yet, but can answer.
	if err := kb.sendPeer(53, netip.AddrPortFrom(a.IP, 1000), []byte("answer")); err != nil {
		t.Fatal(err)
	}
	if data, from := got(sa); data != "answer" || from != "10.89.0.3:53" {
		t.Error(data, from)
	}
	// A connected socket only hears its peer.
	sb.mu.Lock()
	sb.state, sb.remote.ap = ssConnected, netip.MustParseAddrPort("10.89.0.2:7")
	sb.mu.Unlock()
	ka.sendPeer(1000, dst, []byte("other"))
	ka.sendPeer(7, dst, []byte("peer"))
	if data, _ := got(sb); data != "peer" {
		t.Error(data)
	}

	ka.net().SetPeers([]Peer{a})
	if err := ka.sendPeer(1000, dst, []byte("x")); err != EHOSTUNREACH {
		t.Error("removed peer:", err)
	}
	if _, ok, in := ka.net().peer(b.IP); ok || !in {
		t.Error("removed peer is known")
	}
	if _, _, in := ka.net().peer(ka.net().Gateway); in {
		t.Error("the host is no peer")
	}
}

// TestPeerGroup sends a datagram to a multicast group: the containers of
// the network that joined the group get it on the port, others do not.
func TestPeerGroup(t *testing.T) {
	ka, a := joined(t, "10.89.0.2", "a")
	kb, b := joined(t, "10.89.0.3", "b")
	kc, c := joined(t, "10.89.0.4", "c")
	group := netip.MustParseAddr("239.1.2.3")
	sb := testSocket(kb, SOCK_DGRAM, ssBound, "0.0.0.0:5000")
	sb2 := testSocket(kb, SOCK_DGRAM, ssBound, "10.89.0.3:5001") // bound to its address, not the group
	sc := testSocket(kc, SOCK_DGRAM, ssBound, "0.0.0.0:5000")
	kb.net().mcast = map[netip.Addr]int{group: 1}
	kc.net().mcast = map[netip.Addr]int{netip.MustParseAddr("239.9.9.9"): 1} // another group
	ka.net().SetPeers([]Peer{a, b, c})
	src := netip.MustParseAddrPort("10.89.0.2:1000")
	ka.sendPeerGroup(src, netip.AddrPortFrom(group, 5000), []byte("hello"))
	ka.sendPeerGroup(src, netip.AddrPortFrom(group, 5001), []byte("not for sb2"))
	waitFor(t, "datagram", func() bool { sb.mu.Lock(); defer sb.mu.Unlock(); return len(sb.dgrams) > 0 })
	sb.mu.Lock()
	if d := sb.dgrams[0]; string(d.data) != "hello" || d.from.ap != src {
		t.Errorf("%q from %v", d.data, d.from.ap)
	}
	sb.mu.Unlock()
	// The same link carries what follows; give the others time.
	ka.sendPeerGroup(src, netip.AddrPortFrom(group, 5000), []byte("again"))
	waitFor(t, "second datagram", func() bool { sb.mu.Lock(); defer sb.mu.Unlock(); return len(sb.dgrams) > 1 })
	time.Sleep(50 * time.Millisecond)
	for name, s := range map[string]*socket{"not a member": sc, "bound to its address": sb2} {
		s.mu.Lock()
		if len(s.dgrams) > 0 {
			t.Errorf("%s got %q", name, s.dgrams[0].data)
		}
		s.mu.Unlock()
	}
	// A unicast link to b is separate.
	sbu := testSocket(kb, SOCK_DGRAM, ssBound, "0.0.0.0:53")
	if err := ka.sendPeer(1000, netip.AddrPortFrom(b.IP, 53), []byte("unicast")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unicast datagram", func() bool { sbu.mu.Lock(); defer sbu.mu.Unlock(); return len(sbu.dgrams) > 0 })
}

func TestDNS(t *testing.T) {
	k, self := joined(t, "10.89.0.2", "a")
	self.Addr, self.Names = "", []string{"web"}
	k.net().SetPeers([]Peer{self,
		{IP: netip.MustParseAddr("10.89.0.3"), Names: []string{"db", "p-db-1", "db"}, Addr: "x"},
		{IP: netip.MustParseAddr("10.89.0.4"), Names: []string{"db"}, Addr: "x"}})
	ask := func(name string, typ dnsmessage.Type) (*dnsmessage.Message, []string) {
		t.Helper()
		q := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true},
			Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}}}
		b, err := q.Pack()
		if err != nil {
			t.Fatal(err)
		}
		r := k.net().answerDNS(b)
		if r == nil {
			return nil, nil
		}
		var m dnsmessage.Message
		if err := m.Unpack(r); err != nil || m.ID != 7 || !m.Response || m.RCode != 0 {
			t.Fatal(m, err)
		}
		ips := []string{}
		for _, a := range m.Answers {
			ips = append(ips, netip.AddrFrom4(a.Body.(*dnsmessage.AResource).A).String())
		}
		slices.Sort(ips)
		return &m, ips
	}
	for name, want := range map[string][]string{
		"web.": {"10.89.0.2"}, "DB.": {"10.89.0.3", "10.89.0.4"}, "p-db-1.": {"10.89.0.3"},
	} {
		if _, got := ask(name, dnsmessage.TypeA); !slices.Equal(got, want) {
			t.Error(name, got)
		}
	}
	if m, ips := ask("db.", dnsmessage.TypeAAAA); m == nil || len(ips) != 0 {
		t.Error("AAAA:", m)
	}
	if m, _ := ask("example.com.", dnsmessage.TypeA); m != nil {
		t.Error("answered for another name")
	}
	if k.net().answerDNS([]byte("junk")) != nil {
		t.Error("answered junk")
	}
	if !k.net().isDNS(netip.MustParseAddrPort("[::ffff:127.0.0.11]:53")) || k.net().isDNS(netip.MustParseAddrPort("127.0.0.1:53")) {
		t.Error("isDNS")
	}
}

// TestPeerJunk must not disturb later connections.
func TestPeerJunk(t *testing.T) {
	k, p := joined(t, "10.89.0.3", "a")
	testSocket(k, SOCK_STREAM, ssListening, "0.0.0.0:80")
	c, err := net.Dial("tcp", p.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: localhost:80\r\nAccept: */*\r\n\r\n")
	if b, _ := io.ReadAll(c); len(b) != 0 {
		t.Errorf("answered %q", b)
	}
	if c, err := dialPeer(p, peerTCP, netip.MustParseAddrPort("10.89.0.2:1"), 80); err != nil {
		t.Error(err)
	} else {
		c.Close()
	}
}

// TestPeerSubnets has two containers with two networks in common.
func TestPeerSubnets(t *testing.T) {
	addr := netip.MustParseAddr
	gw := addr("172.30.0.1")
	ka, a := joined(t, "10.89.0.2", "a")
	kb, b := joined(t, "172.30.0.10", "b")
	a2, b2 := a, b
	a2.IP, b2.IP = addr("172.30.0.2"), addr("10.89.0.3")
	self := func(p Peer, bits int, gw netip.Addr) Peer { return Peer{IP: p.IP, Bits: bits, Gateway: gw} }
	ka.net().SetPeers([]Peer{self(a, 0, netip.Addr{}), self(a2, 24, gw), b, b2})
	kb.net().SetPeers([]Peer{self(b, 24, gw), self(b2, 16, netip.Addr{}), a, a2})

	n := ka.net()
	for dst, want := range map[string]string{"172.30.0.10": "172.30.0.2", "10.89.0.3": "10.89.0.2", "::ffff:172.30.0.10": "172.30.0.2", "8.8.8.8": "10.89.0.2"} {
		if got := n.sourceFor(addr(dst)); got != addr(want) {
			t.Errorf("source for %s: %s, want %s", dst, got, want)
		}
	}
	for a, want := range map[string][3]bool{ // local, host, in a network
		"172.30.0.2": {true, false, true}, "10.89.0.2": {true, false, true}, "127.0.0.1": {true, false, false},
		"172.30.0.1": {false, true, false}, "10.89.255.254": {false, true, false},
		"172.30.0.99": {false, false, true}, "10.89.7.7": {false, false, true}, "172.30.1.1": {false, false, false},
	} {
		_, _, in := n.peer(addr(a))
		if got := [3]bool{n.isLocal(addr(a)), n.isHost(addr(a)), in}; got != want {
			t.Errorf("%s: %v, want %v", a, got, want)
		}
	}

	// A listener on one address is only reached through that network.
	l := testSocket(kb, SOCK_STREAM, ssListening, "172.30.0.10:80")
	c, err := dialPeer(b, peerTCP, netip.AddrPortFrom(n.sourceFor(b.IP), 40000), 80)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	waitFor(t, "connection", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.backlog) == 1 })
	if s := l.backlog[0]; s.remote.ap.String() != "172.30.0.2:40000" || s.local.ap.String() != "172.30.0.10:80" {
		t.Error(s.remote.ap, s.local.ap)
	}
	if _, err := dialPeer(b2, peerTCP, netip.AddrPortFrom(n.sourceFor(b2.IP), 40001), 80); !errors.Is(err, errPeerRefused) {
		t.Error("other address:", err)
	}

	// Datagrams come from the address on the network they use. A socket that
	// is not bound shows the main address, but hears all networks.
	sa, sb := testSocket(ka, SOCK_DGRAM, ssBound, "10.89.0.2:1000"), testSocket(kb, SOCK_DGRAM, ssBound, "0.0.0.0:53")
	get := func(s *socket) datagram {
		t.Helper()
		waitFor(t, "datagram", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return len(s.dgrams) > 0 })
		d := s.dgrams[0]
		s.dgrams = nil
		return d
	}
	for dst, src := range map[netip.Addr]string{b.IP: "172.30.0.2:1000", b2.IP: "10.89.0.2:1000"} {
		if err := ka.sendPeer(1000, netip.AddrPortFrom(dst, 53), []byte("q")); err != nil {
			t.Fatal(err)
		}
		from := get(sb).from.ap
		if from.String() != src {
			t.Errorf("to %s: from %s, want %s", dst, from, src)
		}
		if err := kb.sendPeer(53, from, []byte("a")); err != nil {
			t.Fatal(err)
		}
		if from := get(sa).from.ap; from != netip.AddrPortFrom(dst, 53) {
			t.Errorf("answer from %s, want %s", from, dst)
		}
	}

	var eth []string
	for _, i := range ka.interfaces() {
		eth = append(eth, i.name+" "+netip.PrefixFrom(i.addr, int(i.prefix)).String())
	}
	if want := []string{"lo 127.0.0.1/8", "eth0 10.89.0.2/16", "eth1 172.30.0.2/24"}; !slices.Equal(eth, want) {
		t.Error(eth)
	}
	if r := kb.routeText(); strings.Count(r, "\t00000000\t01001EAC\t0003") != 1 || strings.Count(r, "\t0003\t") != 1 {
		t.Error(r)
	}
}

// TestRestoredAddresses gives the sockets of a copy its new addresses.
func TestRestoredAddresses(t *testing.T) {
	prefix := netip.MustParsePrefix
	addr := netip.MustParseAddr
	l := &restorer{k: &Kernel{}, o: RestoreOptions{Network: &NetworkSpec{IP: addr("10.89.0.9"), Peers: []Peer{
		{IP: addr("10.89.0.9")}, {IP: addr("172.30.0.9"), Bits: 24}}}}}
	n := l.net(&ckNet{IP: "10.89.0.2", Gateway: "10.89.255.254", Own: []netip.Prefix{prefix("10.89.0.2/16"), prefix("172.30.0.2/24")}})
	if n.IP != addr("10.89.0.9") {
		t.Error(n.IP)
	}
	for old, want := range map[string]string{"10.89.0.2:1": "10.89.0.9:1", "172.30.0.2:1": "172.30.0.9:1",
		"[::ffff:172.30.0.2]:1": "[::ffff:172.30.0.9]:1", "172.30.0.3:1": "172.30.0.3:1", "0.0.0.0:1": "0.0.0.0:1"} {
		if got := l.addr(addrRec(sockAddr{family: AF_INET, ap: netip.MustParseAddrPort(old)})); got.ap.String() != want {
			t.Errorf("%s: %s, want %s", old, got.ap, want)
		}
	}
}
