package mm

import (
	"testing"
)

func TestRandomLayout(t *testing.T) {
	for _, c := range []struct {
		name  string
		fixed Layout
		top   uint64
	}{
		{"default", defaultLayout, UserTop},
		// The one of vm.PhysMem.Layout for guest code in a macOS process.
		{"stub", Layout{PIEBase: 0x2AAA_AAAA_0000, MmapTop: 0x7EFF_F000_0000, StackTop: 0x7EFF_FFFF_0000}, 0x7F00_0000_0000},
	} {
		seen := map[Layout]bool{}
		for i := 0; i < 100000; i++ {
			l := randomLayout(c.fixed)
			for _, v := range []uint64{l.PIEBase, l.BrkOffset, l.MmapTop, l.StackTop} {
				if v%PageSize != 0 {
					t.Fatalf("%s: not page aligned: %+v", c.name, l)
				}
			}
			if l.StackOffset%16 != 0 || l.StackOffset >= stackJitter {
				t.Fatalf("%s: bad stack offset: %+v", c.name, l)
			}
			if l.PIEBase < c.fixed.PIEBase || l.PIEBase+l.BrkOffset+1<<40 > l.MmapTop {
				t.Fatalf("%s: no room between executable and mmap area: %+v", c.name, l)
			}
			if l.MmapTop > l.StackTop-StackSize || l.StackTop+trampolineOffset+PageSize > c.top {
				t.Fatalf("%s: stack overlaps its neighbours: %+v", c.name, l)
			}
			seen[l] = true
		}
		if len(seen) < 99999 {
			t.Fatalf("%s: only %d distinct layouts", c.name, len(seen))
		}
	}
}
