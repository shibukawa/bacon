package kernel

// rtnetlink for Android: interfaces, their addresses, routes and rules that
// programs set (netd, IpClient), and the notifications of each change to
// the sockets that listen for them. As netfilter and bpf(2) here, the
// tables are held, not used: the guest's sockets reach the host's network
// whatever they say. Containers other than Android's keep the read-only
// view of netlink.go.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

const (
	rtmNewLink  = 16
	rtmDelLink  = 17
	rtmGetLink  = 18
	rtmSetLink  = 19
	rtmNewAddr  = 20
	rtmDelAddr  = 21
	rtmGetAddr  = 22
	rtmNewRoute = 24
	rtmDelRoute = 25
	rtmGetRoute = 26
	rtmGetNeigh = 30
	rtmNewRule  = 32
	rtmDelRule  = 33
	rtmGetRule  = 34

	nlmFRequest = 0x1
	nlmFMulti   = 0x2
	nlmFAck     = 0x4
	nlmFEcho    = 0x8
	nlmFExcl    = 0x200
	nlmFCreate  = 0x400

	// Multicast groups (RTNLGRP_*), as numbers.
	rtnlgrpLink       = 1
	rtnlgrpIPv4IfAddr = 5
	rtnlgrpIPv4Route  = 7
	rtnlgrpIPv4Rule   = 8
	rtnlgrpIPv6IfAddr = 9
	rtnlgrpIPv6Route  = 11
	rtnlgrpIPv6Rule   = 19

	iffUp      = 0x1
	iffRunning = 0x40
	iffLowerUp = 0x10000

	rtScopeUniverse = 0
	rtScopeLink     = 253
	rtScopeHost     = 254
	rtTableMain     = 254
)

type rtAddr struct {
	index uint32
	p     netip.Prefix // the address and its prefix length
	scope uint8
}

// rtObj is a route or a rule as it was given: its family and message.
type rtObj struct {
	family uint8
	b      []byte
}

type rtnlState struct {
	mu     sync.Mutex
	links  []iface
	addrs  []rtAddr
	routes []rtObj
	rules  []rtObj
	subs   map[*netlinkSock]struct{}
}

// rtnl is the kernel's, made from the container's interfaces.
func (k *Kernel) rtnl() *rtnlState {
	k.rtOnce.Do(func() {
		r := &rtnlState{subs: map[*netlinkSock]struct{}{}}
		for _, i := range k.netInterfaces() {
			r.links = append(r.links, i)
			if i.addr.IsValid() {
				scope := uint8(rtScopeUniverse)
				if i.name == "lo" {
					scope = rtScopeHost
				}
				r.addrs = append(r.addrs, rtAddr{index: i.index, p: netip.PrefixFrom(i.addr, int(i.prefix)), scope: scope})
			}
		}
		r.addrs = append(r.addrs, rtAddr{index: 1, p: netip.MustParsePrefix("::1/128"), scope: rtScopeHost})
		for _, a := range r.addrs {
			if rt := a.subnetRoute(); rt != nil {
				r.routes = append(r.routes, *rt)
			}
		}
		k.rt = r
	})
	return k.rt
}

// androidInterfaces is interfaces() for Android: as programs set them, the
// first IPv4 address of each.
func (r *rtnlState) interfaces() []iface {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]iface, len(r.links))
	for i, l := range r.links {
		l.addr, l.prefix = netip.Addr{}, 0
		for _, a := range r.addrs {
			if a.index == l.index && a.p.Addr().Is4() {
				l.addr, l.prefix = a.p.Addr(), uint8(a.p.Bits())
				break
			}
		}
		out[i] = l
	}
	return out
}

func (r *rtnlState) link(index uint32, name string) *iface {
	for i := range r.links {
		if l := &r.links[i]; index != 0 && l.index == index || index == 0 && name != "" && l.name == name {
			return l
		}
	}
	return nil
}

