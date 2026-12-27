package kernel

import (
	"encoding/binary"
	"net/netip"
	"sync"
	"sync/atomic"

	. "github.com/shibukawa/bacon/internal/linux"
)

type iface struct {
	name    string
	index   uint32
	flags   uint32
	mtu     uint32
	mac     [6]byte
	addr    netip.Addr
	prefix  uint8
	gateway netip.Addr // if not NetConfig.Gateway
}

// interfaces are the container's network interfaces: for Android, as its
// programs set them up (rtnl.go).
func (k *Kernel) interfaces() []iface {
	if k.Android {
		return k.rtnl().interfaces()
	}
	return k.netInterfaces()
}

// netInterfaces are those of the container's network.
func (k *Kernel) netInterfaces() []iface {
	n := k.net()
	n.mu.Lock()
	own := n.own
	if len(own) == 0 {
		own = []ownAddr{{Prefix: netip.PrefixFrom(n.IP, 16)}}
	}
	n.mu.Unlock()
	ifs := []iface{{name: "lo", index: 1, flags: 0x1 | 0x8 | 0x40 | 0x10000, mtu: 65536, addr: netip.MustParseAddr("127.0.0.1"), prefix: 8}}
	if n.Isolated {
		return ifs
	}
	for i, o := range own {
		ip := o.Addr().As4()
		ifs = append(ifs, iface{name: "eth" + itoa(i), index: uint32(2 + i), flags: 0x1 | 0x2 | 0x40 | 0x1000 | 0x10000, mtu: 1500,
			mac: [6]byte{0x02, 0x42, ip[0], ip[1], ip[2], ip[3]}, addr: o.Addr(), prefix: uint8(o.Bits()), gateway: o.gateway})
	}
	return ifs
}

type netlinkSock struct {
	fileBase
	k      *Kernel
	groups atomic.Uint64 // multicast groups it listens to: bit n-1 for group n
	mu     sync.Mutex
	typ    int
	proto  int
	opts   map[[2]int][]byte // set by setsockopt, for getsockopt
	resp   [][]byte
	q      WaitQueue
	pid    uint32
}

func (nl *netlinkSock) Queue() *WaitQueue { return &nl.q }

func (nl *netlinkSock) Readiness(mask uint32) uint32 {
	nl.mu.Lock()
	defer nl.mu.Unlock()
	r := uint32(POLLOUT)
	if len(nl.resp) > 0 {
		r |= POLLIN
	}
	return r & mask
}

func (nl *netlinkSock) Stat(*File) (Stat, error) {
	return Stat{Mode: S_IFSOCK | 0o777, Nlink: 1, Blksize: 4096}, nil
}

func (t *Thread) newNetlink(typ, proto, flags int) uint64 {
	// NETLINK_ROUTE. Privileged containers also get NETLINK_NETFILTER, which
	// refuses all requests: iptables --version needs the socket. Android's
	// get NETLINK_KOBJECT_UEVENT for ueventd, on which no device comes.
	// And NETLINK_GENERIC, with nlctrl and no other family: a kernel
	// without cfg80211 (wificond asks for nl80211, which says there is no
	// Wi-Fi). And NETLINK_XFRM, of a kernel that keeps no IPsec state:
	// Android 17's netd stops without the socket.
	const netlinkUevent = 15
	android := t.P.k.Android && (proto == netlinkUevent || proto == netlinkGeneric || proto == netlinkXfrm)
	if proto != 0 && proto != netlinkSockDiag && !(proto == 12 && t.P.k.Privileged) && !android {
		t.P.k.Unsupported("netlink protocol " + itoa(proto))
		return errno(EPROTONOSUPPORT)
	}
	nl := &netlinkSock{k: t.P.k, typ: typ & 0xf, proto: proto, pid: uint32(t.P.PID)}
	if t.P.k.Android && proto == 0 {
		t.P.k.rtnl().subscribe(nl)
	}
	f := NewFile(nl, nil, O_RDWR|flags&O_NONBLOCK, "socket:[netlink]")
	return t.newFD(f, flags&O_CLOEXEC != 0)
}

