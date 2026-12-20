package kernel

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/shibukawa/bacon/internal/vm"
)

// guestTSC is how the guest's TSC relates to the host's. The Windows
// hypervisor gives a partition an offset that it does not tell, so it is
// measured: the guest's TSC is read between two readings of the host's, which
// limits the offset to a range, and many of those leave a narrow one. All
// CPUs of a partition should have the same offset, and it should never
// change. That is not documented, so it is checked for as long as the
// container runs; when a reading does not fit, the vDSO goes back to system
// calls for good.
type guestTSC struct {
	mu      sync.Mutex
	lo, hi  int64 // the offset is in here
	samples int
	cpus    sync.Map    // of *tscCPU, by index
	broken  atomic.Bool // state is tscBroken, for good
	state   tscState
	off     int64 // fixed once known: a new one would make the clock jump
	slack   int64 // how far off may be from the truth
}

// tscCPU is when a CPU is measured next. Each VM exit asks, so it is read
// without a lock.
type tscCPU struct {
	samples atomic.Int32
	next    atomic.Int64 // since tscEpoch; before that, it is not due
}

// tscEpoch is for a clock that takes no call into a DLL, unlike monotonicNow.
var tscEpoch = time.Now()

type tscState int

const (
	tscMeasuring tscState = iota
	tscKnown
	tscBroken
)

const (
	tscSamples    = 32 // before the offset is used
	tscCPUSamples = 4  // of each CPU, one after the other
	tscRecheck    = time.Second
	// tscMaxSlack is the largest range that is good enough, in ticks: about a
	// microsecond. A system call takes longer than that, so the clock of the
	// vDSO and that of system calls do not contradict each other.
	tscMaxSlack = 4000
	// tscGiveUp is after how many samples without such a range the vDSO
	// stays with system calls. Where the host is itself a VM, reading the
	// guest's TSC takes too long to ever find one, and costs time at each
	// exit.
	tscGiveUp = 5000
)

// init reports whether the clocks can go by the TSC.
func (g *guestTSC) init(*vm.Machine) bool {
	return vm.TSCStable()
}

// offset is what the guest reads more than the host, and whether that is
// known.
func (g *guestTSC) offset() (uint64, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return uint64(g.off), g.state == tscKnown
}

// calibrated reports false: the CPUs are checked again and again.
func (g *guestTSC) calibrated() bool { return false }

// sample measures the offset on a CPU that has just left the guest, if it is
// time for that. It reports whether offset has changed.
func (g *guestTSC) sample(v *vm.VCPU) bool {
	if g.broken.Load() || !g.due(v.Index, time.Since(tscEpoch)) {
		return false
	}
	before, guest, after, err := v.TSC()
	if err != nil {
		return false
	}
	return g.measured(before, guest, after)
}

// due reports whether a CPU is to be measured now, and if so, counts it: all
// the time while the offset is not known, then some times one after the
// other, then each tscRecheck.
func (g *guestTSC) due(cpu uint32, now time.Duration) bool {
	a, ok := g.cpus.Load(cpu)
	if !ok {
		a, _ = g.cpus.LoadOrStore(cpu, &tscCPU{})
	}
	c := a.(*tscCPU)
	if int64(now) < c.next.Load() {
		return false
	}
	_, known := g.offset()
	if c.samples.Add(1) >= tscCPUSamples && known {
		c.next.Store(int64(now + tscRecheck))
	}
	return true
}

// measured takes a reading of the guest's TSC between two of the host's.
func (g *guestTSC) measured(before, guest, after uint64) bool {
	lo, hi := int64(guest-after), int64(guest-before)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch g.state {
	case tscMeasuring:
		if g.samples == 0 {
			g.lo, g.hi = lo, hi
		}
		g.lo, g.hi = max(g.lo, lo), min(g.hi, hi)
		if g.lo > g.hi { // no offset fits all
			g.state = tscBroken
			g.broken.Store(true)
			return false
		}
		if g.samples++; g.samples >= tscSamples && g.hi-g.lo <= tscMaxSlack {
			g.off, g.slack, g.state = g.lo+(g.hi-g.lo)/2, g.hi-g.lo, tscKnown
			return true
		}
		if g.samples >= tscGiveUp {
			g.state = tscBroken
			g.broken.Store(true)
		}
	case tscKnown:
		if g.off < lo-g.slack || g.off > hi+g.slack {
			g.state = tscBroken
			g.broken.Store(true)
			return true
		}
	}
	return false
}
