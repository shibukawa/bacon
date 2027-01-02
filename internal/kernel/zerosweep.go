package kernel

import (
	"time"

	"github.com/shibukawa/bacon/internal/mm"
)

// zeroSweepPeriod is how often the pages of private anonymous memory that
// hold only zeros are given back (mm.AddressSpace.ProtectZero), while
// sweeps find some; zeroSweepMax while they find few. A sweep reads the
// pages that the host backs, up to the first byte that is not zero: an
// idle Android's 1.7 GB of about 100 processes take some 180 ms.
const (
	zeroSweepPeriod = 30 * time.Second
	zeroSweepMax    = 8 * zeroSweepPeriod
	// zeroSweepFew is how many pages a sweep frees that make sweeping
	// less often (4 MB).
	zeroSweepFew = 1024
)

func (k *Kernel) zeroSweeper() {
	d := zeroSweepPeriod
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-k.done:
			return
		case <-t.C:
			if k.sweepZero() < zeroSweepFew {
				d = min(2*d, zeroSweepMax)
			} else {
				d = zeroSweepPeriod
			}
			t.Reset(d)
		}
	}
}

// sweepZero maps the zero page in place of the zero-filled pages of every
// address space and frees them. It returns how many it freed.
func (k *Kernel) sweepZero() int {
	s := k.M.Mem.NewZeroScan()
	if s == nil {
		return 0
	}
	k.mu.Lock()
	ps := make([]*Process, 0, len(k.procs))
	for _, p := range k.procs {
		ps = append(ps, p)
	}
	k.mu.Unlock()
	seen := map[*mm.AddressSpace]bool{}
	n := 0
	for _, p := range ps {
		p.mu.Lock()
		as := p.MM
		if p.zombie {
			as = nil
		}
		p.mu.Unlock()
		if as == nil || seen[as] {
			continue
		}
		seen[as] = true
		cand := as.ProtectZero(s.Zero)
		if len(cand) == 0 {
			continue
		}
		// No vCPU may write them through a stale entry when they are
		// checked again.
		p.kickOthers(nil, as)
		n += as.DropZero(cand, s.Zero)
		gen := as.TLBGen.Load()
		p.kickOthers(nil, as)
		as.ReleasePendingAt(gen)
	}
	return n
}
