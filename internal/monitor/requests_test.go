package monitor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/httptap"
	"github.com/shibukawa/bacon/internal/otlp"
)

func TestParams(t *testing.T) {
	for _, c := range []struct{ route, path, want string }{
		{"/files/<id>", "/files/42", "[[id 42]]"},
		{"/files/<int:id>/share", "/files/42/share", "[[id 42]]"},
		{"/raw/<path:name>", "/raw/a/b%20c.txt", "[[name a/b c.txt]]"},
		{"/users/{user}/items/{item}", "/users/7/items/x", "[[user 7] [item x]]"},
		{"/static/{rest...}", "/static/css/a.css", "[[rest css/a.css]]"},
		{"/v1/:id", "/v1/abc", "[[id abc]]"},
		{"/assets/*file", "/assets/img/a.png", "[[file img/a.png]]"},
		{"/health", "/health", "[]"},
		{"/files/<id>", "/files", "[]"},
	} {
		if got := fmt.Sprint(params(c.route, c.path)); got != c.want {
			t.Errorf("%s %s: %s, want %s", c.route, c.path, got, c.want)
		}
	}
}

func TestLinkRequests(t *testing.T) {
	const tid = "0af7651916cd43dd8448eb211c80319c"
	api := origin{"apictr", "api", "shop"}
	s := &Server{traces: newTraces()}
	span := func(id, parent string, start int64, attrs ...string) otlp.Span {
		x := sp(tid, id, parent, start, start+5)
		x.Kind = "server"
		for _, kv := range attrs {
			k, v, _ := strings.Cut(kv, "=")
			x.Attrs = append(x.Attrs, otlp.Attr{K: k, V: v})
		}
		return x
	}
	now := time.Now().UnixMilli()
	s.traces.add(api, otlp.Batch{Spans: []otlp.Span{
		span("c", "b", now+1, "http.request.method=GET", "url.path=/files/42", "http.route=/files/{id}"),
		span("o", "", now+20, "http.request.method=POST", "url.path=/upload"),
		span("p", "", now+21, "http.request.method=POST", "url.path=/other"),
	}})
	keep := func(f httptap.File) { s.files.add(api, f) }
	keep(httptap.File{ID: 1, Kind: httptap.KindRequest, At: now, Method: "GET", Path: "/files/42", Trace: "00-" + tid + "-b-01"})
	keep(httptap.File{ID: 2, Kind: "pdf", Name: "a.pdf", Exchange: 1})
	keep(httptap.File{ID: 3, Kind: httptap.KindRequest, At: now + 18, Method: "POST", Path: "/upload"}) // no header
	keep(httptap.File{ID: 4, Kind: httptap.KindRequest, At: now + 18, Method: "DELETE", Path: "/upload"})
	keep(httptap.File{ID: 5, Kind: httptap.KindRequest, At: now, Method: "GET", Path: "/x", Trace: "00-" + strings.Repeat("1", 32) + "-b-01"})

	kept := s.ofTrace(tid)
	var got []string
	for _, id := range []string{"c", "o", "p"} {
		if k := kept[id]; k != nil {
			got = append(got, fmt.Sprint(id, " ", k.Request, " ", k.Files))
		}
	}
	if want := "[c apictr-1 [{apictr-2 a.pdf pdf}] o apictr-3 []]"; fmt.Sprint(got) != want {
		t.Errorf("got %v, want %s", got, want)
	}
	// Those not found are looked for again, until it is too late.
	s.files.mu.Lock()
	for _, f := range s.files.files {
		if f.Kind == httptap.KindRequest && (f.ID == 4 || f.ID == 5) && f.linked {
			t.Errorf("%d gave up early", f.ID)
		}
	}
	s.files.mu.Unlock()
	if r := s.traces.route(spanRef{tid, "c"}); r != "/files/{id}" {
		t.Errorf("route %q", r)
	}
}
