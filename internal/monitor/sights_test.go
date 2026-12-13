package monitor

import (
	"net/netip"
	"reflect"
	"testing"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/kernel"
	"github.com/shibukawa/tct/internal/otlp"
)

func TestSights(t *testing.T) {
	var s sights
	s.add(origin{}, []kernel.Sighting{{Trace: "before"}})
	ch, pos, stop := s.follow()
	if l, _ := s.after(pos); len(l) != 0 {
		t.Errorf("old ones: %+v", l)
	}
	db := origin{"2", "db", "shop"}
	s.add(db, []kernel.Sighting{{Trace: "a", At: 5e6, From: netip.MustParseAddr("10.89.0.2")}, {Trace: "b", From: netip.MustParseAddr(api.GatewayIP)}})
	s.add(db, []kernel.Sighting{{Trace: "c", From: netip.MustParseAddr("10.89.0.3")}})
	<-ch
	l, pos := s.after(pos)
	a := newAtlas([]api.Place{
		{ID: "9", Service: "old", IP: netip.MustParseAddr("10.89.0.2"), State: "exited"},
		{ID: "1", Service: "web", Project: "shop", IP: netip.MustParseAddr("10.89.0.2"), State: "running"},
		{ID: "2", Service: "db", Project: "shop", IP: netip.MustParseAddr("10.89.0.3"), State: "running"},
	}, func(string) []api.Port { return nil })
	want := []Sight{{"a", "shop/web", "shop/db", 5}, {"b", "outside:shop", "shop/db", 0}}
	if got := a.place(l); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, want %+v", got, want)
	}
	s.add(db, make([]kernel.Sighting, maxSighted+10))
	if l, _ := s.after(pos); len(l) != maxSighted || len(s.last) != maxSighted {
		t.Errorf("%d kept", len(l))
	}
	stop()
	if len(s.subs) != 0 {
		t.Error("still followed")
	}
}

func TestRelayed(t *testing.T) {
	places := []api.Place{
		{ID: "aaaaaaaaaaaaaaaa", Service: "web", Project: "other", Hostname: "aaaaaaaaaaaa", State: "running"},
		{ID: "bbbbbbbbbbbbbbbb", Service: "web", Project: "shop", Hostname: "web-host", State: "exited"},
		{ID: "cccccccccccccccc", Service: "api", Project: "shop", Hostname: "cccccccccccc", State: "running"},
	}
	col := origin{"dddddddddddddddd", "collector", "shop"}
	for _, v := range []struct{ container, host, service, want string }{
		{"cccccccccccccccc", "web-host", "web", "shop/api"},
		{"c", "", "", "x:app:unknown@shop"}, // too short to be sure
		{"", "aaaaaaaaaaaa", "api", "other/web"},
		{"ffffffffffffffff", "", "web", "shop/web"},
		{"", "laptop", "batch", "x:app:batch@shop"},
		{"", "laptop", "", "x:app:laptop@shop"},
	} {
		if got := sender(places, col, otlp.Sender{Container: v.container, Host: v.host}, v.service).key(); got != v.want {
			t.Errorf("%+v: %s", v, got)
		}
	}
	api1 := &otlp.Sender{Host: "cccccccccccc"}
	out := split(places, relayed{col, otlp.Batch{Dropped: 2, Spans: []otlp.Span{
		{ID: "1", From: api1}, {ID: "2", From: &otlp.Sender{}, Service: "web"}, {ID: "3", From: api1},
	}}})
	if b := out[origin{"cccccccccccccccc", "api", "shop"}]; len(out) != 3 || out[col].Dropped != 2 || len(b.Spans) != 2 || b.Spans[0].From != nil {
		t.Errorf("%+v", out)
	}

	// A program on the host calls by published ports.
	a := newAtlas(places, func(id string) []api.Port {
		if id[0] == 'c' {
			return []api.Port{{HostPort: 8080, Container: 80, Proto: "tcp"}}
		}
		return nil
	})
	if to := a.resolve("x:app:batch@shop", peer{addr: "localhost", port: 8080}); to != "shop/api" {
		t.Error(to)
	}
	if to := a.resolve("x:app:batch@shop", peer{addr: "mail.example", port: 25}); to != "x:cloud:mail.example@shop" {
		t.Error(to)
	}
}

// Containers have another address on a network with a subnet, and the host too.
func TestSubnetAddresses(t *testing.T) {
	ip := netip.MustParseAddr
	on := func(network, addr, gateway string) api.Presence {
		return api.Presence{Network: network, IP: ip(addr), Gateway: ip(gateway)}
	}
	a := newAtlas([]api.Place{
		{ID: "1", Service: "web", Project: "shop", State: "running", IP: ip("10.89.0.2"),
			Networks: []api.Presence{on("front", "10.89.0.2", api.GatewayIP), on("back", "172.30.5.2", "172.30.5.1")}},
		{ID: "2", Service: "db", Project: "shop", State: "running", IP: ip("172.30.5.10"),
			Networks: []api.Presence{on("back", "172.30.5.10", "172.30.5.1")}},
		{ID: "3", Service: "new", Project: "shop", State: "created", Networks: []api.Presence{{Network: "back", Gateway: ip("172.30.5.1")}}},
	}, func(string) []api.Port { return nil })
	for addr, want := range map[string]string{"10.89.0.2": "shop/web", "172.30.5.2": "shop/web", "172.30.5.10": "shop/db", "172.30.5.1": "", "172.30.5.9": ""} {
		if got := a.at(ip(addr)); got != want {
			t.Errorf("at %s: %q", addr, got)
		}
	}
	if got := a.at(netip.Addr{}); got != "" {
		t.Errorf("without an address: %q", got)
	}
	for _, v := range []struct{ from, addr, want string }{
		{"shop/db", "172.30.5.2", "shop/web"}, {"shop/web", "172.30.5.10", "shop/db"},
		{"shop/web", "172.30.5.1", "x:cloud:host:99@shop"}, {"shop/web", api.GatewayIP, "x:cloud:host:99@shop"},
	} {
		if got := a.resolve(v.from, peer{addr: v.addr, port: 99}); got != v.want {
			t.Errorf("%s to %s: %q", v.from, v.addr, got)
		}
	}
}
