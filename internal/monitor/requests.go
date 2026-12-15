package monitor

import (
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shibukawa/bacon/internal/httptap"
)

// The HTTP requests that containers received are kept with the files, each with
// its answer (see httptap.KindRequest). A request belongs to the span of the
// server that handled it: the one whose parent the header traceparent names,
// or, without that header, the server span that started in the container at
// that time with the same method and path. Files belong to the span of their
// request.

const (
	keptRequests = 2000
	// linkTime is how long the span of a request is looked for. SDKs send
	// spans some seconds after the end of a request.
	linkTime = time.Minute
	// A span starts after its request arrived.
	spanBefore, spanAfter = 5.0, 100.0 // ms
)

// spanRef names a span.
type spanRef struct{ trace, span string }

// linkRequests looks for the spans of requests that have none yet.
func (s *Server) linkRequests() {
	type ask struct {
		f                     *keptFile
		ctr, header, how, url string
		at                    int64
	}
	var asks []ask
	s.files.mu.Lock()
	for _, f := range s.files.files {
		if f.Kind == httptap.KindRequest && !f.linked {
			asks = append(asks, ask{f, f.by.ID, f.Trace, f.Method, f.Path, f.At})
		}
	}
	s.files.mu.Unlock()
	if len(asks) == 0 {
		return
	}
	found := make([]spanRef, len(asks))
	s.traces.mu.Lock()
	for i, a := range asks {
		found[i] = s.traces.serverSpan(a.ctr, a.header, a.how, a.url, a.at)
	}
	s.traces.mu.Unlock()
	now := time.Now().UnixMilli()
	s.files.mu.Lock()
	for i, a := range asks {
		if found[i].span != "" {
			a.f.span, a.f.linked = found[i], true
		} else if now-a.at > linkTime.Milliseconds() {
			a.f.linked = true
		}
	}
	s.files.mu.Unlock()
}

// serverSpan finds the span of a request that arrived in a container at a time
// in Unix ms, see the start of this file. t.mu is held.
func (t *traces) serverSpan(container, header, method, path string, at int64) spanRef {
	if p := strings.Split(header, "-"); len(p) >= 4 && len(p[1]) == 32 {
		e := t.byID[p[1]]
		if e == nil {
			return spanRef{}
		}
		tr := e.Value.(*trace)
		var other *record
		for _, r := range tr.spans {
			if r.Parent == p[2] && r.from.ID == container {
				if r.Kind == "server" {
					return spanRef{tr.id, r.ID}
				}
				other = r
			}
		}
		if other != nil {
			return spanRef{tr.id, other.ID}
		}
		if tr.spans[p[2]] != nil { // the server sends no spans: that of the caller
			return spanRef{tr.id, p[2]}
		}
		return spanRef{}
	}
	var best spanRef
	near := spanAfter + 1
	for e := t.order.Back(); e != nil; e = e.Prev() {
		tr := e.Value.(*trace)
		if tr.came.UnixMilli() < at-linkTime.Milliseconds() {
			break
		}
		for _, r := range tr.spans {
			if r.from.ID != container || r.Kind != "server" {
				continue
			}
			d := float64(r.Start)/msec - float64(at)
			if d < -spanBefore || d > spanAfter || abs(d) >= near {
				continue
			}
			if m := r.attr("http.request.method", "http.method"); m != "" && m != method {
				continue
			}
			if p := r.urlPath(); p != "" && p != path {
				continue
			}
			best, near = spanRef{tr.id, r.ID}, abs(d)
		}
	}
	return best
}

func abs(x float64) float64 { return max(x, -x) }

// urlPath returns the path that a span of a server names, or "".
func (r *record) urlPath() string {
	if p := r.attr("url.path"); p != "" {
		return p
	}
	p, _, _ := strings.Cut(r.attr("http.target"), "?")
	return p
}

// route returns the attribute http.route of a span, or "".
func (t *traces) route(ref spanRef) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.byID[ref.trace]
	if e == nil {
		return ""
	}
	if r := e.Value.(*trace).spans[ref.span]; r != nil {
		return r.attr("http.route")
	}
	return ""
}

// params returns the values of the parameters of a route of a web framework,
// like /files/<id>, /files/<int:id>, /files/{id}, /files/:id or /files/*rest,
// in a path. The last one may take the rest of the path.
func params(route, path string) (out [][2]string) {
	rs, ps := strings.Split(strings.Trim(route, "/"), "/"), strings.Split(strings.Trim(path, "/"), "/")
	for i, seg := range rs {
		name, rest := param(seg)
		if name == "" {
			continue
		}
		if i >= len(ps) {
			break
		}
		v := ps[i]
		if rest {
			v = strings.Join(ps[i:], "/")
		}
		if u, err := url.PathUnescape(v); err == nil {
			v = u
		}
		out = append(out, [2]string{name, v})
		if rest {
			break
		}
	}
	return out
}

