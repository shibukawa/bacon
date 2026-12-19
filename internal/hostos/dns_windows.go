//go:build windows

package hostos

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// readDNS reads the DNS servers and suffixes of the network adapters that
// are up, those with a default gateway and the lowest metric first, and the
// domains of the Name Resolution Policy Table (VPNs and DirectAccess put
// theirs there).
func readDNS() DNS {
	var d DNS
	type adapter struct {
		servers []netip.AddrPort
		gateway bool
		metric  uint32
	}
	var adapters []adapter
	size := uint32(16 << 10)
	for range 3 {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC,
			windows.GAA_FLAG_SKIP_ANYCAST|windows.GAA_FLAG_SKIP_MULTICAST|windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, first, &size)
		if errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			continue
		}
		if err != nil {
			break
		}
		for a := first; a != nil; a = a.Next {
			if a.OperStatus != windows.IfOperStatusUp || a.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
				continue
			}
			var ad adapter
			for s := a.FirstDnsServerAddress; s != nil; s = s.Next {
				ip, ok := netip.AddrFromSlice(s.Address.IP())
				// fec0:0:0:ffff::1-3 are the placeholders of IPv6 without a
				// DNS server.
				if !ok || ip.Unmap().IsUnspecified() || isSiteLocal(ip) {
					continue
				}
				ad.servers = append(ad.servers, netip.AddrPortFrom(ip.Unmap(), 53))
			}
			ad.gateway = a.FirstGatewayAddress != nil
			ad.metric = a.Ipv4Metric
			if len(ad.servers) > 0 {
				adapters = append(adapters, ad)
			}
			if s := windows.UTF16PtrToString(a.DnsSuffix); s != "" {
				d.Search = append(d.Search, s)
			}
		}
		break
	}
	slices.SortStableFunc(adapters, func(a, b adapter) int {
		if a.gateway != b.gateway {
			if a.gateway {
				return -1
			}
			return 1
		}
		return int(a.metric) - int(b.metric)
	})
	for _, a := range adapters {
		d.Servers = append(d.Servers, a.servers...)
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters`, registry.QUERY_VALUE); err == nil {
		if s, _, err := k.GetStringValue("SearchList"); err == nil && s != "" {
			d.Search = append(strings.Split(s, ","), d.Search...)
		}
		k.Close()
	}
	d.Domains = nrptDomains()
	return d
}

func isSiteLocal(a netip.Addr) bool {
	return a.Is6() && !a.Is4In6() && a.As16()[0] == 0xfe && a.As16()[1]&0xc0 == 0xc0
}

// nrptDomains reads the rules of the Name Resolution Policy Table that send
// a domain to other servers: those of group policy if there are any (they
// replace the local ones), else the local ones.
func nrptDomains() []DomainDNS {
	for _, key := range []string{
		`SOFTWARE\Policies\Microsoft\Windows NT\DNSClient\DnsPolicyConfig`,
		`SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig`,
	} {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, key, registry.ENUMERATE_SUB_KEYS)
		if err != nil {
			continue
		}
		ids, _ := k.ReadSubKeyNames(-1)
		var out []DomainDNS
		for _, id := range ids {
			rule, err := registry.OpenKey(k, id, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			spaces, _, _ := rule.GetStringsValue("Name")
			list, _, _ := rule.GetStringValue("GenericDNSServers")
			rule.Close()
			var servers []netip.AddrPort
			for _, s := range strings.Split(list, ";") {
				if a, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil {
					servers = append(servers, netip.AddrPortFrom(a, 53))
				}
			}
			for _, ns := range spaces {
				// ".corp.example" is the names below; "corp.example" the
				// name itself, which the domain covers too.
				out = append(out, DomainDNS{Domain: strings.TrimPrefix(ns, "."), Servers: servers})
			}
		}
		k.Close()
		if len(ids) > 0 {
			return out
		}
	}
	return nil
}
