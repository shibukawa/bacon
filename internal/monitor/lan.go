package monitor

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/api"
)

// PortView is a published port in the overview. Reach has the addresses
// that other machines use for a port on all addresses of this machine, the
// most likely first.
type PortView struct {
	api.Port
	Reach []Reach `json:",omitempty"`
}

// Reach is an address of a port for other machines.
type Reach struct {
	Addr string // HOST:PORT
	Via  string // "Tailscale", or "" for the local network
}

// hostAddr is an address of this machine for others.
type hostAddr struct {
	ip  netip.Addr
	via string
}

var lan struct {
	sync.Mutex
	addrs []hostAddr
	at    time.Time
}

// tailscale has the addresses that Tailscale gives machines (CGNAT space).
var tailscale = netip.MustParsePrefix("100.64.0.0/10")

// lanAddrs returns the IPv4 addresses of this machine for others: those of
// Ethernet and Wi-Fi first, then of Tailscale, then others such as bridges of
// virtual machines. Other tunnels (VPNs) and link-local addresses are left
// out. They are read again every 10 seconds, as the machine may move.
func lanAddrs() []hostAddr {
	lan.Lock()
	defer lan.Unlock()
	if time.Since(lan.at) < 10*time.Second {
		return lan.addrs
	}
	lan.at = time.Now()
	lan.addrs = nil
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	type found struct {
		hostAddr
		rank int
	}
	var all []found
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		tunnel := i.Flags&net.FlagPointToPoint != 0 // as Tailscale on macOS (utun)
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil {
				continue
			}
			ip := p.Addr().Unmap()
			if !ip.Is4() || !ip.IsGlobalUnicast() {
				continue // also link-local
			}
			switch {
			case tailscale.Contains(ip):
				all = append(all, found{hostAddr{ip, "Tailscale"}, 1})
			case !tunnel:
				all = append(all, found{hostAddr{ip, ""}, 2 * physical(i.Name)})
			}
		}
	}
	slices.SortStableFunc(all, func(a, b found) int { return a.rank - b.rank })
	for _, f := range all {
		lan.addrs = append(lan.addrs, f.hostAddr)
	}
	return lan.addrs
}

// physical ranks an interface by its name: 0 for Ethernet and Wi-Fi, 1 for
// others, such as bridges of virtual machines.
func physical(name string) int {
	n := strings.ToLower(name)
	for _, p := range []string{"en", "eth", "wl", "wi-fi", "ethernet"} {
		if strings.HasPrefix(n, p) {
			return 0
		}
	}
	return 1
}

// portViews adds to ports on all addresses where others reach them.
func portViews(ports []api.Port, addrs []hostAddr) []PortView {
	out := make([]PortView, len(ports))
	for i, p := range ports {
		out[i].Port = p
		if p.Host == "0.0.0.0" {
			for _, a := range addrs {
				out[i].Reach = append(out[i].Reach, Reach{net.JoinHostPort(a.ip.String(), strconv.Itoa(p.HostPort)), a.via})
			}
		}
	}
	return out
}
