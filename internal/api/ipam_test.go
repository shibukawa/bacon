package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

func TestSubnetChecks(t *testing.T) {
	s := testServer(t, t.TempDir())
	for i, c := range []struct {
		ipam string
		code int
	}{
		{`{"Subnet":"172.30.0.0/24","Gateway":"172.30.0.1","IPRange":"172.30.0.128/25"}`, 201},
		{`{"Subnet":"172.30.0.128/25"}`, 403}, // overlaps with the first one
		{`{"Subnet":"10.89.3.0/24"}`, 403},    // and with the default one
		{`{"Subnet":"nope"}`, 400},
		{`{"Subnet":"172.31.0.0/31"}`, 400},
		{`{"Subnet":"172.31.0.0/24","Gateway":"172.32.0.1"}`, 400},
		{`{"Subnet":"172.31.0.0/24","IPRange":"172.31.0.0/16"}`, 400},
		{`{"Subnet":"172.31.0.0/24"},{"Subnet":"172.32.0.0/24"}`, 400},
		{`{"Subnet":"fd00::/64"},{"Subnet":"172.31.0.0/24"}`, 201}, // IPv6 is ignored
		{`{"Subnet":""}`, 201},
		{`{}`, 201},
	} {
		call(t, s, "POST", "/networks/create", fmt.Sprintf(`{"Name":"n%d","IPAM":{"Config":[%s]}}`, i, c.ipam), c.code)
	}
}

func TestFixedAddresses(t *testing.T) {
	s := testServer(t, t.TempDir())
	d := s.D
	call(t, s, "POST", "/networks/create", `{"Name":"sub","IPAM":{"Config":[{"Subnet":"172.30.0.0/29","AuxiliaryAddresses":{"router":"172.30.0.6"}}]}}`, 201)
	call(t, s, "POST", "/networks/create", `{"Name":"plain"}`, 201)
	add := func(name, mode string, eps string) *Ctr {
		t.Helper()
		var nc NetworkingConfig
		if err := json.Unmarshal([]byte(`{"EndpointsConfig":`+eps+`}`), &nc); err != nil {
			t.Fatal(err)
		}
		c := addCtr(t, s, name, HostConfig{NetworkMode: mode}, nc)
		maps.DeleteFunc(d.containers, func(_ string, o *Ctr) bool { return o == c })
		c.ID = container.NewID()
		d.containers[c.ID] = c
		return c
	}
	start := func(c *Ctr) {
		t.Helper()
		if err := d.attachNetworks(c); err != nil {
			t.Fatal(c.Name, err)
		}
	}
	fails := func(c *Ctr, code int) {
		t.Helper()
		if e, ok := d.attachNetworks(c).(*apiError); !ok || e.code != code || c.up.Load() {
			t.Errorf("%s: %v, want %d", c.Name, e, code)
		}
	}
	ips := func(c *Ctr) []string {
		var out []string
		for _, ep := range c.nets {
			out = append(out, ep.ip.String())
		}
		return out
	}
	fixed := func(net, ip string) string { return `{"` + net + `":{"IPAMConfig":{"IPv4Address":"` + ip + `"}}}` }

	// Started before db, but does not get the address that db asks for, nor
	// the gateway (.1).
	db := add("db", "sub", fixed("sub", "172.30.0.2"))
	app := add("app", "plain", `{"plain":{},"sub":{}}`)
	start(app)
	if got := ips(app); !slices.Equal(got, []string{"10.89.0.2", "172.30.0.3"}) || app.ip.String() != got[0] {
		t.Fatal(got, app.ip)
	}
	start(db)
	if got := ips(db); !slices.Equal(got, []string{"172.30.0.2"}) || db.ipAddress() != "172.30.0.2" {
		t.Fatal(got, db.ipAddress())
	}
	ep := db.networksInfo()["sub"].(map[string]any)
	if ep["IPAddress"] != "172.30.0.2" || ep["IPPrefixLen"] != 29 || ep["Gateway"] != "172.30.0.1" {
		t.Error(ep)
	}
	n := call(t, s, "GET", "/networks/sub", "", 200)
	if c := n["Containers"].(map[string]any)[app.ID].(map[string]any); c["IPv4Address"] != "172.30.0.3/29" {
		t.Error(n)
	}

	// What the processes are told.
	app.run = &netRun{addr: "app:1", peers: make(chan []kernel.Peer, 1)}
	db.run = &netRun{addr: "db:1", peers: make(chan []kernel.Peer, 1)}
	d.mu.Lock()
	peers := d.peersLocked(app)
	d.mu.Unlock()
	gw := netip.MustParseAddr("172.30.0.1")
	if len(peers) != 3 || peers[0].IP != app.ip || peers[0].Bits != 16 || peers[0].Gateway != gatewayAddr ||
		peers[1].IP.String() != "172.30.0.3" || peers[1].Bits != 29 || peers[1].Gateway != gw || peers[1].Addr != "" ||
		peers[2].IP.String() != "172.30.0.2" || peers[2].Addr != "db:1" || !slices.Contains(peers[2].Names, "db") {
		t.Error(peers)
	}

	for ip, code := range map[string]int{
		"172.30.0.2": 403, // in use
		"172.30.0.1": 403, "172.30.0.0": 400, "172.30.0.7": 400, "172.30.1.2": 400, "x": 400,
	} {
		c := add("bad", "sub", fixed("sub", ip))
		fails(c, code)
		d.releaseIPsLocked(c)
		delete(d.containers, c.ID)
	}
	noSubnet := add("plain", "plain", fixed("plain", "10.89.0.50"))
	fails(noSubnet, 400)
	delete(d.containers, noSubnet.ID)

	// A container that is created again takes over the address, and the old
	// one could only start with another.
	db.up.Store(false)
	db.run = nil
	db2 := add("db2", "sub", fixed("sub", "172.30.0.2"))
	start(db2)
	if db2.ip.String() != "172.30.0.2" {
		t.Error(db2.ip)
	}
	fails(db, 403)
	d.releaseIPsLocked(db)
	if d.ips[db2.ip] != db2 {
		t.Error("address of the new container released")
	}

	// .6 is reserved and .7 is for broadcasts.
	x, y, z := add("x", "sub", `{}`), add("y", "sub", `{}`), add("z", "sub", `{}`)
	start(x)
	start(y)
	fails(z, 403)
	if x.ip.String() != "172.30.0.4" || y.ip.String() != "172.30.0.5" {
		t.Error(x.ip, y.ip)
	}
	d.releaseIPsLocked(x)
	start(z)
	if z.ip.String() != "172.30.0.4" {
		t.Error(z.ip)
	}

	// Connecting a running container.
	p := add("p", "plain", `{}`)
	start(p)
	main := p.ip
	body := func(ip string) string {
		return `{"Container":"` + p.ID + `","EndpointConfig":{"IPAMConfig":{"IPv4Address":"` + ip + `"}}}`
	}
	call(t, s, "POST", "/networks/sub/connect", body("172.30.0.4"), 403)
	d.releaseIPsLocked(z)
	call(t, s, "POST", "/networks/sub/connect", body("172.30.0.4"), 200)
	if got := ips(p); !slices.Equal(got, []string{main.String(), "172.30.0.4"}) || p.ip != main {
		t.Error(got)
	}
	// It keeps its main address until it ends, and releases the other.
	call(t, s, "POST", "/networks/plain/disconnect", body(""), 200)
	call(t, s, "POST", "/networks/sub/disconnect", body(""), 200)
	if d.ips[main] != p || d.ips[netip.MustParseAddr("172.30.0.4")] != nil {
		t.Error(d.ips)
	}
}
