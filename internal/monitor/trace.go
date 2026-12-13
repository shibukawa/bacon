package monitor

import (
	"cmp"
	"container/list"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shibukawa/tct/internal/api"
	"github.com/shibukawa/tct/internal/otlp"
)

const (
	maxSpans      = 50_000
	maxTraceSpans = 10_000 // in one trace
	maxTraceBytes = 64 << 20
)

// origin is the container that sent a span. Unlike the content of the span it
// is certain, except for spans that a collector passed on. Those of programs
// that run in no container have no ID.
type origin struct{ ID, Name, Project string }

func originOf(c *api.Ctr) origin {
	return origin{c.ID, c.Service(), c.Config.Labels["com.docker.compose.project"]}
}

type record struct {
	otlp.Span
	from origin
}

// service is the name to show for where the span comes from. SDKs make one up
// if the program has none.
func (r *record) service() string {
	if r.Service == "" || strings.HasPrefix(r.Service, "unknown_service") {
		return r.from.Name
	}
	return r.Service
}

type trace struct {
	id    string
	spans map[string]*record
	size  int
	sum   *Summary            // nil after a change
	gql   map[string]*GraphQL // made with sum

	first   int64  // version of traces when it came
	changed int64  // and at the last change
	seen    []road // nil after a change

	came    time.Time
	checked string // ID of the span that a HEALTHCHECK caused, see probed
	hidden  bool   // it was a health check when summary was called before
}

// traces keeps the latest traces.
type traces struct {
	mu      sync.Mutex
	byID    map[string]*list.Element // of *trace
	order   *list.List               // the first seen first
	spans   int
	size    int
	dropped int
	version int64 // changes with the content

	roads    map[road]bool        // of traces that are gone; false if only health checks used them
	probings map[string][]probing // by container ID, the latest last
	atlas    string               // atlas.id that the roads of the traces are from
}

func newTraces() *traces {
	return &traces{byID: map[string]*list.Element{}, order: list.New(), roads: map[road]bool{}, probings: map[string][]probing{}}
}

func (t *traces) add(from origin, b otlp.Batch) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.version++
	t.dropped += b.Dropped
	for _, s := range b.Spans {
		e := t.byID[s.Trace]
		if e == nil {
			e = t.order.PushBack(&trace{id: s.Trace, spans: map[string]*record{}, first: t.version, came: time.Now()})
			t.byID[s.Trace] = e
		}
		tr := e.Value.(*trace)
		if tr.spans[s.ID] != nil {
			continue // sent again
		}
		if len(tr.spans) == maxTraceSpans {
			t.dropped++
			continue
		}
		n := s.Size()
		rec := &record{s, from}
		tr.spans[s.ID] = rec
		if t.ofCheck(rec) {
			tr.checked = s.ID
		}
		tr.size += n
		tr.sum, tr.seen, tr.changed = nil, nil, t.version
		t.spans++
		t.size += n
	}
	for t.spans > maxSpans || t.size > maxTraceBytes {
		old := t.order.Remove(t.order.Front()).(*trace)
		delete(t.byID, old.id)
		real := len(old.seen) > 0 && !old.summary().Health
		for _, r := range old.seen {
			if _, ok := t.roads[r]; ok || len(t.roads) < maxRoads {
				t.roads[r] = t.roads[r] || real
			}
		}
		t.spans -= len(old.spans)
		t.size -= old.size
	}
}

// Summary is a trace in the list.
type Summary struct {
	ID       string
	Name     string // of the first span
	Service  string
	Start    int64    // Unix ms
	Ms       float64  // from the first start to the last end
	Spans    int      // received so far
	Errors   int      // spans with errors
	Services []string // sorted
	Missing  int      // parents that were not received
	Request  string   `json:",omitempty"` // name of the span, if Name is what GraphQL tells
	Health   bool     `json:",omitempty"` // a health check
	Failed   bool     `json:",omitempty"` // and it did not succeed
}

// SpanView is a span of a trace as the page shows it.
type SpanView struct {
	ID, Parent    string
	Depth         int
	Orphan        bool `json:",omitempty"` // its parent was not received
	Name, Kind    string
	Label         string `json:",omitempty"` // tells more than Name
	Service       string
	Container     string // ID
	ContainerName string
	Scope         string  `json:",omitempty"`
	At, Ms        float64 // since the start of the trace, and the duration
	Error         bool    `json:",omitempty"`
	Message       string  `json:",omitempty"`
	Attrs         []otlp.Attr
	Events        []EventView
	Links         []otlp.Link
	Cut           bool      `json:",omitempty"`
	Used          *UsedView `json:",omitempty"`
	GraphQL       *GraphQL  `json:",omitempty"`
}

