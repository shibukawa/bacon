package kernel

import (
	"math"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vdso"
	"github.com/shibukawa/bacon/internal/vm"
)

// kclock on x86-64 Linux keeps the container's clocks by the TSC, which
// guest code reads with RDTSC as well: in a stub without KVM it runs on the
// host, and KVM gives every vCPU TSC offset 0 (vm.Machine.GuestTSC). The
// vDSO computes
//
//	MONOTONIC = monoBase + (TSC - hBase) * mult >> shift
//	REALTIME  = MONOTONIC + realOff
//
// from the vvar page, and system calls compute the same from the host's TSC.
//
// The rate of the TSC is not known exactly, so it is measured against the
// host's CLOCK_MONOTONIC (Go's clock): until a first estimate is ready the
// clocks are Go's and the vDSO makes system calls; after that, each second
// the rate is corrected so that the clock comes back to the host's within
// some seconds. A new rate starts where the old one has got to, so the clock
// never jumps.
//
// Where the TSC cannot keep time (vm.TSCStable) or the guest does not read
// the host's, the clocks stay Go's and the vDSO always makes system calls;
// it still answers getcpu.
type kclock struct {
	tsc     bool
	p       atomic.Pointer[clockParams] // nil until calibrated
	realOff atomic.Int64
	// adj is added to Go's clock: what it was behind the clock of a
	// checkpoint that this kernel continues.
	adj time.Duration

	vvar     []byte
	vvarPA   uint64
	vdsoPA   uint64
	sigtramp uint64 // page of the signal return trampoline, at TrampolineVA

	mu       sync.Mutex // publishing
	guestTSC func() bool
}

// clockParams turn a reading of the TSC into CLOCK_MONOTONIC.
type clockParams struct {
	hBase, monoBase, mult uint64
	shift                 uint32
}

const (
	tscShift = 32
	// calibrationTime is how long the TSC is measured before the clocks go
	// by it.
	calibrationTime = 200 * time.Millisecond
	// steerTime is over how long a difference to the host's clock is
	// corrected, and maxSteer the largest correction of the rate.
	steerTime = 10 * time.Second
	maxSteer  = 1e-4
	// lostTime is a difference that is not steered away but taken at once
	// (the TSC was reset: suspend).
	lostTime = 50 * time.Millisecond
)

var vdsoImage = sync.OnceValues(vdso.BuildAMD64)

func (p *clockParams) at(tsc uint64) uint64 {
	if tsc < p.hBase {
		return p.monoBase
	}
	hi, lo := bits.Mul64(tsc-p.hBase, p.mult)
	return p.monoBase + (hi<<(64-p.shift) | lo>>p.shift)
}

// goMono is the clock the TSC is steered to.
func (c *kclock) goMono() time.Duration { return monotonicNow() + c.adj }

func (c *kclock) mono() uint64 {
	if p := c.p.Load(); p != nil {
		return p.at(vm.HostTSC())
	}
	return uint64(c.goMono())
}

func (c *kclock) real() uint64 {
	if c.p.Load() == nil {
		return uint64(preciseNow())
	}
	return c.mono() + uint64(c.realOff.Load())
}

// sample and calibrated are for counters that need the guest: the TSC is
// measured on the host (track).
func (c *kclock) sample(*vm.VCPU)     {}
func (c *kclock) calibrated() bool    { return true }
func (c *kclock) u32(off int) *uint32 { return (*uint32)(unsafe.Pointer(&c.vvar[off])) }
func (c *kclock) u64(off int) *uint64 { return (*uint64)(unsafe.Pointer(&c.vvar[off])) }

// publish updates the vvar page under its sequence lock. Called with c.mu
// held.
func (c *kclock) publish(update func()) {
	seq := c.u32(vdso.VvarSeq)
	atomic.StoreUint32(seq, *seq+1)
	update()
	atomic.StoreUint32(seq, *seq+1)
}

