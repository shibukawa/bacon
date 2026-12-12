p = 'internal/kernel/net.go'
s = open(p, encoding='utf-8').read()

def rep(old, new, count=1):
    global s
    assert old in s, old
    s = s.replace(old, new, count)

rep("listeners map[uint16]*socket // TCP listeners by port (all local addresses)",
    "listeners map[uint16][]*socket // TCP listeners by port")
rep("listeners: map[uint16]*socket{},", "listeners: map[uint16][]*socket{},")
rep("if n.listeners[p] == nil && n.udp[p] == nil {", "if len(n.listeners[p]) == 0 && n.udp[p] == nil {")
rep("""		if n.listeners[s.local.ap.Port()] == s {
			delete(n.listeners, s.local.ap.Port())
		}""", """		n.removeListener(s)""")
rep("} else if s.stream() && n.listeners[port] != nil || !s.stream() && n.udp[port] != nil {",
    "} else if s.stream() && n.conflicts(s, sa.ap.Addr(), port) || !s.stream() && n.udp[port] != nil {")
rep("""		if o := n.listeners[port]; o != nil && o != s {
			n.mu.Unlock()
			return errno(EADDRINUSE)
		}
		n.listeners[port] = s""", """		if n.conflicts(s, s.local.ap.Addr(), port) {
			n.mu.Unlock()
			return errno(EADDRINUSE)
		}
		n.listeners[port] = append(n.listeners[port], s)""")
rep("""		l := n.listeners[dst.Port()]""", """		l := n.findListener(dst)""")

s += '''
func (s *socket) v6only() bool {
	if s.family != AF_INET6 {
		return false
	}
	b, ok := s.opts[[2]int{IPPROTO_IPV6, 26}]
	return ok && len(b) >= 4 && binary.LittleEndian.Uint32(b) != 0
}

// conflicts reports whether s may not listen on addr:port. Called with n.mu held.
func (n *NetConfig) conflicts(s *socket, addr netip.Addr, port uint16) bool {
	for _, o := range n.listeners[port] {
		if o == s {
			continue
		}
		oa := o.local.ap.Addr()
		sameFamily := o.family == s.family
		if !sameFamily {
			// Dual-stack v6 sockets also own the v4 port.
			v6 := o
			if s.family == AF_INET6 {
				v6 = s
			}
			if v6.v6only() {
				continue
			}
		}
		if oa.IsUnspecified() || addr.IsUnspecified() || oa.Unmap() == addr.Unmap() {
			return true
		}
	}
	return false
}

func (n *NetConfig) removeListener(s *socket) {
	port := s.local.ap.Port()
	ls := n.listeners[port]
	for i, o := range ls {
		if o == s {
			ls = append(ls[:i:i], ls[i+1:]...)
			break
		}
	}
	if len(ls) == 0 {
		delete(n.listeners, port)
	} else {
		n.listeners[port] = ls
	}
}

// findListener picks the listener that accepts a connection to dst.
func (n *NetConfig) findListener(dst netip.AddrPort) *socket {
	n.mu.Lock()
	defer n.mu.Unlock()
	want := dst.Addr().Unmap()
	var fallback *socket
	for _, l := range n.listeners[dst.Port()] {
		la := l.local.ap.Addr()
		if !la.IsUnspecified() && la.Unmap() != want && !(la.IsLoopback() && want.IsLoopback()) {
			continue
		}
		if want.Is4() == (l.family == AF_INET) {
			return l
		}
		if l.family == AF_INET6 && !l.v6only() {
			fallback = l
		} else if fallback == nil {
			fallback = l
		}
	}
	return fallback
}
'''
open(p, 'w', encoding='utf-8').write(s)
print("ok")
