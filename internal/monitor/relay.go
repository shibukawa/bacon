package monitor

import (
	"cmp"
	"context"
	"strings"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/otlp"
)

// A collector in a container passes on spans of others. Where those ran is
// only known from what the SDKs say about it, and to look that up takes locks
// of the containers, which must not happen in api.Daemon.OnSpans.

type relayed struct {
	by origin // the collector
	otlp.Batch
}

// receive is api.Daemon.OnSpans.
func (s *Server) receive(c *api.Ctr, b otlp.Batch) {
	if !b.Relayed {
		s.traces.add(originOf(c), b)
		return
	}
	select {
	case s.relayed <- relayed{originOf(c), b}:
	default:
		s.traces.add(origin{}, otlp.Batch{Dropped: b.Dropped + len(b.Spans)})
	}
}

func (s *Server) sortRelayed(ctx context.Context) {
	for {
		select {
		case b := <-s.relayed:
			places := s.hub.d.Places()
			for from, b := range split(places, b) {
				s.measure(from, b.Spans)
				s.traces.add(from, b)
			}
		case <-ctx.Done():
			return
		}
	}
}

// measure asks the container of relayed spans what it used meanwhile. For other
// spans it has said so itself.
func (s *Server) measure(from origin, spans []otlp.Span) {
	c, err := s.hub.d.Lookup(from.ID)
	if from.ID == "" || len(spans) == 0 || err != nil {
		return
	}
	times := make([][2]int64, len(spans))
	for i, x := range spans {
		times[i] = [2]int64{x.Start, x.End}
	}
	used, err := c.UsedIn(times)
	if err != nil {
		return
	}
	for i := range spans {
		spans[i].Used = used[i]
	}
}

// split finds out who sent the spans.
func split(places []api.Place, in relayed) map[origin]otlp.Batch {
	out := map[origin]otlp.Batch{in.by: {Dropped: in.Dropped}}
	type who struct {
		otlp.Sender
		service string
	}
	known := map[who]origin{}
	for _, s := range in.Spans {
		w := who{service: s.Service}
		if s.From != nil {
			w.Sender = *s.From
		}
		s.From = nil
		from, ok := known[w]
		if !ok {
			from = sender(places, in.by, w.Sender, w.service)
			known[w] = from
		}
		b := out[from]
		b.Spans = append(b.Spans, s)
		out[from] = b
	}
	return out
}

// sender looks for the container in which a program ran. Running ones and
// those of the collector's project come first. Without any the program is
// outside: it has a name but no ID.
func sender(places []api.Place, by origin, w otlp.Sender, service string) origin {
	find := func(is func(p api.Place) bool) (o origin, ok bool) {
		best := 0
		for _, p := range places {
			if !is(p) {
				continue
			}
			n := 1
			if p.Project == by.Project {
				n += 2
			}
			if p.State == "running" {
				n++
			}
			if n > best {
				best, o = n, origin{p.ID, p.Service, p.Project}
			}
		}
		return o, best > 0
	}
	if w.Container != "" {
		if o, ok := find(func(p api.Place) bool { return len(w.Container) >= 12 && strings.HasPrefix(p.ID, w.Container) }); ok {
			return o
		}
	}
	if w.Host != "" {
		if o, ok := find(func(p api.Place) bool { return p.Hostname == w.Host }); ok {
			return o
		}
	}
	if service != "" {
		if o, ok := find(func(p api.Place) bool { return p.Service == service || p.Name == service }); ok {
			return o
		}
	}
	return origin{Name: cmp.Or(service, w.Host, "unknown"), Project: by.Project}
}
