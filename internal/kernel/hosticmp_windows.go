package kernel

import (
	"net/netip"
	"syscall"
	"unsafe"
)

// hostEcho sends an ICMP echo request from the host and waits for what
// comes back, through IcmpSendEcho, which needs no privilege; its status
// tells the TTL running out or the destination unreachable, and Address
// whom from. IPv4 only for now.
var (
	iphlpapi        = syscall.NewLazyDLL("iphlpapi.dll")
	icmpCreateFile  = iphlpapi.NewProc("IcmpCreateFile")
	icmpCloseHandle = iphlpapi.NewProc("IcmpCloseHandle")
	icmpSendEcho    = iphlpapi.NewProc("IcmpSendEcho")
)

// IP_STATUS values.
const (
	ipDestNetUnreachable  = 11002
	ipDestHostUnreachable = 11003
	ipDestPortUnreachable = 11005
	ipTTLExpiredTransit   = 11013
)

func hostEcho(p echoProbe) echoResult {
	if !p.dst.Is4() {
		return echoResult{}
	}
	h, _, _ := icmpCreateFile.Call()
	if h == 0 || h == ^uintptr(0) {
		return echoResult{}
	}
	defer icmpCloseHandle.Call(h)
	a := p.dst.As4()
	addr := uint32(a[0]) | uint32(a[1])<<8 | uint32(a[2])<<16 | uint32(a[3])<<24
	// IP_OPTION_INFORMATION: Ttl, Tos, Flags, OptionsSize, OptionsData.
	var opts [16]byte
	opts[0] = 128
	if p.ttl > 0 {
		opts[0] = byte(p.ttl)
	}
	// ICMP_ECHO_REPLY (40 bytes on 64-bit), the data, and room for an ICMP
	// error message.
	buf := make([]byte, 40+len(p.data)+8+64)
	var req unsafe.Pointer
	if len(p.data) > 0 {
		req = unsafe.Pointer(&p.data[0])
	}
	n, _, _ := icmpSendEcho.Call(h, uintptr(addr), uintptr(req), uintptr(len(p.data)), uintptr(unsafe.Pointer(&opts[0])),
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(p.timeout.Milliseconds()))
	if n == 0 {
		return echoResult{}
	}
	f := *(*[4]byte)(unsafe.Pointer(&buf[0]))
	from := netip.AddrFrom4(f)
	switch status := *(*uint32)(unsafe.Pointer(&buf[4])); status {
	case 0: // IP_SUCCESS
	case ipTTLExpiredTransit:
		return echoResult{kind: echoTimeExceeded, from: from}
	case ipDestNetUnreachable:
		return echoResult{kind: echoUnreachable, from: from, code: 0}
	case ipDestHostUnreachable:
		return echoResult{kind: echoUnreachable, from: from, code: 1}
	case ipDestPortUnreachable:
		return echoResult{kind: echoUnreachable, from: from, code: 3}
	default:
		return echoResult{}
	}
	size := *(*uint16)(unsafe.Pointer(&buf[12]))
	data := *(*unsafe.Pointer)(unsafe.Pointer(&buf[16])) // into buf
	r := echoResult{kind: echoReply, from: from, ttl: int(buf[24])}
	if size > 0 && data != nil {
		r.data = append([]byte(nil), unsafe.Slice((*byte)(data), size)...)
	}
	return r
}