// use makes p the clock's parameters, for bacon and for the vDSO.
func (c *kclock) use(p *clockParams) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.p.Store(p)
	mode := uint32(1)
	if c.guestTSC() {
		mode = 0
	}
	c.publish(func() {
		atomic.StoreUint64(c.u64(vdso.VvarCntBase), p.hBase)
		atomic.StoreUint64(c.u64(vdso.VvarMonoBase), p.monoBase)
		atomic.StoreUint64(c.u64(vdso.VvarMult), p.mult)
		atomic.StoreUint32(c.u32(vdso.VvarShift), p.shift)
		atomic.StoreUint64(c.u64(vdso.VvarRealOff), uint64(c.realOff.Load()))
		atomic.StoreUint32(c.u32(vdso.VvarMode), mode)
	})
}

// both reads the TSC and Go's clock at about the same moment.
func (c *kclock) both() (uint64, time.Duration) {
	best := uint64(math.MaxUint64)
	var tsc uint64
	var mono time.Duration
	for range 5 {
		a := vm.HostTSC()
		m := c.goMono()
		b := vm.HostTSC()
		if b-a < best {
			best, tsc, mono = b-a, a+(b-a)/2, m
		}
	}
	return tsc, mono
}

func multOf(nsPerTick float64) uint64 { return uint64(nsPerTick * (1 << tscShift)) }

// track calibrates the TSC, then steers it to the host's clock and follows
// changes of the host's wall clock, until done. From a checkpoint, start is
// the clock it continues; nil to begin anew.
func (c *kclock) track(done <-chan struct{}, start *clockParams) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	t0, m0 := c.both() // the start of the measurement of the rate
	p := start
	if p == nil {
		select {
		case <-done:
			return
		case <-time.After(calibrationTime):
		}
		t1, m1 := c.both()
		if t1 <= t0 || m1 <= m0 {
			return // no use: stay with Go's clock
		}
		c.realOff.Store(preciseNow() - int64(m1))
		p = &clockParams{hBase: t1, monoBase: uint64(m1), mult: multOf(float64(m1-m0) / float64(t1-t0)), shift: tscShift}
	}
	c.use(p)
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		tsc, m := c.both()
		v := p.at(tsc)
		e := float64(int64(m) - int64(v)) // > 0: the clock is behind
		if tsc <= t0 || math.Abs(e) > float64(lostTime) {
			// The TSC went back or jumped: start the measurement anew,
			// and never go back.
			t0, m0 = tsc, m
			p = &clockParams{hBase: tsc, monoBase: max(v, uint64(m)), mult: p.mult, shift: tscShift}
			c.use(p)
			continue
		}
		rate := float64(m-m0) / float64(tsc-t0) // ns per tick, over all of it
		corr := max(-maxSteer, min(maxSteer, e/float64(steerTime)))
		p = &clockParams{hBase: tsc, monoBase: v, mult: multOf(rate * (1 + corr)), shift: tscShift}
		// REALTIME follows the host's wall clock, which may be set.
		if want := preciseNow() - int64(v); math.Abs(float64(want-c.realOff.Load())) > float64(realtimeSlack) {
			c.realOff.Store(want)
		}
		c.use(p)
	}
}

// realtimeSlack is how far REALTIME may drift from the host clock (time
// adjustments) before it is moved.
const realtimeSlack = 500 * time.Microsecond

// initArchPages sets up the clock, the vvar page, the vDSO and the signal
// return trampoline.
func (k *Kernel) initArchPages() error {
	if err := k.allocClockPages(); err != nil {
		return err
	}
	c := &k.clock
	c.realOff.Store(preciseNow() - int64(monotonicNow()))
	*c.u32(vdso.VvarMode) = 1 // system calls until calibrated
	if c.tsc {
		go c.track(k.done, nil)
	}
	return nil
}

