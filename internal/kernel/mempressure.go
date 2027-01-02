package kernel

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
)

// Memory pressure, for Android's lmkd, which kills cached apps when memory
// runs low. It learns of that as Linux tells it: it sets triggers on
// /proc/pressure/memory (PSI), and when one fires, it reads /proc/meminfo,
// /proc/vmstat and /proc/zoneinfo to see whether free memory is below the
// high watermark while the kernel reclaims.
//
// So here is a small kswapd: a ticker that, when free memory falls below the
// low watermark, reclaims cached file pages (vm.PhysMem.ReclaimCache) up to
// the high one. What it cannot reclaim is pressure: each tick that free
// memory stays below low is a tick of "some" stall, below min one of
// "full", and the time allocations waited for reclaim is "some" too.

// pressureTick is how often memory is looked at.
const pressureTick = 100 * time.Millisecond

// watermarks are those of Linux's zone (in pages), computed as Linux does
// from the memory size: min from min_free_kbytes, low and high each above
// it by watermark_scale_factor (0.1%) of memory or a quarter of min.
type watermarks struct{ min, low, high uint64 }

func watermarksOf(pages uint64) watermarks {
	kb := pages * mm.PageSize / 1024
	minKB := min(max(uint64(math.Sqrt(float64(kb*16))), 128), 262144)
	lo := minKB * 1024 / mm.PageSize
	d := max(lo/4, pages/1000)
	return watermarks{lo, lo + d, lo + 2*d}
}

// psiStat is a kind of stall, "some" or "full".
type psiStat struct {
	total time.Duration // since boot
	avg   [3]float64    // avg10, avg60, avg300, in percent
	last  time.Duration // total at the last averaging
}

// psiWindows are the periods of psiStat.avg.
var psiWindows = [3]time.Duration{10 * time.Second, 60 * time.Second, 300 * time.Second}

// psiAvgPeriod is how often the averages are updated, as Linux's PSI_FREQ.
const psiAvgPeriod = 2 * time.Second

type memPressure struct {
	k  *Kernel
	wm watermarks

	mu        sync.Mutex
	stat      [2]psiStat // some, full
	nextAvg   time.Time
	lastStall time.Duration // vm's stall seen by the last tick
	waited    time.Duration // by faults without memory since (oom.go)
	triggers  map[*psiTrigger]struct{}
}

// memPressure starts the pressure ticker on the first use.
func (k *Kernel) memPressure() *memPressure {
	k.mpOnce.Do(func() {
		p := &memPressure{k: k, wm: watermarksOf(k.M.Mem.Size / mm.PageSize), triggers: map[*psiTrigger]struct{}{}}
		p.nextAvg = time.Now().Add(psiAvgPeriod)
		k.mp = p
		go p.run()
	})
	return k.mp
}

func (p *memPressure) run() {
	t := time.NewTicker(pressureTick)
	defer t.Stop()
	for {
		select {
		case <-p.k.done:
			return
		case now := <-t.C:
			p.tick(now, pressureTick)
		}
	}
}

func (p *memPressure) free() uint64 { return freePages(p.k.M.Mem.Size, p.k.M.Mem.UsedNow()) }

// freePages is the free part of size bytes of which used pages are used.
func freePages(size uint64, used int) uint64 {
	return size/mm.PageSize - min(uint64(used), size/mm.PageSize)
}

// tick is a period d of memory: reclaim, then stall accounting.
func (p *memPressure) tick(now time.Time, d time.Duration) {
	mem := p.k.M.Mem
	free := p.free()
	if free < p.wm.low {
		mem.ReclaimCache(int(p.wm.high - free))
		free = p.free()
	}
	stall := mem.Pressure().Stall

	p.mu.Lock()
	defer p.mu.Unlock()
	some := stall - p.lastStall
	p.lastStall = stall
	full := p.waited // a fault that waits for memory stalls fully
	some = max(some, full)
	p.waited = 0
	if free < p.wm.low {
		some = d // everyone that allocates waits for memory
	}
	if free < p.wm.min {
		full = d
	}
	p.stat[0].total += min(some, d)
	p.stat[1].total += min(full, d)
	for !now.Before(p.nextAvg) {
		for i := range p.stat {
			s := &p.stat[i]
			pct := float64(s.total-s.last) / float64(psiAvgPeriod) * 100
			s.last = s.total
			for j, w := range psiWindows {
				e := math.Exp(-float64(psiAvgPeriod) / float64(w))
				s.avg[j] = s.avg[j]*e + min(pct, 100)*(1-e)
			}
		}
		p.nextAvg = p.nextAvg.Add(psiAvgPeriod)
	}
	for t := range p.triggers {
		t.check(now, p.stat[t.kind].total)
	}
}

// stalled counts time d that a fault waited for memory.
func (p *memPressure) stalled(d time.Duration) {
	p.mu.Lock()
	p.waited += d
	p.mu.Unlock()
}

