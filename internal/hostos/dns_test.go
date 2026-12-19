package hostos

import (
	"net/netip"
	"slices"
	"testing"
)

func TestParseResolvConf(t *testing.T) {
	d := parseResolvConf([]byte("# comment\nnameserver 127.0.0.53\nnameserver ::1 # x\nnameserver bad\nsearch a.example b.example\noptions edns0\n"))
	want := []netip.AddrPort{netip.MustParseAddrPort("127.0.0.53:53"), netip.MustParseAddrPort("[::1]:53")}
	if !slices.Equal(d.Servers, want) || !slices.Equal(d.Search, []string{"a.example", "b.example"}) {
		t.Errorf("got %+v", d)
	}
}

func TestDNSFor(t *testing.T) {
	gen := []netip.AddrPort{netip.MustParseAddrPort("192.168.1.1:53")}
	ts := []netip.AddrPort{netip.MustParseAddrPort("100.100.100.100:53")}
	dev := []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:53535")}
	d := tidyDNS(DNS{Servers: gen, Domains: []DomainDNS{
		{Domain: "ts.net.", Servers: ts},
		{Domain: "Tail1.TS.net", Servers: dev},
		{Domain: "empty.example"},
	}})
	for name, want := range map[string][]netip.AddrPort{
		"example.com":     gen,
		"":                gen,
		"host.ts.net":     ts,
		"ts.net.":         ts,
		"a.tail1.ts.net.": dev,
		"notts.net":       gen,
		"x.empty.example": gen,
	} {
		if got := d.For(name); !slices.Equal(got, want) {
			t.Errorf("For(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestHostDNS reads the settings of this machine; it only checks that they
// make sense, as they are whatever the machine has.
func TestHostDNS(t *testing.T) {
	d := HostDNS()
	t.Logf("servers %v, search %v", d.Servers, d.Search)
	for _, dd := range d.Domains {
		t.Logf("domain %s: %v", dd.Domain, dd.Servers)
		if dd.Domain == "" || len(dd.Servers) == 0 {
			t.Errorf("bad domain entry %+v", dd)
		}
	}
	for _, s := range d.Servers {
		if !s.IsValid() || s.Port() == 0 {
			t.Errorf("bad server %v", s)
		}
	}
}
