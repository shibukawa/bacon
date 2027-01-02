package kernel

import (
	"strings"
	"testing"
	"time"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

func TestWatermarks(t *testing.T) {
	// Linux's for 3 GiB: min_free_kbytes 7094, scale factor 0.1%.
	w := watermarksOf(3 << 30 / mm.PageSize)
	if w.min != 7094*1024/mm.PageSize || w.low-w.min != 786 || w.high-w.low != 786 {
		t.Errorf("watermarks of 3 GiB: %+v", w)
	}
}

func TestParseTrigger(t *testing.T) {
	tr, err := parseTrigger("some 70000 1000000\x00")
	if err != nil || tr.kind != 0 || tr.threshold != 70*time.Millisecond || tr.window != time.Second {
		t.Fatalf("lmkd's medium trigger: %+v, %v", tr, err)
	}
	if tr, err := parseTrigger("full 700000 1000000"); err != nil || tr.kind != 1 {
		t.Fatalf("lmkd's critical trigger: %+v, %v", tr, err)
	}
	for _, bad := range []string{"", "some 1", "any 1 1000000", "some 0 1000000", "some 2000000 1000000", "some 100 100000", "some 100 20000000"} {
		if _, err := parseTrigger(bad); err != EINVAL {
			t.Errorf("%q: %v, want EINVAL", bad, err)
		}
	}
}

// Free memory below low: cached pages are reclaimed back up to high, and
// only without any left to reclaim is it pressure, and the trigger fires.
func TestMemPressure(t *testing.T) {
	pm, err := vm.NewPhysMem(0x4000_0000, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pm.Close)
	k := &Kernel{M: &vm.Machine{Mem: pm}, done: make(chan struct{})}
	pages := pm.Size / mm.PageSize
	p := &memPressure{k: k, wm: watermarksOf(pages), triggers: map[*psiTrigger]struct{}{}}
	p.nextAvg = time.Now().Add(psiAvgPeriod)
	k.mpOnce.Do(func() { k.mp = p }) // no ticker: the test ticks

	f := k.newPSIFile(true)
	t.Cleanup(f.Release)
	if _, err := f.Write(nil, nil, []byte("some 150000 1000000\x00")); err != nil {
		t.Fatal(err)
	}

	// Half of memory cached, then allocations into what is left.
	for off := uint64(0); off < pages/2; off++ {
		pa, err := pm.ImageGet(1, off*mm.PageSize, func([]byte) {})
		if err != nil {
			t.Fatal(err)
		}
		pm.FreePage(pa) // only the cache keeps it
	}
	var anon []uint64
	for freePages(pm.Size, pm.Used()) > p.wm.min/2 {
		pa, err := pm.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		anon = append(anon, pa)
	}
	now := time.Now()
	tick := func() {
		now = now.Add(pressureTick)
		p.tick(now, pressureTick)
	}
	tick()
	if free := p.free(); free < p.wm.high {
		t.Fatalf("free %d after reclaim, high %d", free, p.wm.high)
	}
	if s := pm.Pressure(); s.StealKswapd == 0 || s.ScanKswapd < s.StealKswapd {
		t.Errorf("kswapd's counters: %+v", s)
	}
	if p.stat[0].total != 0 {
		t.Errorf("stall %v while cache could be reclaimed", p.stat[0].total)
	}
	if r := f.Readiness(POLLIN | POLLPRI); r&POLLPRI != 0 {
		t.Error("fired without pressure")
	}

	// Nothing left to reclaim.
	for {
		pa, err := pm.AllocPage()
		if err != nil {
			break
		}
		anon = append(anon, pa)
		if freePages(pm.Size, pm.Used()) < p.wm.min/2 && pm.Pressure().CachePages == 0 {
			break
		}
	}
	tick()
	tick()
	if p.stat[0].total != 2*pressureTick || p.stat[1].total != 2*pressureTick {
		t.Errorf("stall some %v full %v, want 2 ticks each", p.stat[0].total, p.stat[1].total)
	}
	if r := f.Readiness(POLLIN | POLLPRI); r&POLLPRI == 0 {
		t.Error("the trigger did not fire")
	}
	if r := f.Readiness(POLLIN | POLLPRI); r&POLLPRI != 0 {
		t.Error("fired twice")
	}
	tick()
	if r := f.Readiness(POLLIN | POLLPRI); r&POLLPRI != 0 {
		t.Error("fired again within the window")
	}
	for range 10 {
		tick()
	}
	if r := f.Readiness(POLLIN | POLLPRI); r&POLLPRI == 0 {
		t.Error("did not fire in the next window")
	}
	if s := (&f.textFile).get(); !strings.HasPrefix(s, "some avg10=") || strings.Contains(s, "total=0\n") {
		t.Errorf("pressure file: %q", s)
	}
	for _, name := range []string{"zoneinfo", "vmstat", "meminfo"} {
		var s string
		switch name {
		case "zoneinfo":
			s = k.zoneinfo()
		case "vmstat":
			s = k.vmstat()
		case "meminfo":
			s = k.meminfo()
		}
		if s == "" {
			t.Errorf("%s empty", name)
		}
	}
	if !strings.Contains(k.vmstat(), "pgscan_kswapd ") || !strings.Contains(k.zoneinfo(), "  per-node stats\n") {
		t.Error("vmstat or zoneinfo lacks what lmkd reads")
	}
	pm.FreeMany(anon)
}

// A cached page read again after it was reclaimed is a refault.
func TestRefault(t *testing.T) {
	pm, err := vm.NewPhysMem(0x4000_0000, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pm.Close)
	get := func() {
		pa, err := pm.ImageGet(7, 0, func([]byte) {})
		if err != nil {
			t.Fatal(err)
		}
		pm.FreePage(pa)
	}
	get()
	get() // a hit
	if n := pm.ReclaimCache(10); n != 1 {
		t.Fatalf("reclaimed %d", n)
	}
	get()
	if s := pm.Pressure(); s.Refaults != 1 || s.CachePages != 1 {
		t.Errorf("%+v", s)
	}
}
