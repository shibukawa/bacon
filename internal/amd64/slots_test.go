package amd64

import "testing"

// TestSlots checks slots against looking at every entry, as the walks did.
func TestSlots(t *testing.T) {
	for level := 0; level < 4; level++ {
		span := uint64(1) << (39 - 9*uint(level))
		for _, base := range []uint64{0, 512 * span, 3 * 512 * span} {
			edges := []uint64{0, base, base + 1, base + span - 1, base + span, base + span + 1,
				base + 7*span, base + 511*span, base + 512*span - 1, base + 512*span, base + 512*span + 5, 1 << 48}
			for _, start := range edges {
				for _, end := range edges {
					if end < start {
						continue
					}
					var want []uint64
					for i := uint64(0); i < 512; i++ {
						va := base + i*span
						if va+span <= start || va >= end {
							continue
						}
						want = append(want, i)
					}
					lo, hi := slots(base, span, start, end)
					var got []uint64
					for i := lo; i < hi; i++ {
						got = append(got, i)
					}
					if len(got) != len(want) || len(got) > 0 && (got[0] != want[0] || got[len(got)-1] != want[len(want)-1]) {
						t.Fatalf("level %d base %#x [%#x, %#x): got [%d, %d), want %v..", level, base, start, end, lo, hi, want[:min(len(want), 3)])
					}
				}
			}
		}
	}
}