func (k *Kernel) allocClockPages() error {
	img, err := vdsoImage()
	if err != nil {
		return err
	}
	mem := k.M.Mem
	c := &k.clock
	c.tsc = vm.TSCStable() && k.M.GuestTSC()
	c.guestTSC = k.M.GuestTSC
	if c.sigtramp, err = mem.AllocPage(); err != nil {
		return err
	}
	copy(mem.Page(c.sigtramp), sigtrampCode())
	if c.vvarPA, err = mem.AllocPage(); err != nil {
		return err
	}
	if c.vdsoPA, err = mem.AllocPage(); err != nil {
		return err
	}
	copy(mem.Page(c.vdsoPA), img.Bytes)
	c.vvar = mem.Page(c.vvarPA)
	return nil
}

// The vvar page and the vDSO are in the gap between the stack and the
// trampoline (mm: trampolineOffset): the pages above the trampoline belong
// to the systrap stub.
func (k *Kernel) vvarVA(as *mm.AddressSpace) uint64 { return as.TrampolineVA() - 2*vdso.PageSize }
func (k *Kernel) vdsoVA(as *mm.AddressSpace) uint64 { return as.TrampolineVA() - vdso.PageSize }

// mapSpecialPages maps the trampoline, [vvar] and [vdso] into a new address
// space and returns the vDSO address for AT_SYSINFO_EHDR.
func (k *Kernel) mapSpecialPages(as *mm.AddressSpace) (uint64, error) {
	if err := as.MapFixedPage(as.TrampolineVA(), k.clock.sigtramp, mm.PROT_READ|mm.PROT_EXEC, "[sigpage]"); err != nil {
		return 0, err
	}
	if err := as.MapFixedPage(k.vvarVA(as), k.clock.vvarPA, mm.PROT_READ, "[vvar]"); err != nil {
		return 0, err
	}
	at := k.vdsoVA(as)
	if err := as.MapFixedPage(at, k.clock.vdsoPA, mm.PROT_READ|mm.PROT_EXEC, "[vdso]"); err != nil {
		return 0, err
	}
	return at, nil
}

// sigreturnVA is the restorer for handlers installed without SA_RESTORER.
func (k *Kernel) sigreturnVA(as *mm.AddressSpace) uint64 { return as.TrampolineVA() }

// saveClock records the clock for a checkpoint.
func (k *Kernel) saveClock() ckClock {
	c := &k.clock
	r := ckClock{RealOff: c.realOff.Load(), VvarPA: c.vvarPA, VdsoPA: c.vdsoPA, Sigtramp: c.sigtramp}
	if p := c.p.Load(); p != nil {
		// Where the clock is now, so that the copy goes on from here.
		tsc := vm.HostTSC()
		r.HBase, r.MonoBase, r.Mult, r.Shift = tsc, p.at(tsc), p.mult, p.shift
	} else {
		r.MonoBase = uint64(c.goMono())
	}
	return r
}

// restoreClock continues a checkpointed clock, in this process or another
// one on the same host: the TSC is the same, Go's clock is not.
func (k *Kernel) restoreClock(r ckClock) {
	c := &k.clock
	c.vvarPA, c.vdsoPA, c.sigtramp = r.VvarPA, r.VdsoPA, r.Sigtramp
	c.vvar = k.M.Mem.Page(c.vvarPA)
	c.tsc = vm.TSCStable() && k.M.GuestTSC()
	c.guestTSC = k.M.GuestTSC
	c.realOff.Store(r.RealOff)
	var start *clockParams
	if r.Mult != 0 && c.tsc {
		start = &clockParams{hBase: r.HBase, monoBase: r.MonoBase, mult: r.Mult, shift: r.Shift}
		c.adj = time.Duration(start.at(vm.HostTSC())) - monotonicNow()
	} else {
		c.adj = time.Duration(r.MonoBase) - monotonicNow()
	}
	c.mu.Lock()
	c.publish(func() { atomic.StoreUint32(c.u32(vdso.VvarMode), 1) })
	c.mu.Unlock()
	if c.tsc {
		go c.track(k.done, start)
	}
}