// subnetRoute is the route that Linux adds for an address: to its subnet,
// through its interface, in the main table.
func (a rtAddr) subnetRoute() *rtObj {
	if !a.p.Addr().Is4() || a.scope == rtScopeHost || a.p.Bits() == 32 {
		return nil
	}
	m := a.p.Masked()
	h := []byte{AF_INET, uint8(m.Bits()), 0, 0, rtTableMain, 2 /* kernel */, rtScopeLink, 1 /* unicast */, 0, 0, 0, 0}
	dst := m.Addr().As4()
	h = append(h, rtattr(1, dst[:])...) // RTA_DST
	src := a.p.Addr().As4()
	h = append(h, rtattr(7, src[:])...) // RTA_PREFSRC
	h = append(h, rtattr(4, binary.LittleEndian.AppendUint32(nil, a.index))...)
	h = append(h, rtattr(15, binary.LittleEndian.AppendUint32(nil, rtTableMain))...)
	return &rtObj{family: AF_INET, b: h}
}

// notify sends msg to the sockets that listen to group.
func (r *rtnlState) notify(group int, msg []byte) {
	for nl := range r.subs {
		if nl.groups.Load()&(1<<(group-1)) != 0 {
			nl.push(msg)
		}
	}
}

func (nl *netlinkSock) push(msg []byte) {
	nl.mu.Lock()
	nl.resp = append(nl.resp, msg)
	nl.mu.Unlock()
	nl.q.Notify()
}