// UsedView is what the whole container used during the span.
type UsedView struct {
	CPU, File     float64 // ms
	Read, Written int64
	Others        int // requests of other traces in the container at that time
}

type EventView struct {
	At    float64 // since the start of the trace
	Name  string
	Attrs []otlp.Attr
}

const msec = 1e6 // in ns

// arrange returns the spans as a tree: children follow their parent and are
// sorted by start. Spans whose parent is missing become roots, and so does one
// of those that are each other's parents.
func arrange(spans map[string]*record) (out []*record, depth []int) {
	children := map[string][]*record{}
	var roots, all []*record
	for _, r := range spans {
		all = append(all, r)
		if spans[r.Parent] == nil {
			roots = append(roots, r)
		} else {
			children[r.Parent] = append(children[r.Parent], r)
		}
	}
	order := func(a, b *record) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(b.End, a.End), cmp.Compare(a.ID, b.ID))
	}
	// The real root comes before spans that lost their parent.
	slices.SortFunc(roots, func(a, b *record) int {
		if (a.Parent == "") != (b.Parent == "") {
			if a.Parent == "" {
				return -1
			}
			return 1
		}
		return order(a, b)
	})
	slices.SortFunc(all, order)
	for _, c := range children {
		slices.SortFunc(c, order)
	}
	done := map[string]bool{}
	type item struct {
		r     *record
		depth int
	}
	visit := func(root *record) {
		stack := []item{{root, 0}}
		for len(stack) > 0 {
			i := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if done[i.r.ID] {
				continue
			}
			done[i.r.ID] = true
			out, depth = append(out, i.r), append(depth, i.depth)
			for _, c := range slices.Backward(children[i.r.ID]) {
				stack = append(stack, item{c, i.depth + 1})
			}
		}
	}
	for _, r := range roots {
		visit(r)
	}
	for _, r := range all {
		visit(r) // only what is left
	}
	return out, depth
}

// span returns the start and end of a trace.
func (t *trace) span() (start, end int64) {
	first := true
	for _, r := range t.spans {
		if first || r.Start < start {
			start = r.Start
		}
		if first || r.End > end {
			end = r.End
		}
		first = false
	}
	return start, end
}

func (t *trace) summary() *Summary {
	if t.sum != nil {
		return t.sum
	}
	rs, _ := arrange(t.spans)
	start, end := t.span()
	t.gql = t.graphQL(rs)
	s := &Summary{ID: t.id, Name: first(t.gql[rs[0].ID].label(), rs[0].Name), Service: rs[0].service(), Start: start / msec, Ms: float64(end-start) / msec, Spans: len(rs)}
	if s.Name != rs[0].Name {
		s.Request = rs[0].Name
	}
	missing := map[string]bool{}
	for _, r := range rs {
		if t.failed(r) {
			s.Errors++
		}
		if r.Parent != "" && t.spans[r.Parent] == nil {
			missing[r.Parent] = true
		}
		s.Services = append(s.Services, r.service())
	}
	slices.Sort(s.Services)
	s.Services = slices.Compact(s.Services)
	s.Missing = len(missing)
	s.Health, s.Failed = t.health()
	if t.hidden && !s.Health {
		t.first = t.changed // the page may not know it
	}
	t.hidden = s.Health
	t.sum = s
	return s
}

// failed reports whether there was an error. The status of a request with
// GraphQL does not tell.
func (t *trace) failed(r *record) bool {
	g := t.gql[r.ID]
	return r.Error || g != nil && len(g.Errors) > 0
}

func (t *trace) view() []SpanView {
	t.summary() // finds the operations
	rs, depth := arrange(t.spans)
	start, _ := t.span()
	at := func(ns int64) float64 { return float64(ns-start) / msec }
	out := make([]SpanView, len(rs))
	for i, r := range rs {
		v := SpanView{
			ID: r.ID, Parent: r.Parent, Depth: depth[i], Orphan: r.Parent != "" && t.spans[r.Parent] == nil,
			Name: r.Name, Kind: r.Kind, Service: r.service(), Container: r.from.ID, ContainerName: r.from.Name, Scope: r.Scope,
			At: at(r.Start), Ms: float64(r.End-r.Start) / msec, Error: t.failed(r), Message: r.Message,
			Label: t.gql[r.ID].label(), GraphQL: t.gql[r.ID],
			Attrs: r.Attrs, Links: r.Links, Cut: r.Cut,
		}
		if u := r.Used; u != nil {
			v.Used = &UsedView{CPU: float64(u.CPU) / msec, File: float64(u.File) / msec, Read: u.Read, Written: u.Written}
		}
		for _, e := range r.Events {
			v.Events = append(v.Events, EventView{at(e.At), e.Name, e.Attrs})
		}
		out[i] = v
	}
	return out
}

