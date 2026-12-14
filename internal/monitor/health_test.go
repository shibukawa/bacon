package monitor

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/otlp"
)

// span makes a span from "KIND NAME | K=V ...".
func span(id, parent, what string) otlp.Span {
	head, attrs, _ := strings.Cut(what, " | ")
	kind, name, _ := strings.Cut(head, " ")
	s := sp("t", id, parent, 1000, 1010)
	s.Name, s.Kind = name, kind
	for kv := range strings.FieldsSeq(attrs) {
		k, v, _ := strings.Cut(kv, "=")
		s.Attrs = append(s.Attrs, otlp.Attr{K: k, V: v})
	}
	return s
}

func TestHealthCheckNames(t *testing.T) {
	for what, want := range map[string]bool{
		// Names alone.
		"server GET /healthz":                  true,
		"server HEAD /livez":                   true,
		"server /readyz":                       true,
		"server GET /readyz/etcd":              true,
		"server GET /api/v1/healthz/":          true,
		"server GET /health":                   true,
		"server GET /health/ready":             true,
		"server GET /actuator/health/liveness": true,
		"server grpc.health.v1.Health/Check":   true,
		"server /grpc.health.v1.Health/Watch":  true,
		"client grpc.health.v1.Health/Check":   true,
		"server GET /":                         false,
		"server GET /healthy-recipes":          false,
		"server GET /health/insurance":         false,
		"server GET /users/5/health":           false,
		"server GET /ping":                     false,
		"server GET /status":                   false,
		"server GET /live":                     false,
		"server POST /health":                  false,
		"server healthz":                       false,
		"server check /healthz":                false,
		"server shop.v1.Health/Check":          false,
		" GET /healthz":                        false, // work inside of a program
		"consumer GET /healthz":                false,
		// Attributes say more than the name.
		"server GET | url.path=/healthz":                                    true,
		"server GET | http.target=/health?full=1":                           true,
		"client GET | url.full=http://api:8080/livez":                       true,
		"client GET | http.url=https://api/healthz?x=/":                     true,
		"client GET | url.full=http://healthz/orders":                       false,
		"server GET /{page} | http.route=/{page} url.path=/health":          true,
		"server GET /healthz | url.path=/orders":                            false,
		"server GET /health | http.request.method=POST":                     false,
		"server request | http.method=GET http.route=/healthz":              true,
		"server Check | rpc.service=grpc.health.v1.Health rpc.method=Check": true,
		"server Check | rpc.method=grpc.health.v1.Health/Check":             true,
		"server POST | url.path=/grpc.health.v1.Health/Check":               true,
		"server Check | rpc.service=shop.Health":                            false,
		"client SELECT | db.system=postgresql db.statement=/healthz":        false,
	} {
		if got := (&record{Span: span("a", "", what)}).healthCheck(); got != want {
			t.Errorf("%s: %v", what, got)
		}
	}
}