func (t *Thread) netlinkFile(fd int) (*netlinkSock, bool) {
	f, err := t.getFile(fd)
	if err != nil {
		return nil, false
	}
	defer f.DecRef()
	nl, ok := f.Ops.(*netlinkSock)
	return nl, ok
}

// bind takes the multicast groups of sockaddr_nl (nl_groups, a mask of the
// first 32).
func (nl *netlinkSock) bind(t *Thread, addr, alen uint64) uint64 {
	if alen >= 12 {
		var sa [12]byte
		if t.P.MM.CopyIn(addr, sa[:]) != nil {
			return errno(EFAULT)
		}
		nl.groups.Store(uint64(binary.LittleEndian.Uint32(sa[8:])))
	}
	return 0
}

// Release forgets the socket's groups.
func (nl *netlinkSock) Release() {
	if nl.k != nil && nl.k.Android && nl.proto == 0 {
		nl.k.rtnl().unsubscribe(nl)
	}
}

func (nl *netlinkSock) getsockname(t *Thread, addr, lenp uint64) uint64 {
	b := make([]byte, 12)
	binary.LittleEndian.PutUint16(b, AF_NETLINK)
	binary.LittleEndian.PutUint32(b[4:], nl.pid)
	return errno(t.writeSockaddr(addr, lenp, b))
}

