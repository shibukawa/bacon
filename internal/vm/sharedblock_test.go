package vm

import (
	"bytes"
	"testing"

	"github.com/shibukawa/bacon/internal/pcache"
)

// TestSharedGetBlock uses the shared page cache from memory mapped in blocks,
// saves it and loads it again, with the cache and without.
func TestSharedGetBlock(t *testing.T) {
	c, err := pcache.OpenUnit(t.TempDir(), 8<<20, pcache.BlockSize)
	if err != nil {
		t.Skip(err)
	}
	defer c.Release()
	newBlocks := func(c *pcache.Cache) *PhysMem {
		m := newMem(t, 4096)
		m.blocks = true
		m.initBlocks()
		if c != nil {
			m.attachShared(c, 1<<40, func(uintptr, uint64, uint64, uint32) error { return nil })
			if m.shared == nil {
				t.Fatal("not attached")
			}
		}
		return m
	}
	const page = pcache.PageSize
	k := pcache.Key{Layer: 1, Off: 512, N: 3*page + 10}
	load := func(b []byte) {
		for i := range b {
			b[i] = byte(i/page + 1)
		}
	}
	get := func(m *PhysMem, off uint64) uint64 {
		t.Helper()
		pa, ok := m.SharedGetBlock(k, off, load)
		if !ok {
			t.Fatal("SharedGetBlock failed")
		}
		return pa
	}
	check := func(m *PhysMem, pa uint64, want byte) {
		t.Helper()
		if b := m.Page(pa); b[0] != want || want == 4 && (b[9] != 4 || b[10] != 0) {
			t.Errorf("page at %#x: %d, want %d", pa, b[0], want)
		}
	}

	m := newBlocks(c)
	if _, ok := m.SharedGet(pcache.Key{Layer: 1, N: page}, load); ok {
		t.Error("SharedGet gave a single page")
	}
	p1, p3 := get(m, page), get(m, 3*page)
	if p3 != p1+2*page || (p1-page)%pcache.BlockSize != 0 {
		t.Fatalf("pages at %#x and %#x", p1, p3)
	}
	m.Ref(p3)
	check(m, p1, 2)
	check(m, p3, 4)
	if !m.FileBlock(p1) || m.RefCount(p1) < 2 {
		t.Errorf("FileBlock %v, RefCount %d", m.FileBlock(p1), m.RefCount(p1))
	}
	// A private page next to them does not try to join their block.
	alloc, end, _ := m.NewBlockSpace()
	if pa, err := alloc(2*page, p1-page); err != nil || pa >= m.shared.base {
		t.Errorf("alloc near the cache: %#x, %v", pa, err)
	}
	end()

	var saved bytes.Buffer
	img, err := m.Save(&saved)
	if err != nil {
		t.Fatal(err)
	}
	for _, with := range []*pcache.Cache{c, nil} {
		n := newBlocks(with)
		moved, err := n.Load(bytes.NewReader(saved.Bytes()), img)
		if err != nil {
			t.Fatal(err)
		}
		at := func(pa uint64) uint64 {
			if q, ok := moved[pa]; ok {
				return q
			}
			return pa
		}
		q1, q3 := at(p1), at(p3)
		if q3 != q1+2*page {
			t.Errorf("loaded at %#x and %#x", q1, q3)
		}
		check(n, q1, 2)
		check(n, q3, 4)
		n.FreePage(q1)
		n.FreePage(q3)
		check(n, q3, 4) // one reference left
		n.FreePage(q3)
		if with != nil && len(n.shared.pages) != 0 {
			t.Errorf("references left: %v", n.shared.pages)
		} else if with == nil && n.ref[(q3-n.Base)/page] != 0 {
			t.Errorf("%d references left", n.ref[(q3-n.Base)/page])
		}
	}
	for _, pa := range []uint64{p1, p3, p3} {
		m.FreePage(pa)
	}
	if held := c.Held(); len(held) != 0 {
		t.Errorf("the cache is still held: %v", held)
	}

	// A cache for another kind of memory is not used.
	other := newMem(t, 4096)
	if other.attachShared(c, 1<<40, nil); other.shared != nil {
		t.Error("attached a cache of blocks to memory mapped in pages")
	}
}
