package monitor

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/shibukawa/bacon/internal/otlp"
)

func sp(trace, id, parent string, start, end int64) otlp.Span {
	return otlp.Span{Trace: trace, ID: id, Parent: parent, Name: "op " + id, Start: start * msec, End: end * msec}
}

// tree shows the order and depth of the spans.
func tree(t *traces, id string) string {
	_, spans := t.get(id)
	var b strings.Builder
	for _, s := range spans {
		b.WriteString(strings.Repeat(".", s.Depth) + s.ID)
		if s.Orphan {
			b.WriteString("?")
		}
		b.WriteString(" ")
	}
	return strings.TrimSpace(b.String())
}

func TestTraceTree(t *testing.T) {
	for name, c := range map[string]struct {
		spans []otlp.Span
		want  string
	}{
		"children arrive first": {[]otlp.Span{sp("t", "c", "b", 3, 4), sp("t", "b", "a", 2, 5), sp("t", "a", "", 1, 9)}, "a .b ..c"},
		"parallel calls":        {[]otlp.Span{sp("t", "a", "", 0, 9), sp("t", "c", "a", 2, 9), sp("t", "b", "a", 1, 8), sp("t", "d", "b", 5, 6)}, "a .b ..d .c"},
		"missing parent":        {[]otlp.Span{sp("t", "b", "x", 0, 1), sp("t", "a", "", 5, 9), sp("t", "c", "b", 1, 1)}, "a b? .c"},
		"child before parent":   {[]otlp.Span{sp("t", "a", "", 5, 9), sp("t", "b", "a", 4, 6)}, "a .b"},
		"sent twice":            {[]otlp.Span{sp("t", "a", "", 0, 9), sp("t", "a", "", 0, 9)}, "a"},
		"circle":                {[]otlp.Span{sp("t", "b", "a", 1, 2), sp("t", "a", "b", 0, 3), sp("t", "c", "c", 4, 5)}, "a .b c"},
	} {
		s := newTraces()
		for _, x := range c.spans {
			s.add(origin{"1", "web", ""}, otlp.Batch{Spans: []otlp.Span{x}})
		}
		if got := tree(s, "t"); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

func TestTraceList(t *testing.T) {
	s := newTraces()
	s.add(origin{"1", "web", ""}, otlp.Batch{Spans: []otlp.Span{sp("t1", "a", "", 1000, 1010), sp("t2", "a", "", 1001, 1003)}})
	b := sp("t1", "b", "a", 1002, 1030) // work after the answer
	b.Error, b.Service = true, "api"
	c := sp("t1", "c", "gone", 1004, 1005)
	c.Service = "unknown_service:python"
	s.add(origin{"2", "db", ""}, otlp.Batch{Spans: []otlp.Span{b, c}, Dropped: 3})
	l := s.list(traceFilter{limit: 10})
	if len(l.Traces) != 2 || l.Total != 2 || l.Dropped != 3 || fmt.Sprint(l.Services) != "[api db web]" {
		t.Fatalf("list %+v", l)
	}
	if got, want := fmt.Sprintf("%+v", *l.Traces[1]), "{ID:t1 Name:op a Service:web Start:1000 Ms:30 Spans:3 Errors:1 Services:[api db web] Missing:1 Health:false Untraced:false Failed:false}"; got != want {
		t.Errorf("summary\n%s, want\n%s", got, want)
	}
	for name, c := range map[string]struct {
		f    traceFilter
		want string
	}{
		"service":  {traceFilter{service: "api"}, "t1"},
		"duration": {traceFilter{minMs: 5}, "t1"},
		"errors":   {traceFilter{errors: true}, "t1"},
		"name":     {traceFilter{text: "OP A"}, "t2 t1"},
		"id":       {traceFilter{text: "t2"}, "t2"},
		"none":     {traceFilter{service: "x"}, ""},
	} {
		c.f.limit = 10
		var ids []string
		for _, x := range s.list(c.f).Traces {
			ids = append(ids, x.ID)
		}
		if got := strings.Join(ids, " "); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	if l := s.list(traceFilter{limit: 1}); len(l.Traces) != 1 || l.Found != 2 {
		t.Errorf("limit: %+v", l)
	}
}

func TestTraceLimits(t *testing.T) {
	s := newTraces()
	var spans []otlp.Span
	for i := range maxTraceSpans + 5 {
		spans = append(spans, sp("big", fmt.Sprint(i), fmt.Sprint(i-1), int64(i), int64(i)))
	}
	s.add(origin{}, otlp.Batch{Spans: spans})
	if _, v := s.get("big"); len(v) != maxTraceSpans || s.dropped != 5 || v[len(v)-1].Depth != maxTraceSpans-1 {
		t.Errorf("%d spans, %d dropped", len(v), s.dropped)
	}
	for i := range maxSpans {
		s.add(origin{}, otlp.Batch{Spans: []otlp.Span{sp(fmt.Sprint("t", i), "a", "", 1, 2)}})
	}
	if s.spans != maxSpans || len(s.byID) != maxSpans || s.order.Len() != maxSpans || s.byID["big"] != nil {
		t.Errorf("%d spans in %d traces", s.spans, len(s.byID))
	}
	large := sp("", "a", "", 1, 2)
	large.Attrs = []otlp.Attr{{K: "k", V: strings.Repeat("x", 1<<20)}}
	for i := range 100 {
		large.Trace = fmt.Sprint("l", i)
		s.add(origin{}, otlp.Batch{Spans: []otlp.Span{large}})
	}
	size := 0
	for e := s.order.Front(); e != nil; e = e.Next() {
		size += e.Value.(*trace).size
	}
	if s.size > maxTraceBytes || s.size != size || s.byID["l99"] == nil || s.byID["l0"] != nil {
		t.Errorf("size %d, counted %d", s.size, size)
	}
	if !slices.Contains([]int{61, 62, 63}, len(s.byID)) {
		t.Errorf("%d large traces are kept", len(s.byID))
	}
}

func TestOthers(t *testing.T) {
	s := newTraces()
	span := func(trace, id, parent string, from, to int64) otlp.Span {
		x := sp(trace, id, parent, from, to)
		if trace == "mine" {
			x.Used = &otlp.Used{CPU: 3e6, File: 2e6, Read: 10, Written: 20}
		}
		return x
	}
	web, db := origin{"1", "web", ""}, origin{"2", "db", ""}
	s.add(web, otlp.Batch{Spans: []otlp.Span{
		span("mine", "a", "", 100, 200), span("mine", "b", "a", 100, 110), span("mine", "c", "a", 300, 400),
		span("o1", "a", "", 50, 100), // ends when the first starts
		span("o2", "a", "", 90, 105),
		span("o2", "b", "a", 91, 104), // part of the same request
		span("o3", "a", "x", 150, 350),
		span("o4", "a", "", 200, 210), // starts when the first ends
	}})
	s.add(db, otlp.Batch{Spans: []otlp.Span{span("o2", "c", "b", 92, 103)}})
	_, v := s.get("mine")
	for i, want := range []UsedView{{3, 2, 10, 20, 2}, {3, 2, 10, 20, 1}, {3, 2, 10, 20, 1}} {
		if got := v[i].Used; got == nil || *got != want {
			t.Errorf("span %s: %+v, want %+v", v[i].ID, got, want)
		}
	}
	if _, v := s.get("o2"); v[0].Used != nil {
		t.Errorf("not known: %+v", v[0].Used)
	}
}
