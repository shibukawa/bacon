package container

import (
	"net/netip"
	"testing"

	"github.com/shibukawa/bacon/internal/hostos"
)

func TestResolvConf(t *testing.T) {
	host := hostos.DNS{
		Servers: []netip.AddrPort{
			netip.MustParseAddrPort("127.0.0.53:53"), netip.MustParseAddrPort("192.168.1.1:53"),
			netip.MustParseAddrPort("10.1.1.1:5353"), netip.MustParseAddrPort("[2001:db8::1]:53"),
		},
		Search: []string{"corp.example"},
	}
	for _, c := range []struct {
		name         string
		onNetwork    bool
		dns          []netip.Addr
		search, opts []string
		host         hostos.DNS
		want         string
	}{
		{"network", true, nil, nil, nil, host, "nameserver 127.0.0.11\nsearch corp.example\n"},
		{"network, own search", true, nil, []string{"a.example"}, []string{"ndots:2"}, host, "nameserver 127.0.0.11\nsearch a.example\noptions ndots:2\n"},
		{"--dns", false, []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil, nil, host, "nameserver 9.9.9.9\nsearch corp.example\n"},
		{"host servers", false, nil, nil, nil, host, "nameserver 192.168.1.1\nnameserver 2001:db8::1\nsearch corp.example\n"},
		{"only loopback on the host", false, nil, nil, nil, hostos.DNS{Servers: host.Servers[:1]}, "nameserver 8.8.8.8\nnameserver 1.1.1.1\n"},
	} {
		if got := resolvConf(c.onNetwork, c.dns, c.search, c.opts, c.host); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
}
