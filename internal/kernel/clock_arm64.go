package kernel

import (
	"math/bits"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vdso"
	"github.com/shibukawa/bacon/internal/vm"
)

// kclock derives the container's clocks from the generic timer counter,
// which guest code can read too (CNTKCTL_EL1.EL0VCTEN). The vDSO computes
//
//	MONOTONIC = monoBase + (guest counter - cntBase) * mult >> shift
//	REALTIME  = MONOTONIC + realOff
//
// from the vvar page, and system calls compute the same from the host
// counter, which runs at the same rate as the guest's with a fixed offset:
// host = guest + off. cntBase = hBase - off, so both agree as far as off is
// known. off is measured from the first VM exits (calibrate); until then
// the vDSO makes system calls. The estimate errs on the large side, which
// puts guest readings a microsecond or so ahead, never behind: switching
// to the vDSO cannot make time go backwards.
type kclock struct {
	hBase    uint64 // host counter at monoBase
	monoBase uint64 // ns
	mult     uint64
	shift    uint32
	realOff  atomic.Int64

	vvar   []byte // the vvar page, written under its sequence lock
	vvarPA uint64
	vdsoPA uint64

	mu      sync.Mutex
	ready   atomic.Bool
	best    uint64 // smallest host-guest difference seen
	samples int
}

// calibrationSamples is how many VM exits are used to measure the offset.
const calibrationSamples = 32

// realtimeSlack is how far REALTIME may drift from the host clock (time
// adjustments) before it is moved.
const realtimeSlack = 500 * time.Microsecond

var vdsoImage = sync.OnceValues(vdso.BuildARM64)

func (c *kclock) scale(d uint64) uint64 {
	hi, lo := bits.Mul64(d, c.mult)
	return hi<<(64-c.shift) | lo>>c.shift
}

func (c *kclock) mono() uint64 { return c.monoBase + c.scale(vm.HostCounter()-c.hBase) }
func (c *kclock) real() uint64 { return c.mono() + uint64(c.realOff.Load()) }

func (c *kclock) u32(off int) *uint32 { return (*uint32)(unsafe.Pointer(&c.vvar[off])) }
func (c *kclock) u64(off int) *uint64 { return (*uint64)(unsafe.Pointer(&c.vvar[off])) }

// publish updates the vvar page under its sequence lock. Atomic (release)
// stores keep the order the reader relies on. Called with c.mu held.
func (c *kclock) publish(update func()) {
	seq := c.u32(vdso.VvarSeq)
	atomic.StoreUint32(seq, *seq+1)
	update()
	atomic.StoreUint32(seq, *seq+1)
}

func (c *kclock) calibrated() bool { return c.ready.Load() }

// sample takes one measurement of the counter offset from a vCPU that has
// just left the guest.
func (c *kclock) sample(v *vm.VCPU) {
	g, err := v.GuestCounter()
	if err != nil {
		return
	}
	// Read after the guest's value, whether that is the counter at the
	// exit or now: this is an upper bound of the offset either way.
	d := vm.HostCounter() - g
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready.Load() {
		return
	}
	if c.samples == 0 || d < c.best {
		c.best = d
	}
	if c.samples++; c.samples < calibrationSamples {
		return
	}
	c.publish(func() {
		atomic.StoreUint64(c.u64(vdso.VvarCntBase), c.hBase-c.best)
		atomic.StoreUint32(c.u32(vdso.VvarMode), 0)
	})
	c.ready.Store(true)
}

// trackRealtime follows changes of the host's wall clock until done.
func (c *kclock) trackRealtime(done <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		want := time.Now().UnixNano() - int64(c.mono())
		if d := want - c.realOff.Load(); d > int64(realtimeSlack) || d < -int64(realtimeSlack) {
			c.mu.Lock()
			c.realOff.Store(want)
			c.publish(func() { atomic.StoreUint64(c.u64(vdso.VvarRealOff), uint64(want)) })
			c.mu.Unlock()
		}
	}
}

// initArchPages sets up the clock, the vvar page and the vDSO.
func (k *Kernel) initArchPages() error {
	img, err := vdsoImage()
	if err != nil {
		return err
	}
	mem := k.M.Mem
	c := &k.clock
	freq := arm64.CounterFreq()
	if freq == 0 {
		freq = 1
	}
	c.shift = 32
	c.mult = uint64(1e9) << 32 / freq
	c.hBase = vm.HostCounter()
	c.monoBase = uint64(monotonicNow())
	c.realOff.Store(time.Now().UnixNano() - int64(c.monoBase))
	// The vDSO reads the vvar page in the page before it: the vvar page
	// ends a block and the vDSO starts the next (vvarVA).
	if c.vvarPA, err = mem.AllocPageAlone(3); err != nil {
		return err
	}
	if c.vdsoPA, err = mem.AllocPageAlone(0); err != nil {
		return err
	}
	copy(mem.Page(c.vdsoPA), img.Bytes)
	c.vvar = mem.Page(c.vvarPA)
	*c.u32(vdso.VvarMode) = 1 // system calls until calibrated
	*c.u64(vdso.VvarMonoBase) = c.monoBase
	*c.u64(vdso.VvarRealOff) = uint64(c.realOff.Load())
	*c.u64(vdso.VvarMult) = c.mult
	*c.u32(vdso.VvarShift) = c.shift
	go c.trackRealtime(k.done)
	return nil
}

