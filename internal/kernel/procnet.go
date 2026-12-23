package kernel

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/shibukawa/bacon/internal/vfs"
)

// traffic counts what sockets exchange with the host and beyond. Sockets
// connected within the container are not included.
type traffic struct{ rxBytes, rxCount, txBytes, txCount atomic.Uint64 }

func (c *traffic) rx(n int) { c.rxBytes.Add(uint64(n)); c.rxCount.Add(1) }
func (c *traffic) tx(n int) { c.txBytes.Add(uint64(n)); c.txCount.Add(1) }

// procNet returns /proc/<pid>/net. All processes share one network.
func (k *Kernel) procNet() *vfs.Inode {
	return dirNode(func() map[string]*vfs.Inode {
		m := map[string]*vfs.Inode{
			"unix":  genText(k.unixText),
			"dev":   genText(k.netDevText),
			"route": genText(k.routeText),
			"arp": genText(func() string {
				return "IP address       HW type     Flags       HW address            Mask     Device\n"
			}),
			"if_inet6":  genText(func() string { return "" }),
			"sockstat":  genText(func() string { return k.sockstatText(AF_INET) }),
			"sockstat6": genText(func() string { return k.sockstatText(AF_INET6) }),
			"snmp":      genText(k.snmpText),
		}
		for name, f := range map[string][2]int{
			"tcp": {AF_INET, SOCK_STREAM}, "tcp6": {AF_INET6, SOCK_STREAM},
			"udp": {AF_INET, SOCK_DGRAM}, "udp6": {AF_INET6, SOCK_DGRAM},
			"raw": {AF_INET, SOCK_RAW}, "raw6": {AF_INET6, SOCK_RAW},
		} {
			m[name] = genText(func() string { return k.inetText(f[0], f[1]) })
		}
		return m
	})
}

// sockInfo is the state of a socket as /proc/net shows it.
type sockInfo struct {
	family, typ   int
	state         sockState
	local, remote sockAddr
	rx, tx        int
	peerGone      bool // the other side has closed
	shutWr        bool
	uid           uint32
	ino           uint64 // 0: not accepted yet
}

func (s *socket) info() (sockInfo, []*socket) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := sockInfo{
		family: s.family, typ: s.typ, state: s.state, local: s.local, remote: s.remote,
		tx: s.txLen, shutWr: s.shutWr, uid: s.cred[1], ino: s.ino.Load(),
	}
	if s.rx != nil {
		s.rx.mu.Lock()
		i.rx, i.peerGone = len(s.rx.data), s.rx.eof
		s.rx.mu.Unlock()
	}
	for _, d := range s.dgrams {
		i.rx += len(d.data)
	}
	if s.state == ssListening {
		i.rx = len(s.backlog)
	}
	return i, append([]*socket(nil), s.backlog...)
}

