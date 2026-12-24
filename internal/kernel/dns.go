package kernel

import (
	"math/rand/v2"
	"net"
	"net/netip"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A container on a network has a DNS server at 127.0.0.11, like in Docker. It
// knows the names of the peers and forwards all other queries. The names can
// change at any time, which /etc/hosts could not tell programs that read it
// only once.

// DNSAddr is the address of the DNS server inside a container on a network.
var DNSAddr = netip.MustParseAddr("127.0.0.11")

// DNSServers answer queries for names outside the container network when
// neither the container (--dns) nor the host (HostDNS) has servers.
var DNSServers = []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("1.1.1.1")}

const (
	dnsPort = 53
	// dnsTTL is short because a container that is created again has another
	// address.
	dnsTTL     = 5
	dnsTimeout = 2 * time.Second // for each server; resolvers wait 5 s
)

// dnsForwards limits the queries that wait for an answer.
var dnsForwards = make(chan struct{}, 256)

// isDNS reports whether dst is the DNS server of the container: 127.0.0.11
// on a network, and for Android the one that DHCP gives it (LinkDNS).
func (n *NetConfig) isDNS(dst netip.AddrPort) bool {
	if dst.Port() != dnsPort {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if a := dst.Addr().Unmap(); n.LinkDNS.IsValid() && a == n.LinkDNS {
		return true
	}
	return dst.Addr().Unmap() == DNSAddr && n.joined
}

// queryDNS handles a query that the guest sent from s to the DNS server at
// to.
func (n *NetConfig) queryDNS(s *socket, to netip.AddrPort, query []byte) {
	from := netip.AddrPortFrom(to.Addr().Unmap(), dnsPort)
	if r := n.answerDNS(query); r != nil {
		s.deliver(from, r)
		return
	}
	select {
	case dnsForwards <- struct{}{}:
	default:
		return // the resolver tries again
	}
	go func() {
		defer func() { <-dnsForwards }()
		if r := forwardDNS(query, n.upstreamDNS(queryName(query))); r != nil {
			s.deliver(from, r)
		}
	}()
}

// answerDNS returns the answer if the query is for the name of a peer.
func (n *NetConfig) answerDNS(query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response || h.OpCode != 0 {
		return nil
	}
	q, err := p.Question()
	if err != nil || q.Class != dnsmessage.ClassINET {
		return nil
	}
	n.mu.Lock()
	ips := append([]netip.Addr(nil), n.names[strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))]...)
	n.mu.Unlock()
	if len(ips) == 0 {
		return nil
	}
	m := dnsmessage.Message{
		Header: dnsmessage.Header{
			ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true,
		},
		Questions: []dnsmessage.Question{q},
	}
	// Other types have no records, but the name exists: an error would make
	// resolvers that ask for IPv4 and IPv6 addresses at once give up.
	if q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL {
		rand.Shuffle(len(ips), func(i, j int) { ips[i], ips[j] = ips[j], ips[i] })
		for _, ip := range ips[:min(len(ips), 20)] { // fits into 512 bytes
			m.Answers = append(m.Answers, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: dnsTTL},
				Body:   &dnsmessage.AResource{A: ip.As4()},
			})
		}
	}
	b, err := m.Pack()
	if err != nil {
		return nil
	}
	return b
}

// forwardDNS asks the servers one after the other.
func forwardDNS(query []byte, servers []netip.AddrPort) []byte {
	if len(query) < 12 {
		return nil
	}
	for _, server := range servers {
		if r := askDNS(server, query); r != nil {
			return r
		}
	}
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil {
		return nil
	}
	qs, err := p.AllQuestions()
	if err != nil {
		return nil
	}
	m := dnsmessage.Message{Header: dnsmessage.Header{
		ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: dnsmessage.RCodeServerFailure,
	}, Questions: qs}
	b, _ := m.Pack()
	return b
}

func askDNS(server netip.AddrPort, query []byte) []byte {
	c, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(server))
	if err != nil {
		return nil
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(dnsTimeout))
	if _, err := c.Write(query); err != nil {
		return nil
	}
	buf := make([]byte, 65536)
	for {
		k, err := c.Read(buf)
		if err != nil {
			return nil
		}
		if k >= 12 && buf[0] == query[0] && buf[1] == query[1] {
			return append([]byte(nil), buf[:k]...)
		}
	}
}
