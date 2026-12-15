package monitor

import (
	"fmt"
	"math/rand"
	"net/netip"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/otlp"
)

// testPlaces is a shop: web calls api, which uses db, redis (as cache) and a
// queue; an unrelated project also has a db.
func testPlaces() []api.Place {
	place := func(project, service, image string, n byte, names ...string) api.Place {
		return api.Place{ID: project + service, Name: project + "-" + service + "-1", Service: service, Project: project, Image: image, State: "running",
			IP: netip.AddrFrom4([4]byte{10, 89, 0, n}), Networks: []api.Presence{{Network: project + "_default", Names: append(names, service)}}}
	}
	ps := []api.Place{
		place("other", "db", "mysql", 9),
		place("shop", "web", "shop-web", 2), place("shop", "api", "ghcr.io/shop/api:1", 3),
		place("shop", "db", "postgres:17", 4, "primary"), place("shop", "cache", "redis:alpine", 5), place("shop", "queue", "rabbitmq", 6),
		place("shop", "worker", "shop-worker", 7),
	}
	ps[1].Needs = []string{"api", "nothing"}
	ps[6].Needs = []string{"queue"}
	ps[2].Links = []api.Link{{ID: "shopdb", Name: "store"}}
	return ps
}

func testAtlas() *atlas {
	return newAtlas(testPlaces(), func(id string) []api.Port {
		if id == "shopapi" {
			return []api.Port{{HostPort: 18081, Container: 8081, Proto: "tcp"}}
		}
		return nil
	})
}

type testSpan struct {
	at         string // service of the shop
	id, parent string
	kind       string
	start, end int64
	attrs      string // K=V ...
	link       string
}

func shopTrace(spans ...testSpan) *traces {
	t := newTraces()
	for _, x := range spans {
		s := sp("t", x.id, x.parent, x.start, x.end)
		s.Kind = x.kind
		for kv := range strings.FieldsSeq(x.attrs) {
			k, v, _ := strings.Cut(kv, "=")
			s.Attrs = append(s.Attrs, otlp.Attr{K: k, V: v})
		}
		if x.link != "" {
			s.Links = []otlp.Link{{Trace: "t", ID: x.link}}
		}
		t.add(origin{"shop" + x.at, x.at, "shop"}, otlp.Batch{Spans: []otlp.Span{s}})
	}
	return t
}

func showMoves(m Moves) string {
	name := func(k string) string {
		k = strings.TrimPrefix(k, "shop/")
		return strings.TrimSuffix(strings.TrimSuffix(k, "@shop"), ":shop")
	}
	var b strings.Builder
	for _, h := range m.Hops {
		v := m.Visits[h.Visit]
		fmt.Fprintf(&b, "%s>%s %g-%g", name(h.From), name(h.To), h.Sent, v.Start)
		if h.Done >= 0 {
			fmt.Fprintf(&b, " %g-%g", v.End, h.Done)
		}
		if h.By >= 0 {
			fmt.Fprintf(&b, " by %s", name(m.Visits[h.By].Node))
		}
		if h.Orphan {
			b.WriteString(" ?")
		}
		b.WriteString("\n")
	}
	return strings.TrimSpace(b.String())
}

