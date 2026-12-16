package monitor

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/kernel"
)

// The kernels of the containers tell how much went through their TCP
// connections, and when. That belongs to a hop only where it is clear which
// connection carried it:
//
//   - A request with a trace that arrived in a container was seen on its
//     connection, see kernel.Sighting.Conn.
//   - Otherwise only one connection between the two places may be busy in the
//     time of the hop. If there are more, the data stays unknown.

// Flow is data that went one way of a hop without a pause. Times are in ms
// since the start of the trace.
type Flow struct {
	At, Ms float64
	Bytes  int64
}

const (
	maxBursts   = 5000 // kept of each place
	maxArrivals = 5000 // requests with a trace whose connections are kept
	maxHopFlows = 100  // of each way of a hop; the last has the rest
	slack       = 0.05 // ms that times of the kernels and of the spans may differ
	lead        = 20.0 // ms that a request may arrive before its span starts
	grace       = 50.0 // ms that the answer may go on after the hop ended
)

type flowed struct {
	ctr string // ID of the container
	kernel.Burst
}

// arrival is a request with a trace that arrived on a connection.
type arrival struct {
	trace, parent string
	place, ctr    string
	conn          uint64
	at            int64 // Unix ns
}

// flows keeps what went through the connections of the containers lately.
type flows struct {
	mu       sync.Mutex
	by       map[string][]flowed // by key of the place, the oldest first
	arrivals []arrival           // the oldest first
	links    map[link]bool       // connections that carried data
}

// link is a TCP connection of a place with another address, in the direction
// of the call: incoming if the other side connected.
type link struct {
	place    string
	peer     netip.Addr
	incoming bool
}

const maxLinks = 2000

// receive is api.Daemon.OnBursts.
func (f *flows) receive(c *api.Ctr, l []kernel.Burst) { f.add(originOf(c), l) }

func (f *flows) add(by origin, l []kernel.Burst) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.by == nil {
		f.by = map[string][]flowed{}
	}
	k := by.key()
	list := f.by[k]
	for _, b := range l {
		list = append(list, flowed{by.ID, b})
		if ip := b.Peer.Addr().Unmap(); ip.IsValid() && !ip.IsLoopback() {
			if f.links == nil {
				f.links = map[link]bool{}
			}
			if l := (link{k, ip, b.Incoming}); f.links[l] || len(f.links) < maxLinks {
				f.links[l] = true
			}
		}
	}
	if n := len(list) - maxBursts; n > 0 {
		list = append([]flowed(nil), list[n:]...)
	}
	f.by[k] = list
}

// saw keeps the connections of requests that arrived, see api.Daemon.OnSightings.
func (f *flows) saw(c *api.Ctr, l []kernel.Sighting) { f.arrive(originOf(c), l) }

func (f *flows) arrive(by origin, l []kernel.Sighting) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range l {
		if x.Conn != 0 {
			f.arrivals = append(f.arrivals, arrival{x.Trace, x.Parent, by.key(), by.ID, x.Conn, x.At})
		}
	}
	if n := len(f.arrivals) - maxArrivals; n > 0 {
		f.arrivals = append([]arrival(nil), f.arrivals[n:]...)
	}
}

// answer returns the end of the first answer that the container of by sent
// on the connection conn after a request arrived at at (Unix ns), once it
// went out completely.
func (f *flows) answer(by origin, conn uint64, at int64) (int64, bool) {
	if f == nil || conn == 0 {
		return 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var first *flowed
	list := f.by[by.key()]
	for i := len(list) - 1; i >= 0; i-- { // the newest first
		b := &list[i]
		if b.End < at {
			break // older ones came before the request
		}
		if b.ctr == by.ID && b.Conn == conn && b.Out && b.Start >= at-int64(slack*msec) {
			first = b
		}
	}
	if first == nil {
		return 0, false
	}
	return first.End, true
}

// roads returns the calls between places that their connections show, also
// of programs that send no traces, such as to a database.
func (f *flows) roads(a *atlas) []road {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []road
	for l := range f.links {
		other := a.at(l.peer)
		if other == "" || other == l.place {
			continue
		}
		if l.incoming {
			out = append(out, road{other, l.place})
		} else {
			out = append(out, road{l.place, other})
		}
	}
	return out
}

// inside reports whether k is the place of containers, not something outside.
func inside(k string) bool {
	return !strings.HasPrefix(k, outsideKey) && !strings.HasPrefix(k, externalKey)
}

// carry adds to the hops of m what went through their connections, where
// that is clear.
func (f *flows) carry(m *Moves, a *atlas) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ms := func(ns int64) float64 { return float64(ns-m.start) / msec }
	for i := range m.Hops {
		h := &m.Hops[i]
		if h.Orphan || h.From == h.To {
			continue
		}
		v := m.Visits[h.Visit]
		lo, hi := h.Sent, max(h.Done, v.End)
		// is tells whether an address is that of a place.
		is := func(k string) func(netip.Addr) bool {
			return func(ip netip.Addr) bool {
				at := a.at(ip.Unmap())
				return at == k || at == "" && !inside(k)
			}
		}
		var turn []flowed
		server := false
		if inside(h.To) {
			if c := f.arrived(m.ID, h.parent, h.To); c != nil {
				turn, server = f.turn(f.by[h.To], c, ms, hi), true
			} else if !inside(h.From) {
				turn, server = f.answered(f.by[h.To], is(h.From), ms, lo, hi), true
			}
		}
		if turn == nil && inside(h.From) {
			turn = f.called(f.by[h.From], is(h.To), ms, lo, hi)
		}
		for _, b := range turn {
			x := Flow{At: ms(b.Start), Ms: float64(b.End-b.Start) / msec, Bytes: b.Bytes}
			if b.Out == server {
				h.Back = addFlow(h.Back, x)
			} else {
				h.Go = addFlow(h.Go, x)
			}
		}
	}
}

