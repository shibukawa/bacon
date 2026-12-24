package monitor

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/kernel"
	"github.com/shibukawa/bacon/internal/otlp"
)

// newUntraced returns an untraced whose traces go to tr, at a clock that the
// test moves.
func newUntraced(tr *traces, f *flows, now *time.Time) *untraced {
	tr.flows = f
	return &untraced{flows: f, add: tr.add, now: func() time.Time { return *now }}
}

func TestUntraced(t *testing.T) {
	now := time.Unix(1000, 0)
	tr, f := newTraces(), &flows{}
	u := newUntraced(tr, f, &now)
	a := testAtlas()
	apiOrigin := origin{"shopapi", "api", "shop"}
	web, gw := netip.MustParseAddr("10.89.0.2"), netip.MustParseAddr(api.GatewayIP)
	at := now.UnixNano()
	ms := func(n float64) int64 { return at + int64(n*msec) }

	// web calls api without a trace; the answer goes out on the connection.
	u.saw(apiOrigin, []kernel.Sighting{
		{At: ms(0), From: web, Conn: 7, Method: "GET", Path: "/items"},
		{Trace: "0af7651916cd43dd8448eb211c80319c", Parent: "b7ad6b7169203331", At: ms(1), From: web, Conn: 8}, // traced: not for untraced
		{At: ms(2), From: gw, Conn: 9, Method: "POST", Path: "/orders"},                                        // from outside, never answered
		{At: ms(3), From: web, Method: "POST", Path: "/shop.Catalog/Get"},                                      // HTTP/2: no answer known
	})
	if n := len(tr.byID); n != 1 {
		t.Fatalf("%d traces before the answers, want the one of HTTP/2", n)
	}
	f.add(apiOrigin, []kernel.Burst{
		{Conn: 7, Incoming: true, Peer: netip.AddrPortFrom(web, 4000), Start: ms(0), End: ms(0.1), Bytes: 100},
		{Conn: 7, Out: true, Incoming: true, Peer: netip.AddrPortFrom(web, 4000), Start: ms(4), End: ms(5), Bytes: 2000},
	})
	u.check()
	if n := len(tr.byID); n != 2 {
		t.Fatalf("%d traces after the answer", n)
	}
	now = now.Add(answerWait + time.Second)
	u.check()
	if n := len(tr.byID); n != 3 || len(u.pending) != 0 {
		t.Fatalf("%d traces, %d pending after waiting", n, len(u.pending))
	}

	got := map[string]Moves{}
	for _, e := range tr.byID {
		m := e.Value.(*trace).moves(a.resolve)
		f.carry(&m, a)
		got[m.Name] = m
		if !m.Untraced || m.Spans != 1 {
			t.Errorf("%s: %+v", m.Name, m.Summary)
		}
	}
	items := got["GET /items"]
	if len(items.Hops) != 1 || items.Hops[0].From != "shop/web" || items.Hops[0].To != "shop/api" || items.Ms != 5 {
		t.Errorf("GET /items: %+v in %v ms", items.Hops, items.Ms)
	}
	if h := items.Hops[0]; len(h.Go) != 1 || len(h.Back) != 1 || h.Back[0].Bytes != 2000 {
		t.Errorf("flows of GET /items: go %v back %v", h.Go, h.Back)
	}
	if o := got["POST /orders"]; len(o.Hops) != 1 || o.Hops[0].From != outsideKey+"shop" || o.Ms != 0 {
		t.Errorf("POST /orders: %+v", o.Hops)
	}
	if g := got["POST /shop.Catalog/Get"]; len(g.Hops) != 1 || g.Hops[0].From != "shop/web" {
		t.Errorf("gRPC: %+v", g.Hops)
	}
	// The road is on the map.
	v := tr.draw(a, -1, false)
	if !slices.Contains(v.Roads, MapRoad{"shop/web", "shop/api", true}) {
		t.Errorf("roads %+v", v.Roads)
	}
}

func TestUntracedLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := newTraces()
	u := newUntraced(tr, &flows{}, &now)
	var l []kernel.Sighting
	for i := range maxUntraced + 10 {
		l = append(l, kernel.Sighting{At: now.UnixNano() + int64(i), Method: "GET", Path: "/"})
	}
	u.saw(origin{"shopapi", "api", "shop"}, l)
	if len(tr.byID) != maxUntraced || u.dropped != 10 {
		t.Errorf("%d traces, %d dropped", len(tr.byID), u.dropped)
	}
}

// A health check of another container stays a health check.
func TestUntracedHealth(t *testing.T) {
	s := untracedSpan(kernel.Sighting{At: 1, Method: "GET", Path: "/healthz", From: netip.MustParseAddr("10.89.0.2")}, 2)
	tr := newTraces()
	tr.add(origin{"shopapi", "api", "shop"}, otlp.Batch{Spans: []otlp.Span{s}})
	for _, e := range tr.byID {
		if sum := e.Value.(*trace).summary(); !sum.Health || !sum.Untraced {
			t.Errorf("%+v", sum)
		}
	}
}

// Connections show roads also where no request is seen, as to a database.
func TestConnectionRoads(t *testing.T) {
	tr, f := newTraces(), &flows{}
	tr.flows = f
	a := testAtlas()
	apiIP, db, web, gw := netip.MustParseAddr("10.89.0.3"), netip.MustParseAddr("10.89.0.4"), netip.MustParseAddr("10.89.0.2"), netip.MustParseAddr(api.GatewayIP)
	f.add(origin{"shopapi", "api", "shop"}, []kernel.Burst{
		{Conn: 1, Out: true, Peer: netip.AddrPortFrom(db, 5432)},      // api connected to db
		{Conn: 2, Incoming: true, Peer: netip.AddrPortFrom(web, 999)}, // web connected to api
		{Conn: 3, Incoming: true, Peer: netip.AddrPortFrom(gw, 999)},  // from the host: no place
		{Conn: 4, Out: true, Peer: netip.AddrPortFrom(apiIP, 80)},     // itself
	})
	f.add(origin{"shopdb", "db", "shop"}, []kernel.Burst{{Conn: 1, Incoming: true, Peer: netip.AddrPortFrom(apiIP, 4444)}}) // the same, seen at db
	v := tr.draw(a, -1, false)
	var seen []MapRoad
	for _, r := range v.Roads {
		if r.Seen {
			seen = append(seen, r)
		}
	}
	want := []MapRoad{{"shop/api", "shop/db", true}, {"shop/web", "shop/api", true}}
	if !slices.Equal(seen, want) {
		t.Errorf("seen roads %+v, want %+v", seen, want)
	}
}