// mapSpecialPages maps [vvar] and [vdso] into a new address space and
// returns the vDSO address for AT_SYSINFO_EHDR.
func (k *Kernel) mapSpecialPages(as *mm.AddressSpace) (uint64, error) {
	if err := as.MapFixedPage(k.vvarVA(as), k.clock.vvarPA, mm.PROT_READ, "[vvar]"); err != nil {
		return 0, err
	}
	at := k.vdsoVA(as)
	if err := as.MapFixedPage(at, k.clock.vdsoPA, mm.PROT_READ|mm.PROT_EXEC, "[vdso]"); err != nil {
		return 0, err
	}
	return at, nil
}

// vvarVA and vdsoVA are where the vvar page and the vDSO go: one after the
// other; for memory mapped in blocks (vm.PhysMem.Blocks), the vvar page
// ends a block and the vDSO starts the next, so that each is mapped by
// itself.
func (k *Kernel) vvarVA(as *mm.AddressSpace) uint64 {
	return k.vdsoVA(as) - vdso.PageSize
}

func (k *Kernel) vdsoVA(as *mm.AddressSpace) uint64 {
	if k.M.Mem.Blocks() && as.Native() != nil && vdsoNear {
		// A translated program (kernel's translateLow): near the shared
		// libraries, where the stub's thunks reach the vDSO's returns to
		// the program (vm's thunkFor). Nothing else goes there.
		return (as.MmapTop() + vdsoAboveMmap + vdsoBlock - 1) &^ (vdsoBlock - 1)
	}
	if k.M.Mem.Blocks() {
		return (as.TrampolineVA() + vdso.PageSize + vdsoBlock - 1) &^ (vdsoBlock - 1)
	}
	return as.TrampolineVA() + vdso.PageSize
}

const vdsoBlock = 4 * vdso.PageSize

// vdsoAboveMmap is how far above the mmap area the vDSO of a translated
// program goes: past the stub's window there, within its reach (128 MB).
const vdsoAboveMmap = 64 << 20

// vdsoNear (BACON_STUB_VDSO_NEAR=1) puts the vDSO of a translated program
// near the mmap area: its returns to the program then go through the
// stub's thunks, without an exception each (2 million time.Now take 0.12 s
// rather than 35). Not by default yet: a container that spins in such a
// program (internal/container's TestCPUMaxLive) then cannot always be
// paused, which is not understood.
var vdsoNear = os.Getenv("BACON_STUB_VDSO_NEAR") != ""

// sigreturnVA is the restorer for handlers installed without SA_RESTORER:
// __kernel_rt_sigreturn in the vDSO.
func (k *Kernel) sigreturnVA(as *mm.AddressSpace) uint64 {
	img, _ := vdsoImage()
	return k.vdsoVA(as) + uint64(img.Syms["__kernel_rt_sigreturn"])
}

// saveClock records the clock for a checkpoint.
func (k *Kernel) saveClock() ckClock {
	c := &k.clock
	return ckClock{
		HBase: c.hBase, MonoBase: c.monoBase, Mult: c.mult, Shift: c.shift,
		RealOff: c.realOff.Load(), VvarPA: c.vvarPA, VdsoPA: c.vdsoPA,
	}
}

// restoreClock continues a checkpointed clock. The host counter is the same,
// so the clocks continue where they were; the guest counter of the new
// partition has its own offset, so the vDSO makes system calls until it is
// calibrated again.
func (k *Kernel) restoreClock(r ckClock) {
	c := &k.clock
	c.hBase, c.monoBase, c.mult, c.shift = r.HBase, r.MonoBase, r.Mult, r.Shift
	c.realOff.Store(r.RealOff)
	c.vvarPA, c.vdsoPA = r.VvarPA, r.VdsoPA
	c.vvar = k.M.Mem.Page(c.vvarPA)
	k.M.Mem.Alone(c.vvarPA)
	k.M.Mem.Alone(c.vdsoPA)
	c.mu.Lock()
	c.publish(func() { atomic.StoreUint32(c.u32(vdso.VvarMode), 1) })
	c.mu.Unlock()
	go c.trackRealtime(k.done)
}
