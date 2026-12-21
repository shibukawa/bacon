package container

import "testing"

// TestTLBStale runs testdata/tlbstale: no thread may see the pages of a
// mapping after munmap. A Run that a waiting cancel ended before it flushed
// the TLB lost the flush.
func TestTLBStale(t *testing.T) {
	code, out := guestExit(t, guestImage(t, "tlbstale"), []string{"/tlbstale"}, nil)
	if code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
}
