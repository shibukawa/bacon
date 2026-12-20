package kernel

import (
	"testing"
	"time"
)

func TestGuestTSC(t *testing.T) {
	const off = 1<<63 + 12345 // wraps, as with a guest that started at 0
	g := &guestTSC{}
	host := uint64(1 << 40)
	read := func(off uint64, early, late uint64) bool {
		host += 1000000
		return g.measured(host-early, host+off, host+late)
	}
	for i := range uint64(tscSamples) {
		if _, ok := g.offset(); ok {
			t.Fatal("known after", i)
		}
		// The way there and back take different times.
		if got := read(off, 2000+i*100, 5000-i*100); got != (i == tscSamples-1) {
			t.Fatal(i, got)
		}
	}
	got, ok := g.offset()
	if d := int64(got - off); !ok || d < -2000 || d > 2000 {
		t.Fatal(d, ok)
	}
	if read(off, 1000, 1000) || read(off, 50000, 500) {
		t.Error("a good reading changed something")
	}
	if !read(off+20000, 1000, 1000) {
		t.Error("another offset was not noticed")
	}
	if _, ok := g.offset(); ok {
		t.Error("the offset is still used")
	}
	if read(off, 1000, 1000) {
		t.Error("back again")
	}

	g = &guestTSC{} // CPUs with different offsets
	read(off, 1000, 1000)
	read(off+20000, 1000, 1000)
	for range 2 * tscSamples {
		read(off, 1000, 1000)
	}
	if _, ok := g.offset(); ok {
		t.Error("an offset that does not fit all CPUs")
	}
}

// A CPU is measured at each exit until the offset is known, and then once in
// tscRecheck, whatever the other CPUs do.
func TestGuestTSCDue(t *testing.T) {
	g := &guestTSC{}
	now := time.Hour
	for range 100 {
		if !g.due(0, now) {
			t.Fatal("not measured while the offset is unknown")
		}
	}
	for i := range uint64(tscSamples) {
		g.measured(1000*i, 1000*i+500, 1000*i+1000)
	}
	if _, ok := g.offset(); !ok {
		t.Fatal("the offset is not known")
	}
	count := func(cpu uint32) (n int) {
		for range 100 {
			if g.due(cpu, now) {
				n++
			}
		}
		return n
	}
	if n := count(0); n != 1 {
		t.Errorf("CPU 0 measured %d times, want 1", n)
	}
	if n := count(1); n != tscCPUSamples {
		t.Errorf("a new CPU measured %d times, want %d", n, tscCPUSamples)
	}
	now += tscRecheck - 1
	if n := count(0) + count(1); n != 0 {
		t.Errorf("measured %d times before it was time", n)
	}
	now++
	if a, b := count(0), count(1); a != 1 || b != 1 {
		t.Errorf("measured %d and %d times, want once each", a, b)
	}
}