func TestHealthTraces(t *testing.T) {
	bad := func(s otlp.Span) otlp.Span { s.Error = true; return s }
	for name, c := range map[string]struct {
		spans  []otlp.Span
		health bool
		failed bool
	}{
		"with what it causes": {[]otlp.Span{span("a", "", "server GET /healthz"), span("b", "a", "client SELECT 1")}, true, false},
		"of another service":  {[]otlp.Span{span("a", "", "client GET | url.full=http://api/healthz"), span("b", "a", "server GET /healthz")}, true, false},
		"caller not known":    {[]otlp.Span{span("b", "gone", "server GET /healthz")}, true, false},
		"in another request":  {[]otlp.Span{span("a", "", "server GET /orders"), span("b", "a", "client GET | url.full=http://api/healthz")}, false, false},
		"next to a request":   {[]otlp.Span{span("a", "gone", "server GET /healthz"), span("b", "gone", "server GET /orders")}, false, false},
		"in a job":            {[]otlp.Span{span("a", "", " poll"), span("b", "a", "client GET | url.full=http://api/healthz")}, false, false},
		"database is down":    {[]otlp.Span{span("a", "", "server GET /healthz"), bad(span("b", "a", "client SELECT 1"))}, true, true},
		"answers 503":         {[]otlp.Span{bad(span("a", "", "server GET /healthz | http.response.status_code=503"))}, true, true},
		"answers 404":         {[]otlp.Span{span("a", "", "server GET /healthz | http.status_code=404")}, true, true},
		"request with error":  {[]otlp.Span{bad(span("a", "", "server GET /orders"))}, false, false},
		"circle":              {[]otlp.Span{span("a", "b", "server GET /healthz"), span("b", "a", "server GET /healthz")}, false, false},
	} {
		s := newTraces()
		s.add(origin{"1", "web", ""}, otlp.Batch{Spans: c.spans})
		if sum, _ := s.get("t"); sum.Health != c.health || sum.Failed != c.failed {
			t.Errorf("%s: health %v, failed %v", name, sum.Health, sum.Failed)
		}
	}
}

func TestCheckPaths(t *testing.T) {
	for command, want := range map[string][]string{
		"curl -f http://localhost/":                                       {"/"},
		"curl -f http://localhost:8080/status?full=1 || exit 1":           {"/status"},
		"/bin/sh -c wget -qO- http://127.0.0.1:${PORT}/up/ >/dev/null":    {"/up"},
		"curl localhost:8080 && curl localhost/b#x":                       {"/", "/b"},
		`node -e fetch('http://[::1]:3000/api').then(r=>process.exit(0))`: {"/api"},
		"curl http://localhost/$NAME":                                     nil,
		"curl http://db/status":                                           nil,
		"curl http://localhost.example/status":                            nil,
		"curl http://mylocalhost/status":                                  nil,
		"pg_isready -h localhost -U app":                                  nil,
	} {
		if got := checkPaths(command); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q, want %q", command, got, want)
		}
	}
}

// Requests of the check of a container are found by when they came and from
// where.
func TestOwnCheck(t *testing.T) {
	web, at := origin{"1", "web", ""}, time.Now()
	request := func(trace, what string, after time.Duration) otlp.Span {
		s := span("a", "", what)
		s.Trace, s.Start, s.End = trace, at.Add(after).UnixNano(), at.Add(after+time.Millisecond).UnixNano()
		return s
	}
	const own = "server GET /up | client.address=127.0.0.1"
	child := request("child", own, time.Second)
	child.Parent = "x"
	spans := []otlp.Span{
		request("check", own, time.Second),
		request("python", "server GET /up | net.peer.ip=::1", time.Second),
		request("outside", "server GET /up | client.address=10.89.0.1", time.Second),
		request("proxied", "server GET /up | network.peer.address=10.89.0.1 client.address=127.0.0.1", time.Second),
		request("unknown", "server GET /up", time.Second),
		request("other", "server GET /orders | client.address=127.0.0.1", time.Second),
		request("post", "server POST /up | client.address=127.0.0.1", time.Second),
		request("before", own, 0), request("after", own, 3*time.Second), child,
	}
	p := probing{at.Add(time.Second).UnixNano(), at.Add(2 * time.Second).UnixNano(), []string{"/up"}}
	for name, run := range map[string]func(*traces){
		"spans first": func(s *traces) {
			s.add(web, otlp.Batch{Spans: spans})
			for e := s.order.Front(); e != nil; e = e.Next() {
				e.Value.(*trace).came = at.Add(time.Second)
			}
			s.list(traceFilter{limit: 100})
			s.probed("2", p) // another container
			if l := s.list(traceFilter{limit: 100}); l.Left.Count != 0 {
				t.Errorf("%d of another container", l.Left.Count)
			}
			s.probed("1", p)
		},
		"check first": func(s *traces) {
			s.probed("1", p)
			s.add(web, otlp.Batch{Spans: spans})
		},
	} {
		s := newTraces()
		run(s)
		var got []string
		for _, x := range s.list(traceFilter{limit: 100, health: true}).Traces {
			if x.Health {
				got = append(got, x.ID)
			}
		}
		if strings.Join(got, " ") != "python check" {
			t.Errorf("%s: %q", name, got)
		}
	}
	s := newTraces()
	for i := range int64(maxProbings + 5) {
		s.probed("1", probing{i, i, nil})
	}
	if l := s.probings["1"]; len(l) != maxProbings || l[0].end != 5 {
		t.Errorf("%d kept", len(l))
	}
	s.probed("2", probing{probingAge * 2, probingAge * 2, nil})
	if len(s.probings) != 1 {
		t.Error("a container that is gone is kept")
	}
}

