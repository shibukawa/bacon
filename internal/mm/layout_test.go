package mm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/pt"
)

func TestRandomLayout(t *testing.T) {
	seen := map[Layout]bool{}
	for i := 0; i < 100000; i++ {
		l := randomLayout()
		for _, v := range []uint64{l.PIEBase, l.BrkOffset, l.MmapTop, l.StackTop} {
			if v%PageSize != 0 {
				t.Fatalf("not page aligned: %+v", l)
			}
		}
		if l.StackOffset%16 != 0 || l.StackOffset >= stackJitter {
			t.Fatalf("bad stack offset: %+v", l)
		}
		if l.PIEBase < pt.PIEBase || l.PIEBase+l.BrkOffset+1<<40 > l.MmapTop {
			t.Fatalf("no room between executable and mmap area: %+v", l)
		}
		if l.MmapTop > l.StackTop-StackSize || l.StackTop+trampolineOffset+PageSize > UserTop {
			t.Fatalf("stack overlaps its neighbours: %+v", l)
		}
		seen[l] = true
	}
	if len(seen) < 99999 {
		t.Fatalf("only %d distinct layouts", len(seen))
	}
}
