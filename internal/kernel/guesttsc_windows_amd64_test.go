package kernel

import "testing"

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
