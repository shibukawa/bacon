//go:build darwin

package hostos

import (
	"encoding/binary"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// readDNS reads the resolvers of configd (dns_configuration_copy, what
// `scutil --dns` shows): /etc/resolv.conf has only the first of them, not
// the domains of a VPN or Tailscale, nor files in /etc/resolver. It falls
// back to /etc/resolv.conf.
func readDNS() DNS {
	if d, ok := readDNSConfig(); ok {
		return d
	}
	b, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return DNS{}
	}
	return parseResolvConf(b)
}

var dnsFuncs = sync.OnceValues(func() (copyFn, freeFn uintptr) {
	h, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return 0, 0
	}
	c, err1 := purego.Dlsym(h, "dns_configuration_copy")
	f, err2 := purego.Dlsym(h, "dns_configuration_free")
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	return c, f
})

// The structures of dnsinfo.h (configd), #pragma pack(4).
const (
	cfgNResolver = 0 // int32
	cfgResolver  = 4 // dns_resolver_t **

	resDomain      = 0  // char *
	resNNameserver = 8  // int32
	resNameserver  = 12 // struct sockaddr **
	resPort        = 20 // uint16, host order
	resNSearch     = 24 // int32
	resSearch      = 28 // char **
	resOptions     = 48 // char *
	resFlags       = 68 // uint32

	flagSupplemental = 0x4000 // DNS_RESOLVER_FLAGS_SUPPLEMENTAL
)

func readDNSConfig() (DNS, bool) {
	copyFn, freeFn := dnsFuncs()
	if copyFn == 0 {
		return DNS{}, false
	}
	r, _, _ := purego.SyscallN(copyFn)
	if r == 0 {
		return DNS{}, false
	}
	defer purego.SyscallN(freeFn, r)
	cfg := cptr(r)
	var d DNS
	var last []netip.AddrPort // of supplemental resolvers without a domain
	n := int(i32(cfg, cfgNResolver))
	list := ptr(cfg, cfgResolver)
	for i := range n {
		res := ptr(list, uintptr(8*i))
		if res == nil {
			continue
		}
		domain := cstr(ptr(res, resDomain))
		options := cstr(ptr(res, resOptions))
		port := binary.LittleEndian.Uint16(bytesAt(res, resPort, 2))
		if port == 0 {
			port = 53
		}
		var servers []netip.AddrPort
		ns := ptr(res, resNameserver)
		for j := range int(i32(res, resNNameserver)) {
			if a, ok := sockaddr(ptr(ns, uintptr(8*j))); ok {
				servers = append(servers, netip.AddrPortFrom(a, port))
			}
		}
		if strings.Contains(options, "mdns") {
			continue // Multicast DNS: nothing to forward to
		}
		if domain != "" {
			d.Domains = append(d.Domains, DomainDNS{Domain: domain, Servers: servers})
			continue
		}
		search := ptr(res, resSearch)
		for j := range int(i32(res, resNSearch)) {
			d.Search = append(d.Search, cstr(ptr(search, uintptr(8*j))))
		}
		if len(servers) == 0 {
			continue
		}
		if u32(res, resFlags)&flagSupplemental != 0 {
			// Supplemental resolvers without a domain bring search
			// domains; their servers are a last resort.
			last = append(last, servers...)
			continue
		}
		if d.Servers == nil {
			d.Servers = servers
		}
	}
	d.Servers = append(d.Servers, last...)
	return d, true
}

// sockaddr reads a struct sockaddr_in or sockaddr_in6 (BSD: sa_len first).
func sockaddr(p unsafe.Pointer) (netip.Addr, bool) {
	if p == nil {
		return netip.Addr{}, false
	}
	switch bytesAt(p, 1, 1)[0] {
	case 2: // AF_INET
		return netip.AddrFrom4([4]byte(bytesAt(p, 4, 4))), true
	case 30: // AF_INET6
		a := netip.AddrFrom16([16]byte(bytesAt(p, 8, 16)))
		if scope := binary.LittleEndian.Uint32(bytesAt(p, 24, 4)); scope != 0 && a.IsLinkLocalUnicast() {
			a = a.WithZone(strconv.FormatUint(uint64(scope), 10))
		}
		return a, true
	}
	return netip.Addr{}, false
}

// The structures are C memory with pointers at offsets that are not 8-byte
// aligned (pack(4)), so they are read as bytes.

func cptr(r uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&r)) }

func bytesAt(p unsafe.Pointer, off uintptr, n int) []byte {
	return unsafe.Slice((*byte)(unsafe.Add(p, off)), n)
}

func ptr(p unsafe.Pointer, off uintptr) unsafe.Pointer {
	if p == nil {
		return nil
	}
	return cptr(uintptr(binary.LittleEndian.Uint64(bytesAt(p, off, 8))))
}

func i32(p unsafe.Pointer, off uintptr) int32 {
	return int32(binary.LittleEndian.Uint32(bytesAt(p, off, 4)))
}

func u32(p unsafe.Pointer, off uintptr) uint32 { return binary.LittleEndian.Uint32(bytesAt(p, off, 4)) }

func cstr(p unsafe.Pointer) string {
	if p == nil {
		return ""
	}
	var b []byte
	for i := uintptr(0); i < 1024; i++ {
		c := *(*byte)(unsafe.Add(p, i))
		if c == 0 {
			break
		}
		b = append(b, c)
	}
	return string(b)
}
