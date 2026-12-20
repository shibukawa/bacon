package vm

import (
	"sync"

	"github.com/shibukawa/bacon/internal/pcache"
)

// sharedChunk is the granularity at which the shared page cache's pages
// are mapped into the guest physical address space (mapping locks them).
const sharedChunk = 2 << 20

// sharedPages puts the data pages of the shared page cache (package pcache)
// at guest physical addresses [base, base+size), read-only.
type sharedPages struct {
	c          *pcache.Cache
	base, size uint64
	host       uintptr
	mapFn      func(host uintptr, gpa, size uint64, flags uint32) error
	mu         sync.Mutex
	mapped     map[uint64]bool // chunk index

	// For memory mapped in blocks, each page of the cache is a block: the
	// references to its 4 KB pages, by address. (The cache counts those to
	// the block.)
	pages map[uint64]uint32
}

// attachShared places c's pages right above RAM, if there is room below top
// for them and some host windows, which go above them (setWindowHooks).
//
// They must not go to the end of the address space: a CPU may accept fewer
// physical address bits than the hypervisor reports. AMD CPUs with memory
// encryption take one for the encryption bit and reserve some more, and a
// hypervisor below KVM (WSL, cloud machines) can hide that. Page table
// entries with such addresses fault as having reserved bits set.
func (m *PhysMem) attachShared(c *pcache.Cache, top uint64, mapFn func(uintptr, uint64, uint64, uint32) error) {
	unit := pcache.PageSize
	if m.blocks {
		unit = pcache.BlockSize
	}
	if c.Unit() != unit {
		return // made for another backend
	}
	host, size := c.DataHost()
	base := m.aboveRAM()
	if base+size+1<<30 > top {
		return // no room in the guest physical address space
	}
	m.shared = &sharedPages{c: c, base: base, size: size, host: host, mapFn: mapFn, mapped: map[uint64]bool{}, pages: map[uint64]uint32{}}
}

// aboveRAM returns the first GB boundary after RAM and the shared pages.
func (m *PhysMem) aboveRAM() uint64 {
	end := m.Base + m.Size
	if s := m.shared; s != nil {
		end = s.base + s.size
	}
	return (end + 1<<30 - 1) &^ (1<<30 - 1)
}

// sharedIndex returns the cache page at pa.
func (m *PhysMem) sharedIndex(pa uint64) (uint32, bool) {
	s := m.shared
	if s == nil || pa < s.base || pa >= s.base+s.size {
		return 0, false
	}
	return uint32((pa - s.base) / uint64(s.c.Unit())), true
}

// SharedGet returns the guest physical address of a read-only page of the
// shared page cache holding k (see pcache.Cache.Get), with one reference
// for the caller's mapping. Its reference count is never below 2, so a
// store copies it (copy on write).
func (m *PhysMem) SharedGet(k pcache.Key, load func([]byte)) (uint64, bool) {
	if m.blocks {
		return 0, false // SharedGetBlock
	}
	return m.sharedGet(k, load)
}

// SharedGetBlock is SharedGet for memory mapped in blocks (PhysMem.blocks): k
// names the content of a whole block, and the page returned is the one at off
// in it.
func (m *PhysMem) SharedGetBlock(k pcache.Key, off uint64, load func([]byte)) (uint64, bool) {
	if !m.blocks {
		return 0, false
	}
	pa, ok := m.sharedGet(k, load)
	if ok {
		pa += off
		m.shared.addPage(pa, 1)
	}
	return pa, ok
}

// addPage counts n more references to the page at pa.
func (s *sharedPages) addPage(pa uint64, n uint32) {
	s.mu.Lock()
	if n += s.pages[pa]; n == 0 {
		delete(s.pages, pa)
	} else {
		s.pages[pa] = n
	}
	s.mu.Unlock()
}

func (m *PhysMem) sharedGet(k pcache.Key, load func([]byte)) (uint64, bool) {
	s := m.shared
	if s == nil {
		return 0, false
	}
	i, ok := s.c.Get(k, load)
	if !ok {
		return 0, false
	}
	off := uint64(i) * uint64(s.c.Unit())
	chunk := off / sharedChunk
	s.mu.Lock()
	if !s.mapped[chunk] {
		start := chunk * sharedChunk
		n := min(sharedChunk, s.size-start)
		if err := s.mapFn(s.host+uintptr(start), s.base+start, n, mapRead|mapExecute); err != nil {
			s.mu.Unlock()
			s.c.Unref(i)
			return 0, false
		}
		s.mapped[chunk] = true
	}
	s.mu.Unlock()
	return s.base + off, true
}

// SharedStats returns cache hits and loads by this process.
func (m *PhysMem) SharedStats() (hits, loads int64) {
	if m.shared == nil {
		return 0, 0
	}
	return m.shared.c.Stats.Hits.Load(), m.shared.c.Stats.Loads.Load()
}