func linkMsg(typ uint16, l *iface, seq, pid uint32, flags uint16) []byte {
	le := binary.LittleEndian
	p := make([]byte, 16)
	arp := uint16(1) // ARPHRD_ETHER
	if l.name == "lo" {
		arp = 772
	}
	le.PutUint16(p[2:], arp)
	le.PutUint32(p[4:], l.index)
	le.PutUint32(p[8:], l.flags)
	le.PutUint32(p[12:], 0xffffffff)
	p = append(p, rtattr(3, append([]byte(l.name), 0))...)
	p = append(p, rtattr(4, le.AppendUint32(nil, l.mtu))...)
	p = append(p, rtattr(13, le.AppendUint32(nil, 1000))...) // IFLA_TXQLEN
	oper := byte(2)                                          // IF_OPER_DOWN
	if l.flags&iffUp != 0 {
		oper = 6 // IF_OPER_UP
	}
	p = append(p, rtattr(16, []byte{oper})...) // IFLA_OPERSTATE
	p = append(p, rtattr(33, []byte{1})...)    // IFLA_CARRIER
	p = append(p, rtattr(1, l.mac[:])...)      // IFLA_ADDRESS
	bcast := [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if l.name == "lo" {
		bcast = [6]byte{}
	}
	p = append(p, rtattr(2, bcast[:])...) // IFLA_BROADCAST
	return nlmsg(typ, flags, seq, pid, p)
}

func (r *rtnlState) addrMsg(typ uint16, a rtAddr, seq, pid uint32, flags uint16) []byte {
	le := binary.LittleEndian
	fam := byte(AF_INET6)
	if a.p.Addr().Is4() {
		fam = AF_INET
	}
	p := []byte{fam, uint8(a.p.Bits()), 0x80 /* IFA_F_PERMANENT */, a.scope, 0, 0, 0, 0}
	le.PutUint32(p[4:], a.index)
	ip := a.p.Addr().AsSlice()
	p = append(p, rtattr(1, ip)...) // IFA_ADDRESS
	if fam == AF_INET {
		p = append(p, rtattr(2, ip)...) // IFA_LOCAL
		if l := r.link(a.index, ""); l != nil {
			p = append(p, rtattr(3, append([]byte(l.name), 0))...) // IFA_LABEL
		}
	}
	p = append(p, rtattr(8, le.AppendUint32(nil, 0x80))...) // IFA_FLAGS
	ci := make([]byte, 16)
	le.PutUint32(ci[0:], 0xffffffff)
	le.PutUint32(ci[4:], 0xffffffff)
	p = append(p, rtattr(6, ci)...) // IFA_CACHEINFO
	return nlmsg(typ, flags, seq, pid, p)
}

// attrs parses the attributes after a header of n bytes.
func rtAttrs(b []byte, n int) map[uint16][]byte {
	m := map[uint16][]byte{}
	if len(b) < n {
		return m
	}
	for a := b[n:]; len(a) >= 4; {
		l := int(binary.LittleEndian.Uint16(a))
		if l < 4 || l > len(a) {
			break
		}
		m[binary.LittleEndian.Uint16(a[2:])&0x3fff] = a[4:l]
		a = a[min((l+3)&^3, len(a)):]
	}
	return m
}

// routeKey is what tells routes apart: family, destination, table, type,
// interface, gateway.
func routeKey(b []byte) string {
	if len(b) < 12 {
		return ""
	}
	at := rtAttrs(b, 12)
	table := []byte{b[4]}
	if t := at[15]; len(t) == 4 {
		table = t
	}
	var k bytes.Buffer
	k.Write([]byte{b[0], b[1], b[7]})
	for _, v := range [][]byte{table, at[1], at[4], at[5]} {
		k.WriteByte(byte(len(v)))
		k.Write(v)
	}
	return k.String()
}

// rtnlRequest handles a request to the Android rtnetlink; it returns the
// answer for nl.
func (nl *netlinkSock) rtnlRequest(t *Thread, m []byte) []byte {
	le := binary.LittleEndian
	r := t.P.k.rtnl()
	typ, flags, seq := le.Uint16(m[4:]), le.Uint16(m[6:]), le.Uint32(m[8:])
	body := m[16:]
	dump := flags&nlmFDump == nlmFDump
	ack := func(err Errno) []byte {
		if err == 0 && flags&nlmFAck == 0 {
			return nil
		}
		return nl.nlError(m, err)
	}
	if typ >= rtmNewLink && typ%4 != 2 && typ != rtmGetNeigh && !t.capable(capNetAdmin) {
		return nl.nlError(m, EPERM)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	family := byte(0)
	if len(body) > 0 {
		family = body[0]
	}
	switch typ {
	case rtmGetLink:
		if !dump {
			var idx uint32
			if len(body) >= 8 {
				idx = le.Uint32(body[4:])
			}
			name := cstr(rtAttrs(body, 16)[3])
			l := r.link(idx, name)
			if l == nil {
				return nl.nlError(m, ENODEV)
			}
			return linkMsg(rtmNewLink, l, seq, nl.pid, 0)
		}
		var out []byte
		for i := range r.links {
			out = append(out, linkMsg(rtmNewLink, &r.links[i], seq, nl.pid, nlmFMulti)...)
		}
		return append(out, nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))...)
	case rtmNewLink, rtmSetLink:
		if len(body) < 16 {
			return nl.nlError(m, EINVAL)
		}
		l := r.link(le.Uint32(body[4:]), cstr(rtAttrs(body, 16)[3]))
		if l == nil {
			// New links (dummy, tun...) are not made.
			return nl.nlError(m, EOPNOTSUPP)
		}
		if change := le.Uint32(body[12:]); change&iffUp != 0 || change == 0 && le.Uint32(body[8:])&iffUp != 0 {
			r.setUp(l, le.Uint32(body[8:])&iffUp != 0)
		}
		if mtu := rtAttrs(body, 16)[4]; len(mtu) == 4 {
			l.mtu = le.Uint32(mtu)
		}
		r.notify(rtnlgrpLink, linkMsg(rtmNewLink, l, 0, 0, 0))
		return ack(0)
	case rtmDelLink:
		return nl.nlError(m, EOPNOTSUPP)
	case rtmGetAddr:
		var out []byte
		for _, a := range r.addrs {
			if family == 0 || family == AF_INET && a.p.Addr().Is4() || family == AF_INET6 && !a.p.Addr().Is4() {
				out = append(out, r.addrMsg(rtmNewAddr, a, seq, nl.pid, nlmFMulti)...)
			}
		}
		return append(out, nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))...)
	case rtmNewAddr, rtmDelAddr:
		if len(body) < 8 {
			return nl.nlError(m, EINVAL)
		}
		at := rtAttrs(body, 8)
		ip := at[2] // IFA_LOCAL, else IFA_ADDRESS
		if ip == nil {
			ip = at[1]
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return nl.nlError(m, EINVAL)
		}
		a := rtAddr{index: le.Uint32(body[4:]), p: netip.PrefixFrom(addr.Unmap(), int(body[1])), scope: body[3]}
		if r.link(a.index, "") == nil {
			return nl.nlError(m, ENODEV)
		}
		if a.p.Addr().IsUnspecified() {
			// 0.0.0.0: no address, as SIOCSIFADDR takes it.
			for i := len(r.addrs) - 1; i >= 0; i-- {
				if x := r.addrs[i]; x.index == a.index && x.p.Addr().Is4() == a.p.Addr().Is4() {
					r.delAddr(x)
				}
			}
			return ack(0)
		}
		if typ == rtmNewAddr {
			return ack(r.addAddr(a, flags))
		}
		return ack(r.delAddr(a))
	case rtmGetRoute, rtmGetRule:
		list, newTyp := r.routes, uint16(rtmNewRoute)
		if typ == rtmGetRule {
			list, newTyp = r.rules, rtmNewRule
		}
		var out []byte
		for _, o := range list {
			if family == 0 || o.family == family {
				out = append(out, nlmsg(newTyp, nlmFMulti, seq, nl.pid, o.b)...)
			}
		}
		if !dump {
			if len(out) == 0 {
				return nl.nlError(m, ENETUNREACH)
			}
			return out
		}
		return append(out, nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))...)
	case rtmNewRoute, rtmDelRoute:
		if len(body) < 12 {
			return nl.nlError(m, EINVAL)
		}
		o := rtObj{family: body[0], b: append([]byte(nil), body...)}
		key := routeKey(o.b)
		group := rtnlgrpIPv4Route
		if o.family == AF_INET6 {
			group = rtnlgrpIPv6Route
		}
		for i, x := range r.routes {
			if routeKey(x.b) != key {
				continue
			}
			if typ == rtmNewRoute {
				if flags&nlmFExcl != 0 {
					return nl.nlError(m, EEXIST)
				}
				r.routes[i] = o
				return ack(0)
			}
			r.routes = append(r.routes[:i], r.routes[i+1:]...)
			r.notify(group, nlmsg(rtmDelRoute, 0, 0, 0, x.b))
			return ack(0)
		}
		if typ == rtmDelRoute {
			return nl.nlError(m, ESRCH)
		}
		r.routes = append(r.routes, o)
		r.notify(group, nlmsg(rtmNewRoute, 0, 0, 0, o.b))
		return ack(0)
	case rtmNewRule, rtmDelRule:
		if len(body) < 12 {
			return nl.nlError(m, EINVAL)
		}
		o := rtObj{family: body[0], b: append([]byte(nil), body...)}
		group := rtnlgrpIPv4Rule
		if o.family == AF_INET6 {
			group = rtnlgrpIPv6Rule
		}
		for i, x := range r.rules {
			if x.family == o.family && bytes.Equal(x.b, o.b) {
				if typ == rtmNewRule {
					return nl.nlError(m, EEXIST)
				}
				r.rules = append(r.rules[:i], r.rules[i+1:]...)
				r.notify(group, nlmsg(rtmDelRule, 0, 0, 0, x.b))
				return ack(0)
			}
		}
		if typ == rtmDelRule {
			return nl.nlError(m, ENOENT)
		}
		r.rules = append(r.rules, o)
		r.notify(group, nlmsg(rtmNewRule, 0, 0, 0, o.b))
		return ack(0)
	case rtmGetNeigh:
		return nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))
	}
	if typ%4 == 2 { // other dumps: none of those
		return nlmsg(nlmsgDone, nlmFMulti, seq, nl.pid, make([]byte, 4))
	}
	return ack(0) // qdiscs, neighbours...: taken, not kept
}