// param returns the name of a parameter in a part of a route, or "", and
// whether it takes the rest of the path.
func param(seg string) (name string, rest bool) {
	switch {
	case strings.HasPrefix(seg, "<") && strings.HasSuffix(seg, ">"): // Flask: <id>, <int:id>, <path:p>
		kind, name, ok := strings.Cut(seg[1:len(seg)-1], ":")
		if !ok {
			return kind, false
		}
		return name, kind == "path"
	case strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}"): // {id}, {id:[0-9]+}, {rest...}, {p:path}
		name, pattern, _ := strings.Cut(seg[1:len(seg)-1], ":")
		if n, ok := strings.CutSuffix(name, "..."); ok {
			return n, true
		}
		return name, pattern == "path" || pattern == ".*" || pattern == ".+"
	case strings.HasPrefix(seg, ":"): // :id, :id?
		return strings.TrimSuffix(seg[1:], "?"), false
	case strings.HasPrefix(seg, "*"): // *rest
		if seg == "*" {
			return "*", true
		}
		return seg[1:], true
	}
	return "", false
}

// RequestView is an HTTP request and its answer.
type RequestView struct {
	FileView
	Query        string              `json:",omitempty"`
	Header       map[string][]string `json:",omitempty"`
	AnswerHeader map[string][]string `json:",omitempty"`
	Fields       []httptap.Field     `json:",omitempty"`
	Body         string              `json:",omitempty"`
	AnswerBody   string              `json:",omitempty"`
	BodySize     int64
	AnswerSize   int64
	Ms           float64
	Route        string      `json:",omitempty"`
	Params       [][2]string `json:",omitempty"`
	Files        []FileView
}

func (s *Server) request(w http.ResponseWriter, r *http.Request) error {
	s.linkRequests()
	s.files.name(s.atlas)
	key := r.PathValue("id")
	s.files.mu.Lock()
	var v *RequestView
	for _, f := range s.files.files {
		if f.Kind == httptap.KindRequest && f.key() == key {
			v = &RequestView{FileView: f.view(), Query: f.Query, Header: f.Header, AnswerHeader: f.AnswerHeader, Fields: f.Fields,
				Body: f.Body, AnswerBody: f.AnswerBody, BodySize: f.BodySize, AnswerSize: f.AnswerSize, Ms: f.Ms, Files: []FileView{}}
		}
	}
	if v != nil {
		for _, f := range s.files.files {
			if f.Kind != httptap.KindRequest && f.Exchange != 0 && fileKey(f.by.ID, f.Exchange) == key {
				fv := f.view()
				fv.Trace, fv.Span = v.Trace, v.Span
				v.Files = append(v.Files, fv)
			}
		}
	}
	s.files.mu.Unlock()
	if v == nil {
		fail(w, 404, "this request was deleted with the log from that time")
		return nil
	}
	if v.Span != "" {
		if v.Route = s.traces.route(spanRef{v.Trace, v.Span}); v.Route != "" {
			v.Params = params(v.Route, v.Path)
		}
	}
	if v.Trace != "" && !s.traces.has(v.Trace) {
		v.Trace, v.Span = "", ""
	}
	return reply(w, v)
}

// SpanFiles is what was kept of the request that a span handled.
type SpanFiles struct {
	Request string     // ID of the request
	Files   []FileLink `json:",omitempty"`
}

// FileLink names a file.
type FileLink struct{ ID, Name, Kind string }

// ofTrace returns what was kept of the requests of a trace, by span.
func (s *Server) ofTrace(id string) map[string]*SpanFiles {
	s.linkRequests()
	out := map[string]*SpanFiles{}
	s.files.mu.Lock()
	defer s.files.mu.Unlock()
	byKey := map[string]*SpanFiles{}
	for _, f := range s.files.files {
		if f.Kind == httptap.KindRequest && f.span.trace == id {
			sf := &SpanFiles{Request: f.key()}
			out[f.span.span], byKey[f.key()] = sf, sf
		}
	}
	for _, f := range s.files.files {
		if sf := byKey[fileKey(f.by.ID, f.Exchange)]; f.Kind != httptap.KindRequest && f.Exchange != 0 && sf != nil {
			sf.Files = append(sf.Files, FileLink{f.key(), f.Name, f.Kind})
		}
	}
	return out
}
