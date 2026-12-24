package kernel

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
)

// TestICMPEchoHere pings the container's own address and the gateway from a
// ping socket and from a raw one: the kernel answers them itself, as the
// host would not. The ping socket's replies carry its own identifier and no
// IP header; the raw socket's keep the guest's identifier, with an IPv4
// header.
func TestICMPEchoHere(t *testing.T) {
	k := &Kernel{Net: NewNetConfig()}
	for _, raw := range []bool{false, true} {
		for _, dst := range []string{"10.89.0.2", "10.89.255.254", "127.0.0.1"} {
			s := &icmpSock{k: k, family: AF_INET, raw: raw}
			msg := []byte{8, 0, 0, 0, 0x12, 0x34, 0, 7, 'p', 'i', 'n', 'g'}
			if r := s.send(nil, msg, netip.MustParseAddr(dst)); r != uint64(len(msg)) {
				t.Fatalf("send: %d", int64(r))
			}
			var p icmpPacket
			for end := time.Now().Add(5 * time.Second); ; {
				s.mu.Lock()
				if len(s.rx) > 0 {
					p = s.rx[0]
				}
				s.mu.Unlock()
				if p.data != nil || time.Now().After(end) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			m := p.data
			if raw {
				if len(m) < 20 || m[0] != 0x45 || m[8] != 64 || ipChecksum(m[:20]) != 0 {
					t.Fatalf("raw, %s: header %x", dst, m)
				}
				m = m[20:]
			}
			id := uint16(0x1234)
			if !raw {
				id = s.id
			}
			if len(m) != len(msg) || m[0] != 0 || binary.BigEndian.Uint16(m[4:]) != id || m[7] != 7 || !bytes.Equal(m[8:], msg[8:]) || ipChecksum(m) != 0 {
				t.Errorf("raw %v, %s: reply %x", raw, dst, m)
			}
		}
	}
}

// TestICMPErrors passes on a time exceeded from a router about a ping: the
// ping socket, which asked for errors, queues it (errno, ICMP type, the
// router) and its next receive reports it; a raw ICMP socket reads the
// error as it came, with the original header inside.
func TestICMPErrors(t *testing.T) {
	k := &Kernel{Net: NewNetConfig()}
	ping := &icmpSock{k: k, family: AF_INET, recvErr: true}
	raw := &icmpSock{k: k, family: AF_INET, raw: true}
	k.icmpRaw = map[*icmpSock]struct{}{raw: {}}
	dst, router := netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("192.168.1.1")
	orig := []byte{8, 0, 0, 0, 0x12, 0x34, 0, 7, 'x'}
	ping.icmpError(dst, orig, echoResult{kind: echoTimeExceeded, from: router})

	if len(ping.errq) != 1 {
		t.Fatalf("%d errors queued", len(ping.errq))
	}
	c := ping.errq[0].cmsg
	le := binary.LittleEndian
	if le.Uint32(c[8:]) != solIP || le.Uint32(c[12:]) != ipRecvErr {
		t.Errorf("control message %d/%d", le.Uint32(c[8:]), le.Uint32(c[12:]))
	}
	ee := c[16:]
	if Errno(le.Uint32(ee)) != EHOSTUNREACH || ee[4] != 2 || ee[5] != 11 || netip.AddrFrom4([4]byte(ee[16+4:16+8])) != router {
		t.Errorf("sock_extended_err %x", ee[:24])
	}
	if !bytes.Equal(ping.errq[0].data, orig) {
		t.Errorf("data %x", ping.errq[0].data)
	}
	if _, err := ping.next(nil, false, true); err != EHOSTUNREACH {
		t.Errorf("next receive: %v, want EHOSTUNREACH", err)
	}

	if len(raw.rx) != 1 {
		t.Fatalf("raw socket: %d packets", len(raw.rx))
	}
	p := raw.rx[0].data
	if netip.AddrFrom4([4]byte(p[12:16])) != router || p[20] != 11 || ipChecksum(p[20:]) != 0 {
		t.Errorf("raw: outer %x", p[:28])
	}
	inner := p[28:]
	if netip.AddrFrom4([4]byte(inner[16:20])) != dst || !bytes.Equal(inner[20:28], orig[:8]) {
		t.Errorf("raw: inner %x", inner)
	}
}