func (p *memPressure) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var sb strings.Builder
	for i, name := range []string{"some", "full"} {
		s := &p.stat[i]
		fmt.Fprintf(&sb, "%s avg10=%.2f avg60=%.2f avg300=%.2f total=%d\n", name, s.avg[0], s.avg[1], s.avg[2], s.total.Microseconds())
	}
	return sb.String()
}

// psiTrigger is what a write of "some|full <threshold us> <window us>" to a
// pressure file sets: POLLPRI when the stall within a window reaches the
// threshold, at most once a window.
type psiTrigger struct {
	kind              int // 0 some, 1 full
	threshold, window time.Duration
	samples           []psiSample // of the last window
	lastFire          time.Time
	pending           bool
	q                 *WaitQueue // the file's
}

type psiSample struct {
	at    time.Time
	total time.Duration
}

func parseTrigger(s string) (*psiTrigger, error) {
	f := strings.Fields(strings.TrimRight(s, "\x00\n "))
	if len(f) != 3 {
		return nil, EINVAL
	}
	t := &psiTrigger{}
	switch f[0] {
	case "some":
	case "full":
		t.kind = 1
	default:
		return nil, EINVAL
	}
	th, err1 := strconv.ParseUint(f[1], 10, 32)
	win, err2 := strconv.ParseUint(f[2], 10, 32)
	if err1 != nil || err2 != nil {
		return nil, EINVAL
	}
	t.threshold, t.window = time.Duration(th)*time.Microsecond, time.Duration(win)*time.Microsecond
	// Linux's limits.
	if t.window < 500*time.Millisecond || t.window > 10*time.Second || t.threshold == 0 || t.threshold > t.window {
		return nil, EINVAL
	}
	return t, nil
}

// check is called with memPressure.mu held, each tick.
func (t *psiTrigger) check(now time.Time, total time.Duration) {
	t.samples = append(t.samples, psiSample{now, total})
	i := 0
	for i < len(t.samples)-1 && now.Sub(t.samples[i+1].at) >= t.window {
		i++
	}
	t.samples = t.samples[i:]
	if total-t.samples[0].total < t.threshold || now.Sub(t.lastFire) < t.window {
		return
	}
	t.lastFire, t.pending = now, true
	t.q.NotifyMask(POLLPRI)
}

// psiFile is a file of /proc/pressure: its text, and the trigger set on it.
type psiFile struct {
	textFile
	p *memPressure // nil: no pressure is measured (cpu, io, irq)
	t *psiTrigger
	q WaitQueue
}

func (k *Kernel) newPSIFile(memory bool) *psiFile {
	f := &psiFile{}
	if memory {
		f.p = k.memPressure()
	}
	f.get = func() string {
		if f.p == nil {
			return "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
		}
		return f.p.text()
	}
	f.set = func(s string) error {
		t, err := parseTrigger(s)
		if err != nil {
			return err
		}
		if f.p == nil {
			return nil // taken; never fires
		}
		f.p.mu.Lock()
		defer f.p.mu.Unlock()
		if f.t != nil {
			return EBUSY // one trigger a file, as Linux
		}
		t.q = &f.q
		f.t = t
		f.p.triggers[t] = struct{}{}
		return nil
	}
	return f
}

func (f *psiFile) Readiness(mask uint32) uint32 {
	r := mask & (POLLIN | POLLOUT)
	if f.p != nil {
		f.p.mu.Lock()
		if f.t != nil && f.t.pending && mask&POLLPRI != 0 {
			f.t.pending = false
			r |= POLLPRI
		}
		f.p.mu.Unlock()
	}
	return r
}

func (f *psiFile) Queue() *WaitQueue {
	if f.p == nil {
		return nil
	}
	return &f.q
}

func (f *psiFile) Release() {
	if f.p == nil {
		return
	}
	f.p.mu.Lock()
	delete(f.p.triggers, f.t)
	f.p.mu.Unlock()
}

// zoneinfo is /proc/zoneinfo: one node of one zone, with what lmkd reads of
// it (watermarks, free and file pages).
func (k *Kernel) zoneinfo() string {
	mem := k.M.Mem
	pages := mem.Size / mm.PageSize
	free := freePages(mem.Size, mem.Used())
	file := min(uint64(mem.Pressure().CachePages), pages-free)
	wm := watermarksOf(pages)
	return fmt.Sprintf(`Node 0, zone   Normal
  per-node stats
      nr_inactive_anon 0
      nr_active_anon %d
      nr_inactive_file %d
      nr_active_file 0
  pages free     %d
        boost    0
        min      %d
        low      %d
        high     %d
        spanned  %d
        present  %d
        managed  %d
        cma      0
        protection: (0, 0, 0, 0)
      nr_free_pages %d
      nr_free_cma  0
  pagesets
`, pages-free-file, file, free, wm.min, wm.low, wm.high, pages, pages, pages, free)
}
