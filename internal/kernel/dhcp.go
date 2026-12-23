package kernel

// A DHCP server on Android's link (see packet.go). It leases the
// container's own address on eth0 for ever, with the gateway of its network
// as router and as DNS server, whose queries the kernel forwards (LinkDNS)
// as it does those to 127.0.0.11.

import (
	"bytes"
	"encoding/binary"
	"net/netip"
)

// gatewayMAC is the hardware address the gateway's frames come from.
var gatewayMAC = [6]byte{0x02, 0x42, 0x0a, 0x00, 0x00, 0x01}

const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6
	dhcpInform   = 8
)

var dhcpMagic = []byte{99, 130, 83, 99}

// dhcpLease is what eth0 (index) gets: its address, prefix and gateway.
func (k *Kernel) dhcpLease(index uint32) (addr netip.Prefix, gw netip.Addr, ok bool) {
	n := k.net()
	for _, i := range k.netInterfaces() {
		if i.index != index || i.name == "lo" || !i.addr.Is4() {
			continue
		}
		addr = netip.PrefixFrom(i.addr, int(i.prefix))
		gw = i.gateway
		if !gw.IsValid() {
			gw = n.Gateway
		}
		if !gw.Is4() || !addr.Masked().Contains(gw) || gw == i.addr {
			// The first address of the subnet that is not the container's.
			a := addr.Masked().Addr().Next()
			if a == i.addr {
				a = a.Next()
			}
			gw = a
		}
		return addr, gw, true
	}
	return netip.Prefix{}, netip.Addr{}, false
}

// dhcpAnswer answers an IPv4 packet that a program sent on interface index
// if it is a DHCP request to the server's port; nil otherwise.
func (k *Kernel) dhcpAnswer(index uint32, ip []byte) []byte {
	be := binary.BigEndian
	if len(ip) < 20 || ip[0]>>4 != 4 || ip[9] != 17 {
		return nil
	}
	ihl := int(ip[0]&0xf) * 4
	if len(ip) < ihl+8+240 || be.Uint16(ip[ihl+2:]) != 67 {
		return nil
	}
	req := ip[ihl+8:]
	if req[0] != 1 || !bytes.Equal(req[236:240], dhcpMagic) {
		return nil
	}
	opts := dhcpOptions(req[240:])
	typ := byte(0)
	if t := opts[53]; len(t) == 1 {
		typ = t[0]
	}
	lease, gw, ok := k.dhcpLease(index)
	if !ok {
		return nil
	}
	n := k.net()
	n.mu.Lock()
	n.LinkDNS = gw
	n.mu.Unlock()
	addr := lease.Addr().As4()
	var reply byte
	switch typ {
	case dhcpDiscover:
		reply = dhcpOffer
		if _, rapid := opts[80]; rapid {
			reply = dhcpAck // rapid commit: the lease at once
		}
	case dhcpRequest:
		want := opts[50] // requested address, else ciaddr (renewing)
		if want == nil {
			want = req[12:16]
		}
		reply = dhcpAck
		if !bytes.Equal(want, addr[:]) {
			reply = dhcpNak
		}
	case dhcpInform:
		reply = dhcpAck
	default:
		return nil // release, decline
	}

	b := make([]byte, 240)
	b[0], b[1], b[2] = 2, req[1], req[2] // BOOTREPLY, htype, hlen
	copy(b[4:8], req[4:8])               // xid
	copy(b[10:12], req[10:12])           // flags
	copy(b[12:16], req[12:16])           // ciaddr
	if reply != dhcpNak && typ != dhcpInform {
		copy(b[16:20], addr[:]) // yiaddr
	}
	g := gw.As4()
	copy(b[20:24], g[:])       // siaddr
	copy(b[28:44], req[28:44]) // chaddr
	copy(b[236:], dhcpMagic)
	opt := func(code byte, v ...byte) { b = append(append(b, code, byte(len(v))), v...) }
	opt(53, reply)
	opt(54, g[:]...) // server identifier
	if reply != dhcpNak {
		mask := binary.BigEndian.AppendUint32(nil, ^uint32(0)<<(32-lease.Bits()))
		if typ != dhcpInform {
			opt(51, 0xff, 0xff, 0xff, 0xff) // lease time: infinite
		}
		opt(1, mask...)
		opt(3, g[:]...)     // router
		opt(6, g[:]...)     // DNS server
		opt(26, 0x05, 0xdc) // MTU 1500
		if reply == dhcpAck && typ == dhcpDiscover {
			opt(80) // rapid commit
		}
	}
	b = append(b, 255)
	for len(b) < 300 {
		b = append(b, 0) // BOOTP's minimum
	}

	// UDP from the server's port to the client's, in IPv4: to the address
	// leased unless the client asked for broadcast or has none yet.
	dst := [4]byte{255, 255, 255, 255}
	if req[10]&0x80 == 0 && reply != dhcpNak && typ != dhcpDiscover {
		dst = addr
	}
	udp := make([]byte, 8, 8+len(b))
	be.PutUint16(udp[0:], 67)
	be.PutUint16(udp[2:], 68)
	be.PutUint16(udp[4:], uint16(8+len(b)))
	udp = append(udp, b...)
	pkt := make([]byte, 20, 20+len(udp))
	pkt[0], pkt[8], pkt[9] = 0x45, 64, 17
	be.PutUint16(pkt[2:], uint16(20+len(udp)))
	copy(pkt[12:16], g[:])
	copy(pkt[16:20], dst[:])
	be.PutUint16(pkt[10:], ipChecksum(pkt))
	return append(pkt, udp...)
}

// dhcpOptions parses DHCP options (pads and the end included).
func dhcpOptions(b []byte) map[byte][]byte {
	m := map[byte][]byte{}
	for len(b) > 0 {
		c := b[0]
		if c == 0 {
			b = b[1:]
			continue
		}
		if c == 255 || len(b) < 2 || len(b) < 2+int(b[1]) {
			break
		}
		m[c] = b[2 : 2+int(b[1])]
		b = b[2+int(b[1]):]
	}
	return m
}

func ipChecksum(h []byte) uint16 {
	var s uint32
	for i := 0; i+1 < len(h); i += 2 {
		s += uint32(binary.BigEndian.Uint16(h[i:]))
	}
	for s > 0xffff {
		s = s&0xffff + s>>16
	}
	return ^uint16(s)
}
