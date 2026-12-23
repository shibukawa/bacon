package kernel

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// hostEcho sends an ICMP echo request from the host and waits for what
// comes back. macOS's unprivileged ICMP sockets get the reply, and the time
// exceeded and unreachable messages about the request too: they carry the
// request's header, which tells them apart by sequence number.
func hostEcho(p echoProbe) echoResult {
	v4 := p.dst.Is4()
	network, typ, proto := "udp4", icmp.Type(ipv4.ICMPTypeEcho), 1
	if !v4 {
		network, typ, proto = "udp6", ipv6.ICMPTypeEchoRequest, 58
	}
	c, err := icmp.ListenPacket(network, "")
	if err != nil {
		return echoResult{}
	}
	defer c.Close()
	ttl := 64
	if pc := c.IPv4PacketConn(); pc != nil {
		pc.SetControlMessage(ipv4.FlagTTL, true)
		if p.ttl > 0 {
			pc.SetTTL(p.ttl)
		}
	} else if pc := c.IPv6PacketConn(); pc != nil {
		pc.SetControlMessage(ipv6.FlagHopLimit, true)
		if p.ttl > 0 {
			pc.SetHopLimit(p.ttl)
		}
	}
	msg, err := (&icmp.Message{Type: typ, Body: &icmp.Echo{ID: int(p.id), Seq: int(p.seq), Data: p.data}}).Marshal(nil)
	if err != nil {
		return echoResult{}
	}
	if _, err := c.WriteTo(msg, &net.UDPAddr{IP: p.dst.AsSlice(), Zone: p.dst.Zone()}); err != nil {
		return echoResult{}
	}
	c.SetReadDeadline(time.Now().Add(p.timeout))
	buf := make([]byte, 65536)
	for {
		var n int
		var from net.Addr
		if pc := c.IPv4PacketConn(); pc != nil {
			var cm *ipv4.ControlMessage
			n, cm, from, err = pc.ReadFrom(buf)
			if cm != nil && cm.TTL > 0 {
				ttl = cm.TTL
			}
		} else if pc := c.IPv6PacketConn(); pc != nil {
			var cm *ipv6.ControlMessage
			n, cm, from, err = pc.ReadFrom(buf)
			if cm != nil && cm.HopLimit > 0 {
				ttl = cm.HopLimit
			}
		} else {
			n, from, err = c.ReadFrom(buf)
		}
		if err != nil {
			return echoResult{}
		}
		src := addrOf(from)
		m, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil {
			continue
		}
		switch b := m.Body.(type) {
		case *icmp.Echo:
			if b.Seq == int(p.seq) && bytes.Equal(b.Data, p.data) {
				return echoResult{kind: echoReply, from: src, data: b.Data, ttl: ttl}
			}
		case *icmp.TimeExceeded:
			if aboutEcho(b.Data, v4, p.seq) {
				return echoResult{kind: echoTimeExceeded, from: src}
			}
		case *icmp.DstUnreach:
			if aboutEcho(b.Data, v4, p.seq) {
				code := byte(m.Code)
				if !v4 {
					code = v4Code(code)
				}
				return echoResult{kind: echoUnreachable, from: src, code: code}
			}
		}
	}
}

// aboutEcho reports whether the original packet of an ICMP error (its IP
// header and the start of its ICMP message) was our echo request seq.
func aboutEcho(orig []byte, v4 bool, seq uint16) bool {
	hl := 40
	if v4 {
		if len(orig) < 20 {
			return false
		}
		hl = int(orig[0]&0xf) * 4
	}
	return len(orig) >= hl+8 && binary.BigEndian.Uint16(orig[hl+6:]) == seq
}

func addrOf(a net.Addr) netip.Addr {
	switch a := a.(type) {
	case *net.UDPAddr:
		ip, _ := netip.AddrFromSlice(a.IP)
		return ip.Unmap()
	case *net.IPAddr:
		ip, _ := netip.AddrFromSlice(a.IP)
		return ip.Unmap()
	}
	return netip.Addr{}
}
