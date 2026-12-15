package monitor

import (
	"net/netip"
	"sync"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/kernel"
)

// Sight is a request that has just arrived somewhere. Its spans come seconds
// later, so the map shows this first.
type Sight struct {
	Trace    string
	From, To string  // keys of places
	At       float64 // Unix ms
}

type sighted struct {
	by origin
	kernel.Sighting
}

const maxSighted = 500

// sights passes sightings to the pages that are open now.
type sights struct {
	mu   sync.Mutex
	last []sighted
	end  int // number of all so far; last has those up to it
	subs map[chan struct{}]bool
}

// receive is api.Daemon.OnSightings.
func (s *sights) receive(c *api.Ctr, l []kernel.Sighting) { s.add(originOf(c), l) }

func (s *sights) add(by origin, l []kernel.Sighting) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range l {
		s.last = append(s.last, sighted{by, x})
	}
	s.end += len(l)
	if n := len(s.last) - maxSighted; n > 0 {
		s.last = append([]sighted(nil), s.last[n:]...)
	}
	for ch := range s.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// follow returns a channel that gets a value when something was added, and
// where after has to start.
func (s *sights) follow() (ch chan struct{}, pos int, stop func()) {
	ch = make(chan struct{}, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs == nil {
		s.subs = map[chan struct{}]bool{}
	}
	s.subs[ch] = true
	return ch, s.end, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

func (s *sights) after(pos int) ([]sighted, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sighted(nil), s.last[max(0, len(s.last)-(s.end-pos)):]...), s.end
}

// healthSights keeps back what is seen of health checks, for a page that does
// not show them.
//
// A request for /healthz can also be a part of another request, and only the
// spans tell that for sure. Until they come, the other sightings of the trace
// do: what a health check caused comes from a container that it reached, so a
// sighting from anywhere else belongs to a request that is more than a health
// check. Then the page gets all of the trace, also what was kept back. If
// there is none, the request appears when its spans arrive.
type healthSights struct {
	// The newest traces are in now. It becomes old when it is full.
	now, old map[string]*healthSight
}

type healthSight struct {
	shown   bool            // it is not a health check
	reached map[string]bool // keys of places that the check came to
	kept    []sighted
}

const (
	maxHealthSights = 1000 // traces in each of now and old
	maxKept         = 20   // sightings of a trace
)

// pass returns what the page gets, now that l was seen.
func (h *healthSights) pass(a *atlas, l []sighted) (out []sighted) {
	for _, x := range l {
		t := h.trace(x.Trace)
		if t.shown {
			out = append(out, x)
			continue
		}
		from, to := a.at(x.From), x.by.key()
		if !t.reached[from] && !asksHealth(x.Method, x.Path) {
			out = append(append(out, t.kept...), x)
			*t = healthSight{shown: true}
			continue
		}
		if from != to { // else what it causes cannot be told from its siblings
			if t.reached == nil {
				t.reached = map[string]bool{}
			}
			t.reached[to] = true
		}
		if len(t.kept) < maxKept {
			t.kept = append(t.kept, x)
		}
	}
	return out
}

func (h *healthSights) trace(id string) *healthSight {
	t := h.now[id]
	if t != nil {
		return t
	}
	if t = h.old[id]; t == nil {
		t = &healthSight{}
	}
	if h.now == nil || len(h.now) == maxHealthSights {
		h.now, h.old = map[string]*healthSight{}, h.now
	}
	h.now[id] = t
	return t
}

// place turns sightings into ways on the map.
func (a *atlas) place(l []sighted) []Sight {
	out := []Sight{}
	for _, x := range l {
		to := x.by.key()
		from := a.at(x.From)
		if from == "" {
			from = outsideKey + x.by.Project
		}
		if from != to { // else it is a replica of the service
			out = append(out, Sight{x.Trace, from, to, float64(x.At) / msec})
		}
	}
	return out
}

// at returns the place of the running container with an address, or "".
func (a *atlas) at(ip netip.Addr) string {
	for _, p := range a.places {
		if p.State == "running" && p.Has(ip) {
			return placeKey(p.Project, p.Service)
		}
	}
	return ""
}

// service returns the name of the service with an address, or "".
func (a *atlas) service(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return ""
	}
	for _, p := range a.places {
		if p.State == "running" && p.Has(ip) {
			return p.Service
		}
	}
	return ""
}

// mapmaker keeps an atlas for a moment, as making one takes locks of all
// containers.
type mapmaker struct {
	make  func() *atlas
	atlas *atlas
	made  time.Time
}

func (m *mapmaker) get() *atlas {
	if m.atlas == nil || time.Since(m.made) > time.Second {
		m.atlas, m.made = m.make(), time.Now()
	}
	return m.atlas
}