func addFlow(l []Flow, x Flow) []Flow {
	if len(l) < maxHopFlows {
		return append(l, x)
	}
	last := &l[len(l)-1]
	last.Ms, last.Bytes = x.At+x.Ms-last.At, last.Bytes+x.Bytes
	return l
}

// arrived finds where the request of a hop came in.
func (f *flows) arrived(trace, parent, place string) *arrival {
	if parent == "" {
		return nil
	}
	for i := len(f.arrivals) - 1; i >= 0; i-- {
		if c := &f.arrivals[i]; c.trace == trace && c.parent == parent && c.place == place {
			return c
		}
	}
	return nil
}

// turn returns a request that arrived, and its answer: the data on its
// connection until the next request.
func (f *flows) turn(list []flowed, c *arrival, ms func(int64) float64, hi float64) []flowed {
	var on []flowed
	for _, b := range list {
		if b.ctr == c.ctr && b.Conn == c.conn && b.Incoming && !b.Shared && ms(b.Start) <= hi+grace {
			on = append(on, b)
		}
	}
	slices.SortFunc(on, byStart)
	// The request is the last that came before it was seen.
	first := -1
	for i, b := range on {
		if !b.Out && b.Start <= c.at {
			first = i
		}
	}
	if first < 0 {
		return nil
	}
	return answer(on[first:], ms, hi)
}

func byStart(a, b flowed) int { return cmp.Compare(a.Start, b.Start) }

// answer returns the request at the start of l and the answer to it, which
// end where the next request starts. That is only after hi, the end of the
// hop: before, the client goes on with the request after an interim answer,
// like 100 Continue of HTTP.
func answer(l []flowed, ms func(int64) float64, hi float64) []flowed {
	for i, b := range l {
		if i > 0 && b.Out == l[0].Out && l[i-1].Out != b.Out && ms(b.Start) > hi+slack {
			return l[:i]
		}
	}
	return l
}

type connKey struct {
	ctr  string
	conn uint64
}

// byConn returns the bursts that match by connection, each sorted, or nil
// if one of them carries several requests at a time.
func byConn(list []flowed, match func(flowed) bool) map[connKey][]flowed {
	conns := map[connKey][]flowed{}
	for _, b := range list {
		if !match(b) {
			continue
		}
		if b.Shared {
			return nil
		}
		k := connKey{b.ctr, b.Conn}
		conns[k] = append(conns[k], b)
	}
	for _, l := range conns {
		slices.SortFunc(l, byStart)
	}
	return conns
}

// interim is the size of answers that a request goes on after.
const interim = 100

// answered returns the data of a request from outside to a container, if
// only one connection could have carried it. The request arrives a little
// before its span starts, after the answer to an earlier one on the same
// connection, if any.
func (f *flows) answered(list []flowed, from func(netip.Addr) bool, ms func(int64) float64, lo, hi float64) []flowed {
	conns := byConn(list, func(b flowed) bool {
		return b.Incoming && from(b.Peer.Addr()) && ms(b.End) >= lo-lead && ms(b.Start) <= hi+grace
	})
	var on []flowed
	for _, l := range conns {
		start := -1
		for i, b := range l {
			if ms(b.Start) > lo+slack {
				break
			}
			if b.Out && b.Bytes > interim {
				start = -1
			} else if !b.Out && start < 0 {
				start = i
			}
		}
		if start < 0 {
			continue
		}
		if on != nil {
			return nil
		}
		on = l[start:]
	}
	if on == nil {
		return nil
	}
	return answer(on, ms, hi)
}

// called returns the data of a call that a container made, if only one
// connection was busy in its time: from the first request in that time on.
// It returns nil if a request began before.
func (f *flows) called(list []flowed, to func(netip.Addr) bool, ms func(int64) float64, lo, hi float64) []flowed {
	conns := byConn(list, func(b flowed) bool {
		return !b.Incoming && to(b.Peer.Addr()) && ms(b.End) >= lo-slack && ms(b.Start) <= hi+grace
	})
	var on []flowed
	for _, l := range conns {
		// Before the request is at most the end of an earlier answer.
		for len(l) > 0 && !l[0].Out {
			l = l[1:]
		}
		if len(l) == 0 || ms(l[0].Start) > hi+slack { // a request after it
			continue
		}
		if on != nil || ms(l[0].Start) < lo-slack {
			return nil
		}
		on = l
	}
	if on == nil {
		return nil
	}
	return answer(on, ms, hi)
}
