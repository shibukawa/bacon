package kernel

import (
	"encoding/binary"
	"net/netip"
	"testing"

	. "github.com/shibukawa/bacon/internal/linux"
)

// dhcpMsg is a client's DHCP message of type typ in IPv4 and UDP, as
// Android's DhcpClient sends it on a packet socket; requested is option 50.
func dhcpMsg(typ byte, requested []byte) []byte {
	b := make([]byte, 240)
	b[0], b[1], b[2] = 1, 1, 6
	copy(b[4:8], []byte{1, 2, 3, 4})
	copy(b[28:34], []byte{0x02, 0x42, 10, 89, 0, 2})
	copy(b[236:], dhcpMagic)
	b = append(b, 53, 1, typ)
	if requested != nil {
		b = append(append(b, 50, 4), requested...)
	}
	b = append(b, 255)
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:], 68)
	binary.BigEndian.PutUint16(udp[2:], 67)
	ip := make([]byte, 20)
	ip[0], ip[9] = 0x45, 17
	return append(append(ip, udp...), b...)
}

// TestDHCPLease asks for a lease: the container's address comes with its
// gateway as router and DNS server (which then forwards), for ever; another
// address than the container's is refused.
func TestDHCPLease(t *testing.T) {
	k := &Kernel{Android: true, Net: NewNetConfig()}
	r := k.dhcpAnswer(2, dhcpMsg(dhcpDiscover, nil))
	if r == nil {
		t.Fatal("no offer")
	}
	if ipChecksum(r[:20]) != 0 {
		t.Error("bad IP checksum")
	}
	m := r[28:]
	if got := netip.AddrFrom4([4]byte(m[16:20])); got != netip.MustParseAddr("10.89.0.2") {
		t.Errorf("yiaddr %v", got)
	}
	opts := dhcpOptions(m[240:])
	gw := netip.MustParseAddr("10.89.255.254")
	if opts[53][0] != dhcpOffer || netip.AddrFrom4([4]byte(opts[3])) != gw || netip.AddrFrom4([4]byte(opts[6])) != gw {
		t.Errorf("options %v", opts)
	}
	if binary.BigEndian.Uint32(opts[51]) != 0xffffffff || binary.BigEndian.Uint32(opts[1]) != 0xffff0000 {
		t.Errorf("lease %x, mask %x", opts[51], opts[1])
	}
	if !k.Net.isDNS(netip.AddrPortFrom(gw, 53)) {
		t.Error("the gateway does not take DNS queries")
	}
	if r := k.dhcpAnswer(2, dhcpMsg(dhcpRequest, []byte{10, 89, 0, 2})); r == nil || dhcpOptions(r[28+240:])[53][0] != dhcpAck {
		t.Error("request of the address offered: no ACK")
	}
	if r := k.dhcpAnswer(2, dhcpMsg(dhcpRequest, []byte{10, 89, 0, 9})); r == nil || dhcpOptions(r[28+240:])[53][0] != dhcpNak {
		t.Error("request of another address: no NAK")
	}
}

// TestRtnlAddresses adds and removes an address over rtnetlink: a socket
// that listens to the group hears both, the request is acknowledged, and
// the interface shows it.
func TestRtnlAddresses(t *testing.T) {
	k := &Kernel{Android: true, Net: NewNetConfig(), procs: map[int]*Process{}}
	c := rootCreds()
	c.effective = allCaps // netd's: CAP_NET_ADMIN
	th := &Thread{P: &Process{k: k, FDs: NewFDTable(), Creds: c}}
	listener := &netlinkSock{k: k}
	listener.groups.Store(1 << (rtnlgrpIPv4IfAddr - 1))
	k.rtnl().subscribe(listener)
	nl := &netlinkSock{k: k, pid: 7}

	addr := func(typ uint16, a [4]byte) []byte {
		p := []byte{AF_INET, 24, 0, 0, 2, 0, 0, 0}
		p = append(p, rtattr(2, a[:])...)
		return nlmsg(typ, nlmFRequest|nlmFAck, 9, 7, p)
	}
	for _, typ := range []uint16{rtmNewAddr, rtmDelAddr} {
		out := nl.rtnlRequest(th, addr(typ, [4]byte{192, 168, 5, 2}))
		if binary.LittleEndian.Uint16(out[4:]) != nlmsgError || binary.LittleEndian.Uint32(out[16:]) != 0 {
			t.Fatalf("type %d: answer %x", typ, out)
		}
		if len(listener.resp) != 1 || binary.LittleEndian.Uint16(listener.resp[0][4:]) != typ {
			t.Fatalf("type %d: heard %d messages", typ, len(listener.resp))
		}
		listener.resp = nil
		has := false
		for _, a := range k.rtnl().addrs {
			has = has || a.p == netip.MustParsePrefix("192.168.5.2/24")
		}
		if has != (typ == rtmNewAddr) {
			t.Errorf("type %d: address there: %v", typ, has)
		}
	}
	if out := nl.rtnlRequest(th, addr(rtmDelAddr, [4]byte{192, 168, 5, 2})); int32(binary.LittleEndian.Uint32(out[16:])) != -int32(EADDRNOTAVAIL) {
		t.Errorf("removing it again: %x", out)
	}
}