func TestHealthLeftOut(t *testing.T) {
	s := newTraces()
	add := func(trace string, at int64, failed bool, x otlp.Span) {
		x.Trace, x.Start, x.End, x.Error = trace, at*msec, (at+5)*msec, failed
		s.add(origin{"shopapi", "api", "shop"}, otlp.Batch{Spans: []otlp.Span{x}})
	}
	add("real", 10, false, span("a", "", "server GET /orders"))
	add("h1", 20, false, span("a", "", "server GET /healthz"))
	add("h2", 40, true, span("a", "", "server GET /healthz"))
	add("h3", 30, true, span("a", "", "server GET /healthz"))

	l := s.list(traceFilter{limit: 10})
	if len(l.Traces) != 1 || l.Found != 1 || l.Total != 4 || l.Left.Count != 3 || l.Left.Failed != 2 || l.Left.Last.ID != "h2" {
		t.Errorf("%+v", l)
	}
	if l := s.list(traceFilter{limit: 10, errors: true}); l.Found != 0 || l.Left.Count != 2 {
		t.Errorf("with errors: %+v", l)
	}
	if l := s.list(traceFilter{limit: 10, health: true}); l.Found != 4 || l.Left.Count != 0 {
		t.Errorf("all: %+v", l)
	}

	v := s.draw(testAtlas(), 0, false)
	if len(v.Moves) != 1 || v.Moves[0].ID != "real" || v.More != 0 || strings.Join(v.Left, " ") != "h2 h3 h1" && strings.Join(v.Left, " ") != "h3 h2 h1" {
		t.Errorf("map: %+v, left %v", v.Moves, v.Left)
	}
	if v := s.draw(testAtlas(), 0, true); len(v.Moves) != 4 || len(v.Left) != 0 {
		t.Errorf("map of all: %d, left %v", len(v.Moves), v.Left)
	}

	// Roads that only health checks use, also when their traces are gone.
	s = newTraces()
	add("h1", 20, false, span("a", "", "server GET /healthz"))
	seen := func(health bool) (n int) {
		for _, r := range s.draw(testAtlas(), -1, health).Roads {
			if r.Seen {
				n++
			}
		}
		return n
	}
	for range 2 {
		if seen(false) != 0 || seen(true) != 1 {
			t.Errorf("roads: %d, with health checks %d", seen(false), seen(true))
		}
		large := span("x", "", "server GET /healthz | k="+strings.Repeat("x", maxTraceBytes))
		large.Trace = "large"
		s.add(origin{"2", "db", ""}, otlp.Batch{Spans: []otlp.Span{large}})
	}

	// More spans show that it was a part of another request.
	s = newTraces()
	add("t", 20, false, span("b", "a", "server GET /healthz"))
	v = s.draw(testAtlas(), 0, false)
	if len(v.Moves) != 0 || len(v.Left) != 1 {
		t.Errorf("%+v", v)
	}
	add("t", 10, false, span("a", "", "server GET /orders"))
	if v = s.draw(testAtlas(), v.Version, false); len(v.Moves) != 1 || !v.Moves[0].New {
		t.Errorf("%+v", v)
	}
}