func nlmsg(typ, flags uint16, seq, pid uint32, payload []byte) []byte {
	b := make([]byte, 16, 16+len(payload)+4)
	binary.LittleEndian.PutUint32(b[0:], uint32(16+len(payload)))
	binary.LittleEndian.PutUint16(b[4:], typ)
	binary.LittleEndian.PutUint16(b[6:], flags)
	binary.LittleEndian.PutUint32(b[8:], seq)
	binary.LittleEndian.PutUint32(b[12:], pid)
	b = append(b, payload...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func rtattr(typ uint16, data []byte) []byte {
	b := make([]byte, 4, 4+len(data)+3)
	binary.LittleEndian.PutUint16(b[0:], uint16(4+len(data)))
	binary.LittleEndian.PutUint16(b[2:], typ)
	b = append(b, data...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func (nl *netlinkSock) handle(t *Thread, req []byte) {
	if nl.proto == 15 {
		return // uevents go from the kernel only
	}
	if nl.proto == netlinkGeneric {
		nl.genl(req)
		return
	}
	if nl.proto == netlinkXfrm {
		// No security associations nor policies: dumps are empty, and the
		// rest (netd flushes them) is done.
		for len(req) >= 16 {
			l := int(binary.LittleEndian.Uint32(req[0:]))
			if l < 16 || l > len(req) {
				break
			}
			h := req[:l]
			if binary.LittleEndian.Uint16(h[6:])&nlmFDump == nlmFDump {
				nl.push(nlmsg(nlmsgDone, 0, binary.LittleEndian.Uint32(h[8:]), nl.pid, make([]byte, 4)))
			} else {
				nl.push(nl.nlError(h, 0))
			}
			req = req[min((l+3)&^3, len(req)):]
		}
		return
	}
	if nl.proto == netlinkSockDiag {
		for len(req) >= 16 {
			l := int(binary.LittleEndian.Uint32(req[0:]))
			if l < 16 || l > len(req) {
				break
			}
			nl.push(nl.sockDiag(t, req[:l]))
			req = req[min((l+3)&^3, len(req)):]
		}
		return
	}
	if nl.proto == 0 && t.P.k.Android {
		for len(req) >= 16 {
			l := int(binary.LittleEndian.Uint32(req[0:]))
			if l < 16 || l > len(req) {
				break
			}
			if out := nl.rtnlRequest(t, req[:l]); out != nil {
				nl.push(out)
			}
			req = req[min((l+3)&^3, len(req)):]
		}
		return
	}
	for len(req) >= 16 {
		l := int(binary.LittleEndian.Uint32(req[0:]))
		if l < 16 || l > len(req) {
			break
		}
		typ := binary.LittleEndian.Uint16(req[4:])
		seq := binary.LittleEndian.Uint32(req[8:])
		var out []byte
		const multi = 0x2
		switch typ {
		case 18: // RTM_GETLINK
			ifs := t.P.k.interfaces()
			if flags := binary.LittleEndian.Uint16(req[6:]); flags&nlmFDump != nlmFDump {
				// One link, by index or name.
				var idx uint32
				if l >= 24 {
					idx = binary.LittleEndian.Uint32(req[20:])
				}
				name := cstr(rtAttrs(req[16:l], 16)[3])
				var one *iface
				for i := range ifs {
					if idx != 0 && ifs[i].index == idx || idx == 0 && name != "" && ifs[i].name == name {
						one = &ifs[i]
					}
				}
				nl.mu.Lock()
				if one == nil {
					nl.resp = append(nl.resp, nl.nlError(req[:l], ENODEV))
				} else {
					nl.resp = append(nl.resp, linkMsg(rtmNewLink, one, seq, nl.pid, 0))
				}
				nl.mu.Unlock()
				req = req[min((l+3)&^3, len(req)):]
				continue
			}
			for i := range ifs {
				out = append(out, linkMsg(rtmNewLink, &ifs[i], seq, nl.pid, multi)...)
			}
		case 22: // RTM_GETADDR
			for _, ifc := range t.P.k.interfaces() {
				p := make([]byte, 8)
				p[0] = AF_INET
				p[1] = ifc.prefix
				if ifc.name == "lo" {
					p[3] = 254 // RT_SCOPE_HOST
				}
				binary.LittleEndian.PutUint32(p[4:], ifc.index)
				a := ifc.addr.As4()
				p = append(p, rtattr(1, a[:])...)
				p = append(p, rtattr(2, a[:])...)
				p = append(p, rtattr(3, append([]byte(ifc.name), 0))...)
				out = append(out, nlmsg(20, multi, seq, nl.pid, p)...)
			}
		case rtmGetRoute:
			if len(req) >= 17 && req[16] == AF_INET6 {
				break // no IPv6 routes
			}
			for _, r := range t.P.k.netRoutes() {
				out = append(out, nlmsg(rtmNewRoute, multi, seq, nl.pid, r)...)
			}
		case rtmGetRule:
			if len(req) >= 17 && req[16] == AF_INET6 {
				break
			}
			for _, r := range defaultRules() {
				out = append(out, nlmsg(rtmNewRule, multi, seq, nl.pid, r)...)
			}
		case rtmGetNeigh:
			// None known.
		default:
			// Acknowledge with an error EOPNOTSUPP.
			p := make([]byte, 4, 20)
			binary.LittleEndian.PutUint32(p, uint32(0x100000000-int64(EOPNOTSUPP)))
			p = append(p, req[:16]...)
			out = nlmsg(2, 0, seq, nl.pid, p)
			nl.mu.Lock()
			nl.resp = append(nl.resp, out)
			nl.mu.Unlock()
			req = req[min((l+3)&^3, len(req)):]
			continue
		}
		var done [4]byte
		out = append(out, nlmsg(3, multi, seq, nl.pid, done[:])...)
		nl.mu.Lock()
		nl.resp = append(nl.resp, out)
		nl.mu.Unlock()
		if (l+3)&^3 > len(req) {
			break
		}
		req = req[(l+3)&^3:]
	}
	nl.q.Notify()
}

func (nl *netlinkSock) sendto(t *Thread, buf, length uint64) uint64 {
	b := make([]byte, min(length, 1<<16))
	if err := t.P.MM.CopyIn(buf, b); err != nil {
		return errno(EFAULT)
	}
	nl.handle(t, b)
	return length
}

func (nl *netlinkSock) sendmsg(t *Thread, msg uint64) uint64 {
	var h [56]byte
	if err := t.P.MM.CopyIn(msg, h[:]); err != nil {
		return errno(EFAULT)
	}
	vec, err := t.readIovec(binary.LittleEndian.Uint64(h[16:]), int(binary.LittleEndian.Uint64(h[24:])))
	if err != nil {
		return errno(err)
	}
	data, err := t.gather(vec, 1<<20)
	if err != nil {
		return errno(err)
	}
	nl.handle(t, data)
	return uint64(len(data))
}

// next takes the next message, waiting for one unless nonblock: the
// notifications of mq_notify(SIGEV_THREAD) come later, and the thread of
// libc that delivers them waits in recv.
func (nl *netlinkSock) next(t *Thread, peek, nonblock bool) ([]byte, error) {
	var ch chan struct{}
	for {
		nl.mu.Lock()
		if len(nl.resp) > 0 {
			r := nl.resp[0]
			if !peek {
				nl.resp = nl.resp[1:]
			}
			nl.mu.Unlock()
			return r, nil
		}
		nl.mu.Unlock()
		if nonblock {
			return nil, EAGAIN
		}
		if ch == nil {
			ch = make(chan struct{}, 1)
			nl.q.Subscribe(ch)
			defer nl.q.Unsubscribe(ch)
			continue // look again, subscribed
		}
		if err := t.Block(ch, -1); err == EINTR {
			return nil, ERESTARTSYS
		}
	}
}

// fdNonBlock reports whether the file of fd is O_NONBLOCK.
func (t *Thread) fdNonBlock(fd int) bool {
	f, err := t.getFile(fd)
	if err != nil {
		return false
	}
	defer f.DecRef()
	return f.NonBlock()
}

func (nl *netlinkSock) recvfrom(t *Thread, buf, length, addr, lenp uint64, flags int, nonblock bool) uint64 {
	r, err := nl.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	n := min(uint64(len(r)), length)
	if err := t.P.MM.CopyOut(buf, r[:n]); err != nil {
		return errno(EFAULT)
	}
	if addr != 0 {
		sa := make([]byte, 12)
		binary.LittleEndian.PutUint16(sa, AF_NETLINK)
		t.writeSockaddr(addr, lenp, sa)
	}
	if flags&MSG_TRUNC != 0 {
		return uint64(len(r))
	}
	return n
}

func (nl *netlinkSock) recvmsg(t *Thread, msg uint64, flags int, nonblock bool) uint64 {
	var h [56]byte
	if err := t.P.MM.CopyIn(msg, h[:]); err != nil {
		return errno(EFAULT)
	}
	vec, err := t.readIovec(binary.LittleEndian.Uint64(h[16:]), int(binary.LittleEndian.Uint64(h[24:])))
	if err != nil {
		return errno(EINVAL)
	}
	// MSG_PEEK|MSG_TRUNC asks for the length of the next message, as
	// iproute2 does before it reads it.
	r, err := nl.next(t, flags&MSG_PEEK != 0, nonblock || flags&MSG_DONTWAIT != 0)
	if err != nil {
		return errno(err)
	}
	rest, n := r, uint64(0)
	for _, v := range vec {
		k := min(uint64(len(rest)), v[1])
		if t.P.MM.CopyOut(v[0], rest[:k]) != nil {
			return errno(EFAULT)
		}
		rest, n = rest[k:], n+k
	}
	if name := binary.LittleEndian.Uint64(h[0:]); name != 0 {
		sa := make([]byte, 12)
		binary.LittleEndian.PutUint16(sa, AF_NETLINK)
		t.P.MM.CopyOut(name, sa)
		binary.LittleEndian.PutUint32(h[8:], 12)
	}
	binary.LittleEndian.PutUint64(h[40:], 0)
	mflags := uint32(0)
	if len(rest) > 0 {
		mflags = MSG_TRUNC
	}
	binary.LittleEndian.PutUint32(h[48:], mflags)
	t.P.MM.CopyOut(msg, h[:])
	if flags&MSG_TRUNC != 0 {
		return uint64(len(r))
	}
	return n
}

func (nl *netlinkSock) Read(t *Thread, f *File, p []byte) (int, error) {
	r, err := nl.next(t, false, f.NonBlock())
	if err != nil {
		return 0, err
	}
	return copy(p, r), nil
}

func (nl *netlinkSock) Write(t *Thread, f *File, p []byte) (int, error) {
	nl.handle(t, p)
	return len(p), nil
}

// ifIoctl implements the classic interface ioctls on any socket.
func (t *Thread) ifIoctl(cmd, arg uint64) (uint64, error) {
	ifs := t.P.k.interfaces()
	mm := t.P.MM
	le := binary.LittleEndian
	if cmd == 0x8912 { // SIOCGIFCONF
		var ifc [16]byte
		if err := mm.CopyIn(arg, ifc[:]); err != nil {
			return 0, EFAULT
		}
		length := int(int32(le.Uint32(ifc[0:])))
		ptr := le.Uint64(ifc[8:])
		var out []byte
		for _, i := range ifs {
			if !i.addr.Is4() {
				continue // SIOCGIFCONF lists the interfaces with an IPv4 address
			}
			r := make([]byte, 40)
			copy(r, i.name)
			le.PutUint16(r[16:], AF_INET)
			a := i.addr.As4()
			copy(r[20:], a[:])
			out = append(out, r...)
		}
		if ptr != 0 {
			if len(out) > length {
				out = out[:length/40*40]
			}
			mm.CopyOut(ptr, out)
		}
		le.PutUint32(ifc[0:], uint32(len(out)))
		return 0, mm.CopyOut(arg, ifc[:4])
	}
	req := make([]byte, 40)
	if err := mm.CopyIn(arg, req); err != nil {
		return 0, EFAULT
	}
	if cmd == 0x8910 { // SIOCGIFNAME: the name of ifr_ifindex
		for _, i := range ifs {
			if i.index == le.Uint32(req[16:]) {
				clear(req[:16])
				copy(req[:15], i.name)
				return 0, mm.CopyOut(arg, req)
			}
		}
		return 0, ENODEV
	}
	name := cstring(req[:16])
	var ifc *iface
	for i := range ifs {
		if ifs[i].name == name {
			ifc = &ifs[i]
		}
	}
	if ifc == nil {
		return 0, ENODEV
	}
	switch cmd {
	case 0x8914, 0x8916, 0x891c, 0x8922, 0x8924, 0x8943: // SIOCSIF*: FLAGS, ADDR, NETMASK, MTU, HWADDR, TXQLEN
		if !t.P.k.Android {
			return 0, EPERM
		}
		if !t.capable(capNetAdmin) {
			return 0, EPERM
		}
		r := t.P.k.rtnl()
		switch cmd {
		case 0x8914:
			r.setFlags(ifc.index, uint32(le.Uint16(req[16:])))
		case 0x8916:
			r.setIPv4(ifc.index, netip.AddrFrom4([4]byte(req[20:24])), -1)
		case 0x891c:
			mask := binary.BigEndian.Uint32(req[20:24])
			bits := 0
			for mask&0x80000000 != 0 {
				bits, mask = bits+1, mask<<1
			}
			r.setIPv4(ifc.index, netip.Addr{}, bits)
		}
		return 0, nil
	}
	clear(req[16:])
	if (cmd == 0x8915 || cmd == 0x891b || cmd == 0x8919) && !ifc.addr.Is4() {
		return 0, EADDRNOTAVAIL
	}
	switch cmd {
	case 0x8913: // SIOCGIFFLAGS
		le.PutUint16(req[16:], uint16(ifc.flags))
	case 0x8915: // SIOCGIFADDR
		le.PutUint16(req[16:], AF_INET)
		a := ifc.addr.As4()
		copy(req[20:], a[:])
	case 0x8927: // SIOCGIFHWADDR
		le.PutUint16(req[16:], 1)
		copy(req[18:], ifc.mac[:])
	case 0x8921: // SIOCGIFMTU
		le.PutUint32(req[16:], ifc.mtu)
	case 0x8933: // SIOCGIFINDEX
		le.PutUint32(req[16:], ifc.index)
	case 0x8942: // SIOCGIFTXQLEN
		le.PutUint32(req[16:], 1000)
	case 0x891b, 0x8919: // SIOCGIFNETMASK, SIOCGIFBRDADDR
		le.PutUint16(req[16:], AF_INET)
		m := netip.PrefixFrom(ifc.addr, int(ifc.prefix)).Masked().Addr().As4()
		if cmd == 0x891b {
			bits := ^uint32(0) << (32 - ifc.prefix)
			binary.BigEndian.PutUint32(req[20:], bits)
		} else {
			bits := binary.BigEndian.Uint32(m[:]) | ^(^uint32(0) << (32 - ifc.prefix))
			binary.BigEndian.PutUint32(req[20:], bits)
		}
	}
	return 0, mm.CopyOut(arg, req)
}

// setsockopt keeps what is set; nothing else changes.
func (nl *netlinkSock) setsockopt(level, name int, v []byte) {
	const solNetlink, addMembership, dropMembership = 270, 1, 2
	if level == solNetlink && (name == addMembership || name == dropMembership) && len(v) >= 4 {
		if g := binary.LittleEndian.Uint32(v); g >= 1 && g <= 64 {
			if name == addMembership {
				nl.groups.Or(1 << (g - 1))
			} else {
				nl.groups.And(^uint64(1 << (g - 1)))
			}
		}
		return
	}
	nl.mu.Lock()
	defer nl.mu.Unlock()
	if nl.opts == nil {
		nl.opts = map[[2]int][]byte{}
	}
	if level == SOL_SOCKET && (name == SO_RCVBUFFORCE || name == SO_SNDBUFFORCE) {
		name -= SO_RCVBUFFORCE - SO_RCVBUF // the same buffers, beyond the limit
	}
	nl.opts[[2]int{level, name}] = append([]byte(nil), v...)
}

// getsockopt answers as Linux does for what a netlink socket is, and with
// what was set for the rest (0 if nothing).
func (nl *netlinkSock) getsockopt(level, name int) []byte {
	le := binary.LittleEndian
	i32 := func(v int) []byte { return le.AppendUint32(nil, uint32(v)) }
	nl.mu.Lock()
	defer nl.mu.Unlock()
	v := nl.opts[[2]int{level, name}]
	switch {
	case level == SOL_SOCKET && name == SO_TYPE:
		return i32(nl.typ)
	case level == SOL_SOCKET && name == SO_DOMAIN:
		return i32(AF_NETLINK)
	case level == SOL_SOCKET && name == SO_PROTOCOL:
		return i32(nl.proto)
	case level == SOL_SOCKET && (name == SO_RCVBUF || name == SO_SNDBUF):
		if len(v) >= 4 && le.Uint32(v) > 0 && le.Uint32(v) < 1<<30 {
			return i32(2 * int(le.Uint32(v))) // doubled, as Linux does
		}
		return i32(sockBufSize)
	case len(v) > 0:
		return v
	}
	return i32(0)
}

const (
	netlinkXfrm    = 6
	netlinkGeneric = 16
	genlIDCtrl     = 16 // GENL_ID_CTRL, nlctrl's family
	nlmsgError     = 2
	nlmsgDone      = 3
	nlmFDump       = 0x300
)

// nlError is the NLMSG_ERROR that answers the request of header h.
func (nl *netlinkSock) nlError(h []byte, err Errno) []byte {
	p := binary.LittleEndian.AppendUint32(nil, uint32(-int32(err)))
	p = append(p, h[:16]...)
	return nlmsg(nlmsgError, 0, binary.LittleEndian.Uint32(h[8:]), nl.pid, p)
}

// genl answers generic netlink requests. nlctrl is the only family: it
// tells about itself, and that the others (nl80211...) are not there.
func (nl *netlinkSock) genl(req []byte) {
	le := binary.LittleEndian
	for len(req) >= 16 {
		l := int(le.Uint32(req[0:]))
		if l < 16 || l > len(req) {
			break
		}
		m := req[:l]
		req = req[min((l+3)&^3, len(req)):]
		typ, flags, seq := le.Uint16(m[4:]), le.Uint16(m[6:]), le.Uint32(m[8:])
		var out []byte
		const ctrlCmdGetFamily, ctrlCmdNewFamily = 3, 1
		if typ != genlIDCtrl || len(m) < 20 || m[16] != ctrlCmdGetFamily {
			out = nl.nlError(m, ENOENT)
		} else {
			// The family asked for, by CTRL_ATTR_FAMILY_ID (1) or _NAME (2).
			ours := flags&nlmFDump == nlmFDump
			for a := m[20:]; len(a) >= 4; {
				n := int(le.Uint16(a))
				if n < 4 || n > len(a) {
					break
				}
				switch v := a[4:n]; le.Uint16(a[2:]) {
				case 1:
					ours = len(v) >= 2 && le.Uint16(v) == genlIDCtrl
				case 2:
					ours = cstr(v) == "nlctrl"
				}
				a = a[min((n+3)&^3, len(a)):]
			}
			if !ours {
				out = nl.nlError(m, ENOENT)
			} else {
				p := []byte{ctrlCmdNewFamily, 2, 0, 0}
				p = append(p, rtattr(1, le.AppendUint16(nil, genlIDCtrl))...)
				p = append(p, rtattr(2, []byte("nlctrl\x00"))...)
				p = append(p, rtattr(3, le.AppendUint32(nil, 2))...)  // version
				p = append(p, rtattr(4, le.AppendUint32(nil, 0))...)  // header size
				p = append(p, rtattr(5, le.AppendUint32(nil, 10))...) // max attribute
				// CTRL_ATTR_MCAST_GROUPS: "notify".
				grp := append(rtattr(2, le.AppendUint32(nil, genlIDCtrl)), rtattr(1, []byte("notify\x00"))...)
				p = append(p, rtattr(7, rtattr(1, grp))...)
				if flags&nlmFDump == nlmFDump {
					out = nlmsg(genlIDCtrl, 0x2, seq, nl.pid, p)
					out = append(out, nlmsg(nlmsgDone, 0x2, seq, nl.pid, make([]byte, 4))...)
				} else {
					out = nlmsg(genlIDCtrl, 0, seq, nl.pid, p)
				}
			}
		}
		nl.mu.Lock()
		nl.resp = append(nl.resp, out)
		nl.mu.Unlock()
	}
	nl.q.Notify()
}

// netRoutes are the IPv4 routes of a container's network, as rtmsg and
// attributes: to each subnet through its interface, and the default one
// through the gateway (as /proc/net/route shows them).
func (k *Kernel) netRoutes() [][]byte {
	le := binary.LittleEndian
	n := k.net()
	var out [][]byte
	route := func(dst netip.Prefix, gw netip.Addr, index uint32, scope byte, src netip.Addr) []byte {
		proto := byte(3) // RTPROT_BOOT
		if !gw.IsValid() {
			proto = 2 // RTPROT_KERNEL
		}
		h := []byte{AF_INET, uint8(dst.Bits()), 0, 0, rtTableMain, proto, scope, 1, 0, 0, 0, 0}
		if dst.Bits() > 0 {
			a := dst.Addr().As4()
			h = append(h, rtattr(1, a[:])...) // RTA_DST
		}
		if gw.IsValid() {
			a := gw.As4()
			h = append(h, rtattr(5, a[:])...) // RTA_GATEWAY
		}
		if src.IsValid() {
			a := src.As4()
			h = append(h, rtattr(7, a[:])...) // RTA_PREFSRC
		}
		h = append(h, rtattr(4, le.AppendUint32(nil, index))...)
		return append(h, rtattr(15, le.AppendUint32(nil, rtTableMain))...)
	}
	for _, i := range k.interfaces() {
		if i.name == "lo" || !i.addr.Is4() {
			continue
		}
		gw := n.Gateway
		if i.gateway.IsValid() {
			gw = i.gateway
		}
		if i.name == "eth0" && !n.Isolated && gw.Unmap().Is4() {
			out = append(out, route(netip.PrefixFrom(netip.IPv4Unspecified(), 0), gw.Unmap(), i.index, rtScopeUniverse, netip.Addr{}))
		}
		out = append(out, route(netip.PrefixFrom(i.addr, int(i.prefix)).Masked(), netip.Addr{}, i.index, rtScopeLink, i.addr))
	}
	return out
}

// defaultRules are Linux's rules of a network namespace: local, main,
// default.
func defaultRules() [][]byte {
	le := binary.LittleEndian
	var out [][]byte
	for _, r := range [][2]uint32{{0, 255}, {32766, rtTableMain}, {32767, 253}} {
		h := []byte{AF_INET, 0, 0, 0, byte(r[1]), 0, 0, 1 /* FR_ACT_TO_TBL */, 0, 0, 0, 0}
		h = append(h, rtattr(6, le.AppendUint32(nil, r[0]))...)  // FRA_PRIORITY
		h = append(h, rtattr(15, le.AppendUint32(nil, r[1]))...) // FRA_TABLE
		out = append(out, h)
	}
	return out
}