// sockets lists the sockets that processes have open, and the connections
// that wait to be accepted.
func (k *Kernel) sockets() []sockInfo {
	k.mu.Lock()
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	seen := map[*socket]bool{}
	var out []sockInfo
	var add func(s *socket)
	add = func(s *socket) {
		if seen[s] {
			return
		}
		seen[s] = true
		i, backlog := s.info()
		if i.state != ssClosed {
			out = append(out, i)
		}
		for _, b := range backlog {
			add(b)
		}
	}
	for _, p := range ps {
		for _, f := range p.FDs.List() {
			if s, ok := f.Ops.(*socket); ok {
				add(s)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := &out[i], &out[j]
		if (a.state == ssListening) != (b.state == ssListening) {
			return a.state == ssListening
		}
		return a.ino < b.ino
	})
	return out
}

// tcpState is the state number of include/net/tcp_states.h.
func (i *sockInfo) tcpState() int {
	switch i.state {
	case ssListening:
		return 10 // LISTEN
	case ssConnecting:
		return 2 // SYN_SENT
	case ssConnected:
		switch {
		case i.typ != SOCK_STREAM:
			return 1
		case i.peerGone && i.shutWr:
			return 9 // LAST_ACK
		case i.peerGone:
			return 8 // CLOSE_WAIT
		case i.shutWr:
			return 5 // FIN_WAIT2
		}
		return 1 // ESTABLISHED
	}
	return 7 // CLOSE
}

// hexAddr writes an address the way /proc/net does: 32-bit words in network
// order, read as numbers of the (little-endian) host.
func hexAddr(family int, ap netip.AddrPort) string {
	a := ap.Addr()
	var b []byte
	switch {
	case family == AF_INET6:
		a16 := [16]byte{}
		if a.IsValid() && !(a.Is4() && a.IsUnspecified()) {
			a16 = a.As16()
		}
		b = a16[:]
	default:
		a4 := [4]byte{}
		if a = a.Unmap(); a.Is4() {
			a4 = a.As4()
		}
		b = a4[:]
	}
	var sb strings.Builder
	for ; len(b) > 0; b = b[4:] {
		fmt.Fprintf(&sb, "%08X", binary.LittleEndian.Uint32(b))
	}
	fmt.Fprintf(&sb, ":%04X", ap.Port())
	return sb.String()
}

// inetText is /proc/net/{tcp,udp,raw}[6].
func (k *Kernel) inetText(family, typ int) string {
	var sb strings.Builder
	tcp := typ == SOCK_STREAM
	pad := ""
	if family == AF_INET6 {
		pad = strings.Repeat(" ", 24)
	}
	fmt.Fprintf(&sb, "  sl  local_address %srem_address   %sst tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode", pad, pad)
	if !tcp {
		sb.WriteString(" ref pointer drops")
	}
	sb.WriteByte('\n')
	n := 0
	for _, i := range k.sockets() {
		if i.family != family || i.typ != typ {
			continue
		}
		st := i.tcpState()
		if st == 7 && (tcp || !i.local.ap.IsValid()) {
			continue // Linux lists only sockets in its hash tables
		}
		fmt.Fprintf(&sb, "%4d: %s %s %02X %08X:%08X 00:00000000 00000000 %5d        0 %d 2 0000000000000000",
			n, hexAddr(family, i.local.ap), hexAddr(family, i.remote.ap), st, i.tx, i.rx, i.uid, i.ino)
		if tcp {
			sb.WriteString(" 20 4 0 10 -1\n")
		} else {
			sb.WriteString(" 0\n")
		}
		n++
	}
	return sb.String()
}

// unixText is /proc/net/unix.
func (k *Kernel) unixText() string {
	var sb strings.Builder
	sb.WriteString("Num       RefCount Protocol Flags    Type St Inode Path\n")
	for _, i := range k.sockets() {
		if i.family != AF_UNIX {
			continue
		}
		ref, flags, st := 2, 0, 1 // SS_UNCONNECTED
		switch i.state {
		case ssListening:
			flags = 0x10000 // __SO_ACCEPTCON
		case ssConnecting:
			st = 2
		case ssConnected:
			ref, st = 3, 3
		}
		fmt.Fprintf(&sb, "0000000000000000: %08X 00000000 %08X %04X %02X %5d", ref, flags, i.typ, st, i.ino)
		if i.local.path != "" {
			sb.WriteString(" " + strings.ReplaceAll(i.local.path, "\x00", "@"))
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// netDevText is /proc/net/dev. Windows carries the traffic, so the packets
// are those the sockets were read and written in, not those on the wire.
func (k *Kernel) netDevText() string {
	var sb strings.Builder
	sb.WriteString("Inter-|   Receive                                                |  Transmit\n" +
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n")
	for _, i := range k.interfaces() {
		var rx, rxn, tx, txn uint64
		if i.name != "lo" {
			c := &k.traffic
			rx, rxn, tx, txn = c.rxBytes.Load(), c.rxCount.Load(), c.txBytes.Load(), c.txCount.Load()
		}
		fmt.Fprintf(&sb, "%6s: %7d %7d    0    0    0     0          0         0 %8d %7d    0    0    0     0       0          0\n",
			i.name, rx, rxn, tx, txn)
	}
	return sb.String()
}

// routeText is /proc/net/route.
func (k *Kernel) routeText() string {
	var sb strings.Builder
	sb.WriteString("Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n")
	word := func(a netip.Addr) uint32 {
		b := a.Unmap().As4()
		return binary.LittleEndian.Uint32(b[:])
	}
	n := k.net()
	for _, i := range k.interfaces() {
		if i.name == "lo" || !i.addr.Is4() {
			continue
		}
		gw := n.Gateway
		if i.gateway.IsValid() {
			gw = i.gateway
		}
		if i.name == "eth0" && !n.Isolated && gw.Unmap().Is4() {
			fmt.Fprintf(&sb, "%s\t00000000\t%08X\t0003\t0\t0\t0\t00000000\t0\t0\t0\n", i.name, word(gw))
		}
		var mask [4]byte
		binary.BigEndian.PutUint32(mask[:], ^uint32(0)<<(32-i.prefix))
		dst := netip.PrefixFrom(i.addr, int(i.prefix)).Masked().Addr()
		fmt.Fprintf(&sb, "%s\t%08X\t00000000\t0001\t0\t0\t0\t%08X\t0\t0\t0\n", i.name, word(dst), binary.LittleEndian.Uint32(mask[:]))
	}
	return sb.String()
}

// sockstatText is /proc/net/sockstat (and sockstat6): the sockets in use.
func (k *Kernel) sockstatText(family int) string {
	var all, tcp, udp, alloc int // alloc: TCP sockets of both families
	for _, i := range k.sockets() {
		all++
		if i.typ == SOCK_STREAM && i.family != AF_UNIX {
			alloc++
		}
		if i.family != family {
			continue
		}
		switch i.typ {
		case SOCK_STREAM:
			tcp++
		case SOCK_DGRAM:
			udp++
		}
	}
	if family == AF_INET6 {
		return fmt.Sprintf("TCP6: inuse %d\nUDP6: inuse %d\nUDPLITE6: inuse 0\nRAW6: inuse 0\nFRAG6: inuse 0 memory 0\n", tcp, udp)
	}
	return fmt.Sprintf("sockets: used %d\nTCP: inuse %d orphan 0 tw 0 alloc %d mem 0\nUDP: inuse %d mem 0\nUDPLITE: inuse 0\nRAW: inuse 0\nFRAG: inuse 0 memory 0\n", all, tcp, alloc, udp)
}

// snmpText is /proc/net/snmp: the counters of the protocols, zero but for
// the TCP connections established, which the sockets tell.
func (k *Kernel) snmpText() string {
	estab := 0
	for _, i := range k.sockets() {
		if i.typ == SOCK_STREAM && i.family != AF_UNIX && i.tcpState() == 1 {
			estab++
		}
	}
	zeros := func(n int) string { return strings.TrimSpace(strings.Repeat(" 0", n)) }
	return "Ip: Forwarding DefaultTTL InReceives InHdrErrors InAddrErrors ForwDatagrams InUnknownProtos InDiscards InDelivers OutRequests OutDiscards OutNoRoutes ReasmTimeout ReasmReqds ReasmOKs ReasmFails FragOKs FragFails FragCreates OutTransmits\n" +
		"Ip: 2 64 " + zeros(18) + "\n" +
		"Icmp: InMsgs InErrors InCsumErrors InDestUnreachs InTimeExcds InParmProbs InSrcQuenchs InRedirects InEchos InEchoReps InTimestamps InTimestampReps InAddrMasks InAddrMaskReps OutMsgs OutErrors OutRateLimitGlobal OutRateLimitHost OutDestUnreachs OutTimeExcds OutParmProbs OutSrcQuenchs OutRedirects OutEchos OutEchoReps OutTimestamps OutTimestampReps OutAddrMasks OutAddrMaskReps\n" +
		"Icmp: " + zeros(29) + "\n" +
		"Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\n" +
		fmt.Sprintf("Tcp: 1 200 120000 -1 0 0 0 0 %d 0 0 0 0 0 0\n", estab) +
		"Udp: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors\n" +
		"Udp: " + zeros(9) + "\n" +
		"UdpLite: InDatagrams NoPorts InErrors OutDatagrams RcvbufErrors SndbufErrors InCsumErrors IgnoredMulti MemErrors\n" +
		"UdpLite: " + zeros(9) + "\n"
}
