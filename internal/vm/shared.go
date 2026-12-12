//go:build windows

package vm

import (
	"sync"

	"github.com/shibukawa/tct/internal/pcache"
	"github.com/shibukawa/tct/internal/whp"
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
}

// attachShared places c's pages below top and returns the new top for the
// other host windows.
func (m *PhysMem) attachShared(c *pcache.Cache, top uint64, mapFn func(uintptr, uint64, uint64, uint32) error) uint64 {
	host, size := c.DataHost()
	base := (top - size) &^ (1<<30 - 1)
	if base <= m.Base+m.Size+1<<30 {
		return top // no room in the guest physical address space
	}
	m.shared = &sharedPages{c: c, base: base, size: size, host: host, mapFn: mapFn, mapped: map[uint64]bool{}}
	return base
}

// sharedIndex returns the cache page at pa.
func (m *PhysMem) sharedIndex(pa uint64) (uint32, bool) {
	s := m.shared
	if s == nil || pa < s.base || pa >= s.base+s.size {
		return 0, false
	}
	return uint32((pa - s.base) / pcache.PageSize), true
}

// SharedGet returns the guest physical address of a read-only page of the
// shared page cache holding k (see pcache.Cache.Get), with one reference
// for the caller's mapping. Its reference count is never below 2, so a
// store copies it (copy on write).
func (m *PhysMem) SharedGet(k pcache.Key, load func([]byte)) (uint64, bool) {
	s := m.shared
	if s == nil {
		return 0, false
	}
	i, ok := s.c.Get(k, load)
	if !ok {
		return 0, false
	}
	off := uint64(i) * pcache.PageSize
	chunk := off / sharedChunk
	s.mu.Lock()
	if !s.mapped[chunk] {
		start := chunk * sharedChunk
		n := min(sharedChunk, s.size-start)
		if err := s.mapFn(s.host+uintptr(start), s.base+start, n, whp.MapRead|whp.MapExecute); err != nil {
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