func TestMoves(t *testing.T) {
	for name, c := range map[string]struct {
		spans []testSpan
		want  string
	}{
		"call": {[]testSpan{
			{at: "web", id: "a", kind: "server", start: 0, end: 10}, {at: "web", id: "b", parent: "a", kind: "client", start: 2, end: 9},
			{at: "api", id: "c", parent: "b", kind: "server", start: 3, end: 8}, {at: "api", id: "d", parent: "c", start: 4, end: 5}},
			"outside>web 0-0 10-10\nweb>api 2-3 8-9 by web"},
		"parallel": {[]testSpan{
			{at: "api", id: "a", kind: "server", start: 0, end: 10}, {at: "api", id: "b", parent: "a", kind: "client", start: 1, end: 8, attrs: "server.address=db"},
			{at: "api", id: "c", parent: "a", kind: "client", start: 2, end: 5, attrs: "server.address=10.89.0.5 server.port=6379"}},
			"outside>api 0-0 10-10\napi>db 1-1 8-8 by api\napi>cache 2-2 5-5 by api"},
		"wrapped client": {[]testSpan{ // only the driver's span counts
			{at: "api", id: "a", kind: "client", start: 0, end: 9, attrs: "db.system=postgresql"}, {at: "api", id: "i", parent: "a", start: 1, end: 8},
			{at: "api", id: "b", parent: "i", kind: "client", start: 2, end: 7, attrs: "net.peer.name=primary"}},
			"api>db 2-2 7-7 by api"},
		"link and port": {[]testSpan{
			{at: "api", id: "a", kind: "client", start: 0, end: 1, attrs: "server.address=store"},
			{at: "web", id: "b", kind: "client", start: 2, end: 3, attrs: "server.address=host.docker.internal server.port=18081"},
			{at: "web", id: "c", kind: "client", start: 4, end: 5, attrs: "net.peer.name=host.docker.internal:99"}},
			"api>db 0-0 1-1 by api\nweb>api 2-2 3-3 by web\nweb>x:cloud:host:99 4-4 5-5 by web"},
		"external": {[]testSpan{
			{at: "api", id: "a", kind: "client", start: 0, end: 1, attrs: "server.address=Mail.Example. server.port=443"},
			{at: "api", id: "b", kind: "client", start: 2, end: 3, attrs: "db.system=mysql"}, {at: "api", id: "c", kind: "client", start: 4, end: 5, attrs: "server.address=localhost"},
			{at: "api", id: "d", kind: "client", start: 6, end: 7}},
			"api>x:cloud:mail.example 0-0 1-1 by api\napi>x:db:mysql 2-2 3-3 by api"},
		"missing parent": {[]testSpan{{at: "api", id: "b", parent: "x", kind: "server", start: 3, end: 8}}, "outside>api 0-0 5-5 ?"},
		"clocks differ":  {[]testSpan{{at: "web", id: "a", kind: "client", start: 5, end: 9}, {at: "api", id: "b", parent: "a", kind: "server", start: 4, end: 10}}, "web>api 0-0 6-6 by web"},
		"gave up":        {[]testSpan{{at: "web", id: "a", kind: "client", start: 0, end: 5}, {at: "api", id: "b", parent: "a", kind: "server", start: 1, end: 30}}, "web>api 0-1"},
		"queue": {[]testSpan{
			{at: "api", id: "a", kind: "server", start: 0, end: 5}, {at: "api", id: "p", parent: "a", kind: "producer", start: 1, end: 2, attrs: "server.address=queue messaging.system=rabbitmq"},
			{at: "worker", id: "c", parent: "p", kind: "consumer", start: 9, end: 20}},
			"outside>api 0-0 5-5\napi>queue 1-1 2-2 by api\nqueue>worker 9-9"},
		"linked consumer": {[]testSpan{
			{at: "api", id: "p", kind: "producer", start: 1, end: 2}, {at: "worker", id: "c", kind: "consumer", start: 9, end: 20, link: "p"}},
			"api>worker 8-8"},
		"circle": {[]testSpan{{at: "web", id: "a", parent: "b", kind: "server", start: 0, end: 9}, {at: "api", id: "b", parent: "a", kind: "server", start: 1, end: 8}},
			"outside>web 0-0 9-9 ?\nweb>api 1-1 8-8 by web"},
	} {
		tr := shopTrace(c.spans...)
		m := tr.byID["t"].Value.(*trace).moves(testAtlas().resolve)
		if got := showMoves(m); got != c.want {
			t.Errorf("%s:\n%s\nwant\n%s", name, got, c.want)
		}
	}
}

// TestMovesAny checks what the page relies on with spans that make no sense.
func TestMovesAny(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	services := []string{"web", "api", "db", "worker"}
	kinds := []string{"", "server", "client", "producer", "consumer"}
	attrs := []string{"", "server.address=db", "server.address=queue", "server.address=x.example", "db.system=redis", "server.address=::1", "server.address=[:]:a:"}
	for range 3000 {
		var spans []testSpan
		for i := range 1 + r.Intn(12) {
			start := r.Int63n(50)
			spans = append(spans, testSpan{at: services[r.Intn(4)], id: fmt.Sprint(i), parent: []string{"", fmt.Sprint(r.Intn(13))}[r.Intn(2)], kind: kinds[r.Intn(5)],
				start: start, end: start + r.Int63n(50), attrs: attrs[r.Intn(len(attrs))], link: []string{"", fmt.Sprint(r.Intn(13))}[r.Intn(2)]})
		}
		m := shopTrace(spans...).byID["t"].Value.(*trace).moves(testAtlas().resolve)
		for _, h := range m.Hops {
			v := m.Visits[h.Visit]
			if h.Sent > v.Start || h.Sent < 0 || h.Done >= 0 && h.Done < v.End || h.To != v.Node || h.From == "" || h.By >= h.Visit || v.End > m.Ms+1 {
				t.Fatalf("%+v\n%+v %+v", spans, h, v)
			}
		}
	}
}

