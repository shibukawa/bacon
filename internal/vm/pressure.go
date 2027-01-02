package vm

import (
	"sync/atomic"
	"time"
)

// The counters here are what Linux's /proc/vmstat and /proc/pressure/memory
// are made of (see kernel/mempressure.go): how many cached file pages were
// reclaimed, by whom, how many of them were needed again soon after
// (refaults: the cache is too small, the system thrashes), and how long
// allocations waited for reclaim.

// refaultWindow is how many evicted pages are remembered to count refaults.
const refaultWindow = 1 << 16

type evictedPage struct{ id, off uint64 }

type pressureCounts struct {
	scanDirect, scanKswapd   uint64
	stealDirect, stealKswapd uint64
	refaults                 uint64
	stallNs                  atomic.Int64

	// shadow is the set of recently evicted pages, ring the order they were
	// evicted in, so that the oldest is forgotten first.
	shadow map[evictedPage]struct{}
	ring   []evictedPage
	next   int
}

// evicted records a page dropped from the cache. Called with imgMu held.
func (p *pressureCounts) evicted(id, off uint64) {
	if p.shadow == nil {
		p.shadow = make(map[evictedPage]struct{}, refaultWindow)
		p.ring = make([]evictedPage, 0, refaultWindow)
	}
	k := evictedPage{id, off}
	if len(p.ring) < refaultWindow {
		p.ring = append(p.ring, k)
	} else {
		delete(p.shadow, p.ring[p.next])
		p.ring[p.next] = k
		p.next = (p.next + 1) % refaultWindow
	}
	p.shadow[k] = struct{}{}
}

// loaded records a page read into the cache. Called with imgMu held.
func (p *pressureCounts) loaded(id, off uint64) {
	k := evictedPage{id, off}
	if _, ok := p.shadow[k]; ok {
		delete(p.shadow, k) // stays in ring until overwritten; harmless
		p.refaults++
	}
}

// reclaimed records a reclaim that looked for n pages and freed freed of
// them. Called with imgMu held.
func (p *pressureCounts) reclaimed(n, freed int, direct bool) {
	if direct {
		p.scanDirect += uint64(n)
		p.stealDirect += uint64(freed)
	} else {
		p.scanKswapd += uint64(n)
		p.stealKswapd += uint64(freed)
	}
}

func (m *PhysMem) addStall(d time.Duration) { m.pressure.stallNs.Add(int64(d)) }

// Pressure is a snapshot of the counters of memory pressure, since start.
type Pressure struct {
	CachePages               int // file pages cached (reclaimable)
	ScanDirect, ScanKswapd   uint64
	StealDirect, StealKswapd uint64
	Refaults                 uint64
	Stall                    time.Duration // allocations waited for reclaim
}

func (m *PhysMem) Pressure() Pressure {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	p := &m.pressure
	return Pressure{
		CachePages:  m.imgPages,
		ScanDirect:  p.scanDirect,
		ScanKswapd:  p.scanKswapd,
		StealDirect: p.stealDirect,
		StealKswapd: p.stealKswapd,
		Refaults:    p.refaults,
		Stall:       time.Duration(p.stallNs.Load()),
	}
}

// ReclaimCache frees up to n cached file pages that nothing maps, as
// Linux's kswapd does in the background when free memory runs low, and
// returns how many it freed.
func (m *PhysMem) ReclaimCache(n int) int { return m.reclaimN(n, false) }

// UsedNow is Used without taking the allocator's lock, for a look on each
// fault; it may be a moment old.
func (m *PhysMem) UsedNow() int { return int(m.chunks.usedNow.Load()) }
