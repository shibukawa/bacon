package localnames

import "net"

var sys = system{
	name:    "Windows",
	dnsAddr: Loopback + ":53", webAddr: Loopback + ":80", tlsAddr: Loopback + ":443",
	server:     Loopback,
	rule:       "the rule of Windows",
	ruleLeft:   "Windows still has the rule for ." + Domain,
	ruleUnread: "The rules of Windows cannot be read: ",
	noRule:     "Windows has no rule for ." + Domain,
	ruleSends:  "The rule of Windows sends",
	notFound:   "Windows has the rule, but does not find the names.",
	adminWait:  "Windows asks for an administrator. Its question may wait in the taskbar.",
	certWait:   "Windows asks about the certificate. Its question may be behind other windows.",
	others:     "Node.js",
	byHand:     func(verb string) string { return "in a terminal opened as administrator: bacon " + verb + " names" },
}

// listen listens on an address of its own, 127.0.0.2, which only this
// machine reaches.
func listen(addr string) (net.Listener, error) { return net.Listen("tcp", addr) }