func TestMap(t *testing.T) {
	tr := shopTrace(testSpan{at: "api", id: "a", kind: "server", start: 0, end: 5}, testSpan{at: "api", id: "b", parent: "a", kind: "client", start: 1, end: 2, attrs: "server.address=mail.example"})
	show := func(v mapView) string {
		var b strings.Builder
		for _, n := range v.Nodes {
			fmt.Fprintf(&b, "%s:%s ", n.Key, n.Shape)
		}
		for _, r := range v.Roads {
			fmt.Fprintf(&b, "\n%s>%s %v", r.From, r.To, r.Seen)
		}
		return b.String()
	}
	const roads = "\noutside:shop>shop/api true\nshop/api>shop/db false\nshop/api>x:cloud:mail.example@shop true\nshop/web>shop/api false\nshop/worker>shop/queue false"
	const nodes = "other/db:db outside:shop:caller shop/api:app shop/cache:cache shop/db:db shop/queue:queue shop/web:app shop/worker:app x:cloud:mail.example@shop:cloud "
	v := tr.draw(testAtlas(), -1, false)
	if got := show(v); got != nodes+roads || len(v.Moves) != 0 {
		t.Errorf("%s\n%d moves", got, len(v.Moves))
	}
	if v = tr.draw(testAtlas(), 0, false); len(v.Moves) != 1 || v.Moves[0].ID != "t" || !v.Moves[0].New {
		t.Errorf("moves: %+v", v.Moves)
	}
	if v = tr.draw(testAtlas(), v.Version, false); len(v.Moves) != 0 {
		t.Errorf("moves without a change: %+v", v.Moves)
	}
	for i := range maxMoves + 3 {
		tr.add(origin{"shopweb", "web", "shop"}, otlp.Batch{Spans: []otlp.Span{sp(fmt.Sprint("n", i), "a", "", int64(i), int64(i))}})
	}
	if v = tr.draw(testAtlas(), v.Version, false); len(v.Moves) != maxMoves || v.More != 3 || v.Moves[maxMoves-1].ID != fmt.Sprint("n", maxMoves+2) {
		t.Errorf("%d moves, %d more", len(v.Moves), v.More)
	}
	for i := range maxMoves + 3 { // more spans of the same traces
		tr.add(origin{"shopweb", "web", "shop"}, otlp.Batch{Spans: []otlp.Span{sp(fmt.Sprint("n", i), "b", "a", int64(i), int64(i))}})
	}
	if v = tr.draw(testAtlas(), v.Version, false); len(v.Moves) != maxMoves || v.More != 0 || v.Moves[0].New {
		t.Errorf("%d moves, %d more after a change", len(v.Moves), v.More)
	}
	// Roads stay when their traces are dropped, but not without the places.
	var many []otlp.Span
	for i := range maxSpans {
		many = append(many, sp(fmt.Sprint("m", i), "a", "", 1, 2))
	}
	tr.add(origin{"shopweb", "web", "shop"}, otlp.Batch{Spans: many})
	if got := show(tr.draw(testAtlas(), -1, false)); tr.byID["t"] != nil || got != nodes+roads {
		t.Errorf("after the trace is gone: %s", got)
	}
	gone := newAtlas(testPlaces()[:2], func(string) []api.Port { return nil })
	if got := show(tr.draw(gone, -1, false)); got != "other/db:db shop/web:app " {
		t.Errorf("after the containers are gone: %s", got)
	}
	stopped := testPlaces()[:1]
	stopped[0].State = "exited"
	if v := tr.draw(newAtlas(stopped, func(string) []api.Port { return nil }), -1, false); len(v.Nodes) != 0 {
		t.Errorf("a stopped project is shown: %s", show(v))
	}
}