// setUp brings l up or down; under r.mu.
func (r *rtnlState) setUp(l *iface, up bool) {
	if up {
		l.flags |= iffUp | iffRunning | iffLowerUp
	} else {
		l.flags &^= iffUp | iffRunning | iffLowerUp
	}
}

// addAddr adds a, and its subnet route; under r.mu.
func (r *rtnlState) addAddr(a rtAddr, flags uint16) Errno {
	group := rtnlgrpIPv4IfAddr
	if !a.p.Addr().Is4() {
		group = rtnlgrpIPv6IfAddr
	}
	for i, x := range r.addrs {
		if x.index == a.index && x.p.Addr() == a.p.Addr() {
			if flags&nlmFExcl != 0 {
				return EEXIST
			}
			r.addrs[i] = a
			r.notify(group, r.addrMsg(rtmNewAddr, a, 0, 0, 0))
			return 0
		}
	}
	r.addrs = append(r.addrs, a)
	r.notify(group, r.addrMsg(rtmNewAddr, a, 0, 0, 0))
	if rt := a.subnetRoute(); rt != nil {
		r.routes = append(r.routes, *rt)
		r.notify(rtnlgrpIPv4Route, nlmsg(rtmNewRoute, 0, 0, 0, rt.b))
	}
	return 0
}

