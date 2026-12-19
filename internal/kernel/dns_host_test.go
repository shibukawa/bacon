package kernel

import (
	"net"
	"net/netip"
	"strings"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// fakeDNS answers every A query with addr, on a random port of loopback.
func fakeDNS(t *testing.T, addr [4]byte) netip.AddrPort {
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := c.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			h, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			m := dnsmessage.Message{Header: dnsmessage.Header{ID: h.ID, Response: true}, Questions: []dnsmessage.Question{q},
				Answers: []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 1}, Body: &dnsmessage.AResource{A: addr}}}}
			b, _ := m.Pack()
			c.WriteToUDPAddrPort(b, from)
		}
	}()
	return c.LocalAddr().(*net.UDPAddr).AddrPort()
}

func askA(t *testing.T, n *NetConfig, name string) string {
	t.Helper()
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 7, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	b, _ := q.Pack()
	r := forwardDNS(b, n.upstreamDNS(queryName(b)))
	var m dnsmessage.Message
	if r == nil || m.Unpack(r) != nil || len(m.Answers) == 0 {
		return ""
	}
	a := m.Answers[0].Body.(*dnsmessage.AResource).A
	return netip.AddrFrom4(a).String()
}

// TestHostDNSForward: names go to the servers the host has for their
// domain, on the port it has, others to its general servers; --dns of the
// container wins over both.
func TestHostDNSForward(t *testing.T) {
	general := fakeDNS(t, [4]byte{10, 0, 0, 1})
	corp := fakeDNS(t, [4]byte{10, 0, 0, 2})
	old := HostDNS
	t.Cleanup(func() { HostDNS = old })
	HostDNS = func(name string) []netip.AddrPort {
		if strings.HasSuffix(strings.TrimSuffix(name, "."), ".corp.example") {
			return []netip.AddrPort{corp}
		}
		return []netip.AddrPort{general}
	}
	n := &NetConfig{}
	if got := askA(t, n, "git.corp.example."); got != "10.0.0.2" {
		t.Errorf("git.corp.example: %q, want 10.0.0.2", got)
	}
	if got := askA(t, n, "example.com."); got != "10.0.0.1" {
		t.Errorf("example.com: %q, want 10.0.0.1", got)
	}
	if got := n.upstreamDNS("")[0]; got != general {
		t.Errorf("TCP goes to %v, want %v", got, general)
	}
	n.DNSServers = []netip.Addr{netip.MustParseAddr("192.0.2.53")}
	if got := n.upstreamDNS("git.corp.example."); len(got) != 1 || got[0] != netip.MustParseAddrPort("192.0.2.53:53") {
		t.Errorf("with --dns: %v", got)
	}
	HostDNS = func(string) []netip.AddrPort { return nil }
	n.DNSServers = nil
	if got := n.upstreamDNS("x."); len(got) != len(DNSServers) || got[0].Addr() != DNSServers[0] {
		t.Errorf("without host servers: %v", got)
	}
}
