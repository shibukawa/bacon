package hostos

import (
	"bufio"
	"bytes"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// DNS is how the host resolves names, which is what the DNS server of a
// container forwards to: the servers for names in general, those of domains
// that have their own (a VPN's, Tailscale's MagicDNS, a local resolver for a
// development domain), and the search domains.
type DNS struct {
	Servers []netip.AddrPort // for names outside every domain of Domains
	Domains []DomainDNS      // the longest domain first
	Search  []string
}

// DomainDNS are the servers of the names in Domain and below it.
type DomainDNS struct {
	Domain  string // lower case, without the dot at the end
	Servers []netip.AddrPort
}

// For returns the servers that answer for name: those of the longest domain
// that has it, or the general ones.
func (d DNS) For(name string) []netip.AddrPort {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if name != "" {
		for _, dd := range d.Domains {
			if name == dd.Domain || strings.HasSuffix(name, "."+dd.Domain) {
				return dd.Servers
			}
		}
	}
	return d.Servers
}

// dnsRefresh is how long the settings are used before they are read again:
// they change when the host changes networks or a VPN connects.
const dnsRefresh = 2 * time.Second

var dnsCache struct {
	mu sync.Mutex
	at time.Time
	d  DNS
}

// HostDNS returns the DNS settings of the host. It may be empty (nothing
// configured, or they cannot be read).
func HostDNS() DNS {
	dnsCache.mu.Lock()
	defer dnsCache.mu.Unlock()
	if now := time.Now(); dnsCache.at.IsZero() || now.Sub(dnsCache.at) > dnsRefresh {
		dnsCache.d = tidyDNS(readDNS())
		dnsCache.at = now
	}
	return dnsCache.d
}

// tidyDNS sorts the domains, the longest first, and drops repeated entries.
func tidyDNS(d DNS) DNS {
	for i := range d.Domains {
		d.Domains[i].Domain = strings.ToLower(strings.TrimSuffix(d.Domains[i].Domain, "."))
	}
	d.Domains = slices.DeleteFunc(d.Domains, func(dd DomainDNS) bool { return dd.Domain == "" || len(dd.Servers) == 0 })
	slices.SortStableFunc(d.Domains, func(a, b DomainDNS) int { return len(b.Domain) - len(a.Domain) })
	d.Domains = slices.CompactFunc(d.Domains, func(a, b DomainDNS) bool { return a.Domain == b.Domain })
	d.Servers = uniq(d.Servers)
	for i := range d.Search {
		d.Search[i] = strings.TrimSuffix(d.Search[i], ".")
	}
	d.Search = uniq(slices.DeleteFunc(d.Search, func(s string) bool { return s == "" }))
	return d
}

func uniq[T comparable](s []T) []T {
	var out []T
	for _, v := range s {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// parseResolvConf reads the servers and search domains of resolv.conf.
func parseResolvConf(b []byte) DNS {
	var d DNS
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line, _, _ = strings.Cut(line, ";")
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "nameserver":
			if a, err := netip.ParseAddr(f[1]); err == nil {
				d.Servers = append(d.Servers, netip.AddrPortFrom(a, 53))
			}
		case "search", "domain": // the last of them counts
			d.Search = append([]string(nil), f[1:]...)
		}
	}
	return d
}