// delAddr removes a (its address on its interface) and its subnet route;
// under r.mu.
func (r *rtnlState) delAddr(a rtAddr) Errno {
	for i, x := range r.addrs {
		if x.index != a.index || x.p.Addr() != a.p.Addr() {
			continue
		}
		r.addrs = append(r.addrs[:i], r.addrs[i+1:]...)
		group := rtnlgrpIPv4IfAddr
		if !x.p.Addr().Is4() {
			group = rtnlgrpIPv6IfAddr
		}
		r.notify(group, r.addrMsg(rtmDelAddr, x, 0, 0, 0))
		if rt := x.subnetRoute(); rt != nil {
			key := routeKey(rt.b)
			for j, y := range r.routes {
				if routeKey(y.b) == key {
					r.routes = append(r.routes[:j], r.routes[j+1:]...)
					r.notify(rtnlgrpIPv4Route, nlmsg(rtmDelRoute, 0, 0, 0, y.b))
					break
				}
			}
		}
		return 0
	}
	return EADDRNOTAVAIL
}

// setIPv4 is SIOCSIFADDR and SIOCSIFNETMASK: the interface's IPv4 address
// (0.0.0.0: none) or the prefix length of it.
func (r *rtnlState) setIPv4(index uint32, addr netip.Addr, bits int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var old *rtAddr
	for i := range r.addrs {
		if r.addrs[i].index == index && r.addrs[i].p.Addr().Is4() {
			old = &r.addrs[i]
			break
		}
	}
	if old != nil {
		if !addr.IsValid() {
			addr = old.p.Addr()
		}
		if bits < 0 {
			bits = old.p.Bits()
		}
		r.delAddr(*old)
	}
	if !addr.IsValid() || addr.IsUnspecified() {
		return
	}
	if bits < 0 {
		bits = 24
	}
	r.addAddr(rtAddr{index: index, p: netip.PrefixFrom(addr, bits)}, 0)
}

// setFlags is SIOCSIFFLAGS.
func (r *rtnlState) setFlags(index uint32, flags uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if l := r.link(index, ""); l != nil {
		r.setUp(l, flags&iffUp != 0)
		r.notify(rtnlgrpLink, linkMsg(rtmNewLink, l, 0, 0, 0))
	}
}

// subscribe and unsubscribe keep the sockets that may listen.
func (r *rtnlState) subscribe(nl *netlinkSock) {
	r.mu.Lock()
	r.subs[nl] = struct{}{}
	r.mu.Unlock()
}

func (r *rtnlState) unsubscribe(nl *netlinkSock) {
	r.mu.Lock()
	delete(r.subs, nl)
	r.mu.Unlock()
}

// sysClassNet is /sys/class/net: a directory for each interface, with what
// netd and the like read there.
func (k *Kernel) sysClassNet() *vfs.Inode {
	return dirNode(func() map[string]*vfs.Inode {
		m := map[string]*vfs.Inode{}
		for _, l := range k.rtnl().interfaces() {
			name := l.name
			get := func(f func(l iface) string) *vfs.Inode {
				return genText(func() string {
					for _, x := range k.rtnl().interfaces() {
						if x.name == name {
							return f(x) + "\n"
						}
					}
					return "\n"
				})
			}
			typ := "1"
			if name == "lo" {
				typ = "772"
			}
			m[name] = dirNode(func() map[string]*vfs.Inode {
				return map[string]*vfs.Inode{
					"ifindex":      get(func(l iface) string { return fmt.Sprint(l.index) }),
					"iflink":       get(func(l iface) string { return fmt.Sprint(l.index) }),
					"mtu":          get(func(l iface) string { return fmt.Sprint(l.mtu) }),
					"flags":        get(func(l iface) string { return fmt.Sprintf("%#x", l.flags&0xffff) }),
					"address":      get(func(l iface) string { return net.HardwareAddr(l.mac[:]).String() }),
					"broadcast":    get(func(iface) string { return "ff:ff:ff:ff:ff:ff" }),
					"carrier":      get(func(iface) string { return "1" }),
					"operstate":    get(func(l iface) string { return map[bool]string{true: "up", false: "down"}[l.flags&iffUp != 0] }),
					"type":         get(func(iface) string { return typ }),
					"addr_len":     get(func(iface) string { return "6" }),
					"tx_queue_len": get(func(iface) string { return "1000" }),
					"dev_id":       get(func(iface) string { return "0x0" }),
				}
			})
		}
		return m
	})
}
