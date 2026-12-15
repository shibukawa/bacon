package localnames

import (
	"net"
	"net/netip"
	"strconv"
)

// On macOS only root can listen on a port below 1024 of a given address, but
// any user can on all addresses at once (0.0.0.0 and ::). So that names need
// no port in their URLs, the router listens on all addresses of ports 80 and
// 443 and drops connections that do not come from this machine.
var sys = system{
	name:    "macOS",
	dnsAddr: net.JoinHostPort(Loopback, strconv.Itoa(DNSPort)), webAddr: ":80", tlsAddr: ":443",
	server:     net.JoinHostPort(Loopback, strconv.Itoa(DNSPort)),
	rule:       "the file " + resolverFile(Domain),
	ruleLeft:   "macOS still has the rule for ." + Domain + " (" + resolverFile(Domain) + ")",
	ruleUnread: "The file " + resolverFile(Domain) + " cannot be read: ",
	noRule:     "macOS has no rule for ." + Domain + " (" + resolverFile(Domain) + ")",
	ruleSends:  "The file " + resolverFile(Domain) + " sends",
	notFound:   "macOS has the rule, but does not find the names.",
	adminWait:  "macOS asks for the password of an administrator. Its window may be behind others.",
	certWait:   "macOS asks for your password to change the certificates it trusts. Its window may be behind others.",
	others:     "Firefox, Node.js and Python",
	byHand:     func(verb string) string { return "in a terminal: sudo bacon " + verb + " names" },
}

// listen listens on addr, and lets only this machine connect.
func listen(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return localOnly{ln}, nil
}

// localOnly closes the connections that do not come from this machine.
type localOnly struct{ net.Listener }

func (l localOnly) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if fromHere(c.RemoteAddr()) {
			return c, nil
		}
		c.Close()
	}
}

// fromHere reports whether a is a loopback address.
func fromHere(a net.Addr) bool {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return false
	}
	ip, ok := netip.AddrFromSlice(ta.IP)
	return ok && ip.Unmap().IsLoopback()
}
