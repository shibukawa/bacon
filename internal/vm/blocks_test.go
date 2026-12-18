package vm

import "testing"

// A page of a block given out whole that is freed while the block's other
// pages are in use stays the block's: a page alone (a page table, say) does
// not take it, and the address space gets it back at its place, so that
// the block can still be mapped whole (the .bss page that ld.so maps over
// the end of .data).
func TestBlockKeepsFreedPage(t *testing.T) {
	m := newMem(t, 1024)
	m.blocks = true
	alloc, end, ok := m.NewBlockSpace()
	if !ok {
		t.Fatal("no block space")
	}
	const va = 0x7000_0000_0000
	var pas [blockPages]uint64
	for i := range pas {
		pa, err := alloc(va+uint64(i)*4096, 0)
		if err != nil {
			t.Fatal(err)
		}
		pas[i] = pa
	}
	if pas[0]%(blockPages*4096) != 0 || pas[3] != pas[0]+3*4096 {
		t.Fatalf("pages not in one block: %#x", pas)
	}
	m.Page(pas[3])[0] = 0xAA
	m.FreePage(pas[3]) // munmap
	if !m.Reserved(pas[3]) {
		t.Error("freed page of a busy block is not kept for it")
	}
	if m.Page(pas[3])[0] != 0 {
		t.Error("kept page not cleared")
	}
	for range 8 {
		pa, err := m.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		if pa == pas[3] {
			t.Fatal("a page alone took the freed page of a busy block")
		}
		defer m.FreePage(pa)
	}
	pa, err := alloc(va+3*4096, pas[0]) // the mmap over it faults in
	if err != nil {
		t.Fatal(err)
	}
	if pa != pas[3] {
		t.Errorf("page came back at %#x, not at its place %#x", pa, pas[3])
	}
	if m.Reserved(pa) {
		t.Error("page given out still reserved")
	}

	// Once the others go, so does the kept one.
	m.FreePage(pa)
	used := m.Used()
	for _, pa := range pas[:3] {
		m.FreePage(pa)
	}
	end()
	if got := m.Used(); got != used-blockPages {
		t.Errorf("%d pages in use after the block went, want %d", got, used-blockPages)
	}
}
