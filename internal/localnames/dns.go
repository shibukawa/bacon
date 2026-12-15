// Package localnames gives the containers of bacon serve names on this
// machine: <container>.bacon.local. A DNS server answers every name below
// bacon.local with one loopback address, where a router passes HTTP requests on
// to the published port of the container that the Host header names. The
// system only asks the DNS server after a rule for the domain was registered
// with it, which needs an administrator once (see nrpt_windows.go and
// resolver_darwin.go).
package localnames

import (
	"errors"
	"net"
	"net/netip"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

// Domain is the domain of the names, without dots around it.
const Domain = "bacon.local"

// ttl is short as the answer costs nothing, and long enough for a page with
// many requests to ask once.
const ttl = 30

// under reports whether name is the domain or a name below it.
func under(name, domain string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	return name == domain || strings.HasSuffix(name, "."+domain)
}

// answer returns the reply to a DNS query, or nil for what is not one. Names
// below domain have the address ip and no IPv6 address; other names do not
// exist. Callers ask A and AAAA at the same time and take what they get, so
// the empty answer for AAAA must not be an error.
func answer(query []byte, domain string, ip netip.Addr) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response || h.OpCode != 0 {
		return nil
	}
	q, err := p.Question()
	if err != nil {
		return nil
	}
	out := dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired}
	ours := q.Class == dnsmessage.ClassINET && under(q.Name.String(), domain)
	if !ours {
		out.RCode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(make([]byte, 0, 512), out)
	b.EnableCompression()
	if b.StartQuestions() != nil || b.Question(q) != nil {
		return nil
	}
	if ours && q.Type == dnsmessage.TypeA && ip.Is4() {
		if b.StartAnswers() != nil || b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: ttl}, dnsmessage.AResource{A: ip.As4()}) != nil {
			return nil
		}
	}
	msg, err := b.Finish()
	if err != nil {
		return nil
	}
	return msg
}

// DNS is a running DNS server.
type DNS struct{ conn net.PacketConn }

// ServeDNS answers queries at addr (UDP): ip for all names below Domain.
func ServeDNS(addr string, ip netip.Addr) (*DNS, error) {
	conn, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				// Windows reports here that an earlier answer reached nobody.
				continue
			}
			if msg := answer(buf[:n], Domain, ip); msg != nil {
				conn.WriteTo(msg, from)
			}
		}
	}()
	return &DNS{conn}, nil
}

// Addr is where the server listens.
func (d *DNS) Addr() net.Addr { return d.conn.LocalAddr() }

func (d *DNS) Close() error { return d.conn.Close() }
