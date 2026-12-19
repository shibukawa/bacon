package api

import (
	"maps"
	"slices"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/kernel"
)

func TestPeers(t *testing.T) {
	s := testServer(t, t.TempDir())
	d := s.D
	for _, n := range []string{"front", "back"} {
		call(t, s, "POST", "/networks/create", `{"Name":"`+n+`"}`, 201)
	}
	add := func(name, mode string, links []string, eps map[string]*EndpointConfig) *Ctr {
		t.Helper()
		c := addCtr(t, s, name, HostConfig{NetworkMode: mode, Links: links}, NetworkingConfig{EndpointsConfig: eps})
		maps.DeleteFunc(d.containers, func(_ string, o *Ctr) bool { return o == c })
		c.ID, c.Name = container.NewID(), name
		d.containers[c.ID] = c
		if err := d.attachNetworks(c); err != nil {
			t.Fatal(err)
		}
		c.run = &netRun{addr: name + ":1", token: name, peers: make(chan []kernel.Peer, 1)}
		return c
	}
	web := add("p-web-1", "front", nil, map[string]*EndpointConfig{
		"front": {Aliases: []string{"Web"}, Links: []string{"p-db-1:database", "p-api-1:backend"}}})
	api := add("p-api-1", "front", nil, map[string]*EndpointConfig{"front": {Aliases: []string{"api"}}, "back": {}})
	db := add("p-db-1", "back", nil, map[string]*EndpointConfig{"back": {Aliases: []string{"db"}}})
	b1 := add("b1", "", nil, nil)
	b2 := add("b2", "", []string{"/b1:one", "b1"}, nil)
	none := add("n", "none", nil, nil)

	want := func(c *Ctr, want map[*Ctr][]string) {
		t.Helper()
		d.mu.Lock()
		peers := d.peersLocked(c)
		d.mu.Unlock()
		if peers[0].IP != c.ip || peers[0].Addr != "" {
			t.Errorf("%s: itself: %v", c.Name, peers[0])
		}
		if len(peers)-1 != len(want) {
			t.Errorf("%s: peers %v", c.Name, peers)
		}
		for o, names := range want {
			i := slices.IndexFunc(peers, func(p kernel.Peer) bool { return p.IP == o.ip })
			if i < 0 {
				t.Errorf("%s does not reach %s", c.Name, o.Name)
				continue
			}
			var got []string
			for _, n := range peers[i].Names {
				if n != o.ID[:12] {
					got = append(got, n)
				}
			}
			if !slices.Equal(got, names) || peers[i].Addr != o.Name+":1" || peers[i].Token != o.Name {
				t.Errorf("%s: %s is %v", c.Name, o.Name, peers[i])
			}
		}
	}
	want(web, map[*Ctr][]string{api: {"p-api-1", "api", "backend"}}) // db is on another network
	want(api, map[*Ctr][]string{web: {"p-web-1", "web"}, db: {"p-db-1", "db"}})
	want(db, map[*Ctr][]string{api: {"p-api-1"}})
	want(b1, map[*Ctr][]string{b2: nil}) // the default network has no names
	want(b2, map[*Ctr][]string{b1: {"one", "b1"}})
	want(none, nil)
	if !none.networkSpec("").Loopback || web.networkSpec("").Loopback {
		t.Error("networkSpec")
	}
	// --dns servers go into resolv.conf on the default network, without links.
	if !b1.dnsDirect() || b2.dnsDirect() || web.dnsDirect() {
		t.Errorf("dnsDirect: %v %v %v", b1.dnsDirect(), b2.dnsDirect(), web.dnsDirect())
	}

	// One with the network of another container is reached only through it.
	side := addCtr(t, s, "s", HostConfig{NetworkMode: "container:p-api-1"}, NetworkingConfig{})
	if err := d.attachNetworks(side); err != nil || side.ip != api.ip || side.ipAddress() != "" {
		t.Error("shared network:", err, side.ip)
	}
	side.run = &netRun{addr: "s:1", token: "s", peers: make(chan []kernel.Peer, 1)}
	want(web, map[*Ctr][]string{api: {"p-api-1", "api", "backend"}})
	d.mu.Lock()
	for c, other := range map[*Ctr]string{side: "p-api-1:1", api: "s:1"} {
		p := d.peersLocked(c)
		if len(p) != 4 || p[0].IP != api.ip || !p[1].Shared || p[1].Addr != other {
			t.Error("shared network:", c.Name, p)
		}
	}
	d.mu.Unlock()
	call(t, s, "POST", "/networks/front/connect", `{"Container":"s"}`, 403)
	api.up.Store(false)
	if _, err := d.netOwner(side); code(err) != 409 {
		t.Error("shared network of a stopped container:", err)
	}
	api.up.Store(true)
	side.Host.NetworkMode = "container:s"
	if _, err := d.netOwner(side); code(err) != 409 {
		t.Error("own network:", err)
	}
	delete(d.containers, side.ID)

	// Changes reach the running containers.
	call(t, s, "POST", "/networks/back/connect", `{"Container":"p-web-1"}`, 200)
	want(web, map[*Ctr][]string{api: {"p-api-1", "api", "backend", "p-api-1"}, db: {"p-db-1", "db"}})
	call(t, s, "POST", "/containers/p-db-1/rename?name=renamed", "", 204)
	if p := <-web.run.peers; !slices.ContainsFunc(p, func(p kernel.Peer) bool { return slices.Contains(p.Names, "renamed") }) {
		t.Error("not told about the new name:", p)
	}
	db.leavePeers()
	want(web, map[*Ctr][]string{api: {"p-api-1", "api", "backend", "p-api-1"}})
	call(t, s, "POST", "/networks/back/disconnect", `{"Container":"p-web-1"}`, 200)

	// Addresses are unique and stay.
	ip := db.ip
	if err := d.attachNetworks(db); err != nil || db.ip != ip {
		t.Error(db.ip, ip, err)
	}
	seen := map[string]bool{}
	for _, c := range d.containers {
		seen[c.ip.String()] = true
	}
	if len(seen) != 6 {
		t.Error("addresses:", seen)
	}

	if d.checkLinksLocked(HostConfig{Links: []string{"b1:x"}}) != nil || d.checkLinksLocked(HostConfig{Links: []string{"nope:x"}}) == nil {
		t.Error("checkLinksLocked")
	}
}
