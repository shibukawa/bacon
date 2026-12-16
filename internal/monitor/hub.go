// Package monitor is the built-in web page that shows what the containers of
// bacon serve do. It only reads.
package monitor

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/api"
	"github.com/shibukawa/bacon/internal/shim"
)

const (
	history      = time.Hour
	slowInterval = 5 * time.Second // between samples
	fastInterval = time.Second     // while somebody looks
)

// Point is the resource use of a container over the time since the point
// before.
type Point struct {
	T       int64   `json:"t"`   // end, Unix ms
	CPU     float64 `json:"cpu"` // CPUs in use
	Mem     uint64  `json:"mem"` // bytes
	Read    float64 `json:"r"`   // file I/O in bytes per second
	Write   float64 `json:"w"`
	Rx      float64 `json:"rx"` // traffic in bytes per second
	Tx      float64 `json:"tx"`
	Threads int     `json:"th"`
}

// sample is what a container reports.
type sample struct {
	at  time.Time
	run time.Time // when the run started
	st  shim.Stats
}

// since returns the use between two samples, or false if the counters were
// reset in between.
func (s sample) since(prev sample) (Point, bool) {
	d := s.at.Sub(prev.at).Seconds()
	if prev.at.IsZero() || d <= 0 || !s.run.Equal(prev.run) {
		return Point{}, false
	}
	reset := false
	rate := func(now, before uint64) float64 {
		if now < before {
			reset = true
			return 0
		}
		return float64(now-before) / d
	}
	p := Point{
		T: s.at.UnixMilli(), Mem: s.st.Used, Threads: s.st.Threads,
		CPU:  rate(uint64(cpu(s.st)), uint64(cpu(prev.st))) / 1e9,
		Read: rate(s.st.ReadBytes, prev.st.ReadBytes), Write: rate(s.st.WriteBytes, prev.st.WriteBytes),
		Rx: rate(s.st.RxBytes, prev.st.RxBytes), Tx: rate(s.st.TxBytes, prev.st.TxBytes),
	}
	return p, !reset
}

// cpu is the CPU time without the time that threads waited for files of the
// host, which the kernel of the container cannot tell from work of its own in
// /proc.
func cpu(s shim.Stats) int64 { return s.UserNs + s.SysNs - s.FileNs }

// series is the history of a container.
type series struct {
	busy atomic.Bool // a sample is being taken

	mu     sync.Mutex
	last   sample
	points []Point // oldest first
	ports  []api.Port
}

func (s *series) add(n sample, ports []api.Port) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := n.since(s.last); ok {
		s.points = append(s.points, p)
		old := n.at.Add(-history).UnixMilli()
		i := sort.Search(len(s.points), func(i int) bool { return s.points[i].T >= old })
		s.points = s.points[i:] // append moves them to a new array from time to time
	}
	s.last, s.ports = n, ports
}

// after returns the points later than t (Unix ms).
func (s *series) after(t int64) []Point {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := sort.Search(len(s.points), func(i int) bool { return s.points[i].T > t })
	return append([]Point{}, s.points[i:]...)
}

// hub samples all running containers.
type hub struct {
	d       *api.Daemon
	viewers atomic.Int32 // open pages
	keep    func(*api.Ctr)

	mu     sync.Mutex
	series map[string]*series // by container ID
}

func (h *hub) run(ctx context.Context) {
	tick := time.NewTicker(fastInterval)
	defer tick.Stop()
	var last time.Time
	for {
		if h.viewers.Load() > 0 || time.Since(last) >= slowInterval-fastInterval/2 {
			last = time.Now()
			h.sample()
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// sample starts taking a sample of each container. A container that does not
// answer must not hold up the others, so nothing waits here.
func (h *hub) sample() {
	live := map[string]bool{}
	for _, c := range h.d.Containers() {
		live[c.ID] = true
		i := c.Info()
		if i.State != "running" {
			continue
		}
		s := h.get(c.ID)
		if s.busy.Swap(true) {
			continue
		}
		go func() {
			defer s.busy.Store(false)
			if h.viewers.Load() > 0 {
				c.Watch()
				h.keep(c)
			}
			st, err := c.Stats()
			if err != nil || st.Limit == 0 { // ending
				return
			}
			n := sample{at: time.Now(), run: i.Started, st: st}
			s.add(n, c.Published())
		}()
	}
	h.mu.Lock()
	for id := range h.series {
		if !live[id] {
			delete(h.series, id)
		}
	}
	h.mu.Unlock()
}

func (h *hub) get(id string) *series {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[id]
	if s == nil {
		s = &series{}
		h.series[id] = s
	}
	return s
}

// Row is a container in the overview.
type Row struct {
	api.Info
	Ports []PortView
	Limit uint64 // memory in bytes; 0 until known
	Last  *Point `json:",omitempty"` // while running
}

func (h *hub) row(c *api.Ctr) Row {
	r := Row{Info: c.Info(), Ports: []PortView{}}
	s := h.get(c.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	r.Limit = s.last.st.Limit
	if r.State == "running" && s.last.run.Equal(r.Started) {
		r.Ports = portViews(s.ports, lanAddrs())
		if n := len(s.points); n > 0 && s.points[n-1].T == s.last.at.UnixMilli() {
			p := s.points[n-1]
			r.Last = &p
		}
	}
	return r
}

func (h *hub) rows() []Row {
	out := []Row{}
	for _, c := range h.d.Containers() {
		out = append(out, h.row(c))
	}
	return out
}
