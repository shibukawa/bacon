package vm

import "github.com/shibukawa/bacon/internal/arm64"

// The zero page is one page of zeros, read-only, that the zero sweep
// (mm/zerosweep.go) maps in place of pages of anonymous memory that hold
// only zeros, as Linux's KSM maps its ZERO_PAGE: they take no memory until
// they are written, when the write copies it like any shared page. An idle
// Android had 290 MB of pages of zeros.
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
