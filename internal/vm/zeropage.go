package vm

import "github.com/shibukawa/bacon/internal/arm64"

// The zero page is one page of zeros that read faults of anonymous memory
// map, read-only, as Linux maps its ZERO_PAGE: a page that is read before it
// is written (memory just mapped, a heap that its allocator looks at, a
// calloc'd array read first) takes no memory until it is written, when the
// write copies it like any shared page. Each took a page of its own: an idle
// Android had 310 MB of pages of zeros.
//
// Its reference count starts at zeroRefs, so that it is never free and
// always counts as shared (copy on write, mprotect keeps it read-only).
const zeroRefs = 1 << 30

// ZeroPage returns the zero page, allocated at the first call; false for
// memory mapped in blocks, whose blocks must be in one block of RAM each.
func (m *PhysMem) ZeroPage() (uint64, bool) {
	if m.blocks {
		return 0, false
	}
	if pa := m.zeroPA.Load(); pa != 0 {
		return pa, true
	}
	m.zeroMu.Lock()
	defer m.zeroMu.Unlock()
	if pa := m.zeroPA.Load(); pa != 0 {
		return pa, true
	}
	pa, err := m.AllocPage() // cleared
	if err != nil {
		return 0, false
	}
	m.mu.Lock()
	m.ref[(pa-m.Base)>>arm64.PageShift] = zeroRefs
	m.mu.Unlock()
	m.zeroPA.Store(pa)
	return pa, true
}