type traceFilter struct {
	service, text string
	minMs         float64
	errors        bool
	health        bool // also health checks
	limit         int
}

type traceList struct {
	Traces   []*Summary // the latest first
	Found    int        // without the limit
	Total    int
	Dropped  int      // spans over the limits
	Services []string // of all traces
	Left     leftOut  // of Found
}

func (t *traces) list(f traceFilter) traceList {
	t.mu.Lock()
	defer t.mu.Unlock()
	l := traceList{Traces: []*Summary{}, Services: []string{}, Total: len(t.byID), Dropped: t.dropped}
	services := map[string]bool{}
	text := strings.ToLower(f.text)
	for e := t.order.Back(); e != nil; e = e.Prev() {
		s := e.Value.(*trace).summary()
		for _, n := range s.Services {
			services[n] = true
		}
		if f.service != "" && !slices.Contains(s.Services, f.service) || s.Ms < f.minMs || f.errors && s.Errors == 0 ||
			text != "" && !strings.Contains(strings.ToLower(s.Name+"\n"+s.Request), text) && !strings.HasPrefix(s.ID, text) {
			continue
		}
		if s.Health && !f.health {
			l.Left.add(s)
			continue
		}
		if l.Found++; len(l.Traces) < f.limit {
			l.Traces = append(l.Traces, s)
		}
	}
	for n := range services {
		l.Services = append(l.Services, n)
	}
	slices.Sort(l.Services)
	return l
}

func (t *traces) get(id string) (*Summary, []SpanView) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.byID[id]
	if e == nil {
		return nil, nil
	}
	tr := e.Value.(*trace)
	v := tr.view()
	used := map[string]*UsedView{}
	for _, s := range v {
		if s.Used != nil {
			used[s.ID] = s.Used
		}
	}
	if len(used) > 0 {
		t.others(tr, used)
	}
	return tr.summary(), v
}

// others counts the requests of other traces that ran in the same containers
// as spans of tr, at the same time. used has these spans by ID.
func (t *traces) others(tr *trace, used map[string]*UsedView) {
	type times struct{ starts, ends []int64 }
	by := map[string]*times{} // container ID
	for id := range used {
		by[tr.spans[id].from.ID] = &times{}
	}
	for e := t.order.Front(); e != nil; e = e.Next() {
		o := e.Value.(*trace)
		if o == tr {
			continue
		}
		for _, r := range o.spans {
			// The first span in the container stands for the request.
			if p := o.spans[r.Parent]; p == nil || p.from != r.from {
				if c := by[r.from.ID]; c != nil {
					c.starts, c.ends = append(c.starts, r.Start), append(c.ends, r.End)
				}
			}
		}
	}
	for _, c := range by {
		slices.Sort(c.starts)
		slices.Sort(c.ends)
	}
	for id, u := range used {
		r := tr.spans[id]
		c := by[r.from.ID]
		began, _ := slices.BinarySearch(c.starts, r.End)
		ended, _ := slices.BinarySearch(c.ends, r.Start+1)
		u.Others = max(0, began-ended)
	}
}

// has reports whether there are spans of a trace.
func (t *traces) has(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byID[id] != nil
}

func (t *traces) state() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.version
}

func (s *Server) listTraces(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := traceFilter{service: q.Get("service"), text: q.Get("q"), errors: q.Get("error") == "1", health: showHealth(r)}
	f.minMs, _ = strconv.ParseFloat(q.Get("min_ms"), 64)
	if f.limit, _ = strconv.Atoi(q.Get("limit")); f.limit <= 0 || f.limit > 1000 {
		f.limit = 200
	}
	return reply(w, s.traces.list(f))
}

func (s *Server) trace(w http.ResponseWriter, r *http.Request) error {
	sum, spans := s.traces.get(r.PathValue("id"))
	if sum == nil {
		fail(w, 404, "no such trace")
		return nil
	}
	return reply(w, struct {
		*Summary
		Tree []SpanView
	}{sum, spans})
}
