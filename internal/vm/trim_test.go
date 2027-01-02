package vm

import (
	"testing"
	"time"
)

// TestTrim: the free pages of a chunk that keeps pages in use go back to
// the host after two passes, a group (a page of the host) at a time, and
// those allocated again are zeroed; a page in use keeps its group.
func TestTrim(t *testing.T) {
	if !hostCanDiscard {
		t.Skip("no discard on this host")
	}
	old := trimPeriod
	trimPeriod = 20 * time.Millisecond
	defer func() { trimPeriod = old }()
	m := newMem(t, 2*chunkPages)
	pas := alloc(t, m, 2*chunkPages)
	// Keep every 64th page: no chunk gets empty, so none is released.
	var free, kept []uint64
	for i, pa := range pas {
		if i%64 == 0 {
			kept = append(kept, pa)
		} else {
			free = append(free, pa)
		}
	}
	m.FreeMany(free)
	want := uint64(len(free)) * 4096
	want -= uint64(len(kept)) * uint64(trimGroup-1) * 4096 // the rest of a kept page's group stays
	for end := time.Now().Add(5 * time.Second); m.Trimmed() < want; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("trimmed %d KB, want %d", m.Trimmed()>>10, want>>10)
		}
	}
	if got := m.Trimmed(); got != want {
		t.Errorf("trimmed %d KB, want %d", got>>10, want>>10)
	}
	for _, pa := range kept {
		if p := m.Page(pa); p[0] != 1 || p[4095] != 2 {
			t.Fatalf("page %#x in use lost what it held", pa)
		}
	}
	// alloc checks that the pages it takes are zero.
	again := alloc(t, m, len(free))
	if got := m.Trimmed(); got != 0 {
		t.Errorf("%d KB still trimmed with every page in use", got>>10)
	}
	m.FreeMany(again)
	m.FreeMany(kept)
}
