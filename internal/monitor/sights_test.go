package monitor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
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

// TestHealthSights has a web service that calls api and db, and a checker.
func TestHealthSights(t *testing.T) {
	ips := map[string]string{"web": "10.89.0.2", "api": "10.89.0.3", "db": "10.89.0.4", "checker": "10.89.0.5", "host": api.GatewayIP}
	var places []api.Place
	for name, ip := range ips {
		if name != "host" {
			places = append(places, api.Place{ID: name, Service: name, IP: netip.MustParseAddr(ip), State: "running"})
		}
	}
	a := newAtlas(places, func(string) []api.Port { return nil })
	const grpc = "/grpc.health.v1.Health/Check"
	for name, x := range map[string]struct {
		seen []string // FROM TO METHOD PATH
		want []int    // how many the page has after each
	}{
		"a check":                   {[]string{"checker api GET /healthz"}, []int{0}},
		"of the host":               {[]string{"host api HEAD /health"}, []int{0}},
		"of gRPC":                   {[]string{"checker api POST " + grpc}, []int{0}},
		"not a check":               {[]string{"web api POST /healthz", "web api GET /items"}, []int{1, 2}},
		"unknown path":              {[]string{"checker api  "}, []int{1}},
		"what it caused":            {[]string{"checker api GET /readyz", "api db GET /ping", "db web POST /x", "checker db GET /readyz"}, []int{0, 0, 0, 0}},
		"in a request, later":       {[]string{"host web GET /", "web api GET /healthz", "api db GET /readyz"}, []int{1, 2, 3}},
		"in a request, first":       {[]string{"web api GET /healthz", "api db GET /ping", "web api GET /items", "web db GET /healthz"}, []int{0, 0, 3, 4}},
		"of a replica or of itself": {[]string{"api api GET /healthz", "api db GET /items"}, []int{0, 2}},
	} {
		var h healthSights
		n := 0
		for i, s := range x.seen {
			f := strings.Split(s, " ")
			out := h.pass(a, []sighted{{origin{f[1], f[1], ""}, kernel.Sighting{Trace: "t", At: int64(i), From: netip.MustParseAddr(ips[f[0]]), Method: f[2], Path: f[3]}}})
			for _, o := range out {
				if o.At != int64(n) {
					t.Errorf("%s: after %q came %+v", name, s, o)
				}
				n++
			}
			if n != x.want[i] {
				t.Errorf("%s: %d shown after %q, want %d", name, n, s, x.want[i])
			}
		}
	}

	// Traces do not take more and more memory, and the newest are kept.
	var h healthSights
	check := func(trace, path string) []sighted {
		return h.pass(a, []sighted{{origin{"api", "api", ""}, kernel.Sighting{Trace: trace, From: netip.MustParseAddr(ips["web"]), Method: "GET", Path: path}}})
	}
	for i := range 5 * maxHealthSights {
		if len(check(strconv.Itoa(i), "/healthz")) != 0 || i >= 500 && len(check(strconv.Itoa(i-500), "/items")) != 2 {
			t.Fatalf("trace %d", i)
		}
	}
	if len(h.now)+len(h.old) > 2*maxHealthSights {
		t.Errorf("%d and %d traces", len(h.now), len(h.old))
	}
	for range 10 * maxKept {
		check("busy", "/healthz")
	}
	if n := len(h.trace("busy").kept); n != maxKept {
		t.Errorf("%d kept", n)
	}
}

// TestStreamHealth asks for the stream with and without health checks.
func TestStreamHealth(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, err := api.NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := New(d)
	srv := httptest.NewServer(s)
	defer srv.Close()
	for query, want := range map[string][]string{"": {"other"}, "?health=0": {"other"}, "?health=1": {"check", "other"}} {
		q, _ := http.NewRequest("GET", srv.URL+"/api/stream"+query, nil)
		q.Header.Set("Authorization", "Bearer "+s.Token)
		res, err := http.DefaultClient.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		lines := json.NewDecoder(res.Body)
		var got []string
		for first := true; len(got) < len(want); first = false {
			var v struct{ Seen []Sight }
			if err := lines.Decode(&v); err != nil {
				t.Fatal(query, err)
			}
			if first { // it has started
				s.sights.add(origin{"1", "api", ""}, []kernel.Sighting{{Trace: "check", Method: "GET", Path: "/healthz"}})
				s.sights.add(origin{"1", "api", ""}, []kernel.Sighting{{Trace: "other", Method: "GET", Path: "/items"}})
			}
			for _, x := range v.Seen {
				got = append(got, x.Trace)
			}
		}
		res.Body.Close()
		if !slices.Equal(got, want) {
			t.Errorf("%q: %q, want %q", query, got, want)
		}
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
