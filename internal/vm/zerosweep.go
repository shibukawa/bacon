package vm

import (
	"bytes"
	"os"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
)

// ZeroScan tells an address space's zero sweep (mm.AddressSpace.ProtectZero)
// which pages hold only zeros. It reads only pages that the host backs
// already: reading one it does not would make it back that page (macOS
// counts it then in the process's footprint) for nothing, as one that is
// not resident may also be swapped out. It is for one sweep, by one
// goroutine.
type ZeroScan struct {
	m   *PhysMem
	res map[int][]byte // by chunk: residency of its pages of the host (mincore)
}

var zeros [arm64.PageSize]byte

// NewZeroScan returns a ZeroScan, or nil where zero pages are not shared
// (memory in blocks) or the host cannot tell which pages it backs
// (BACON_ZERO_SWEEP=0 turns sweeping off too).
func (m *PhysMem) NewZeroScan() *ZeroScan {
	if m.blocks || !hostResidency || os.Getenv("BACON_ZERO_SWEEP") == "0" {
		return nil
	}
	return &ZeroScan{m: m, res: map[int][]byte{}}
}

// Zero reports whether page pa of guest RAM holds only zeros.
func (s *ZeroScan) Zero(pa uint64) bool {
	m := s.m
	if pa < m.Base || pa >= m.Base+m.Size {
		return false // a window or the shared page cache
	}
	off := pa - m.Base
	i := int(off / commitChunk)
	vec, ok := s.res[i]
	if !ok {
		vec = hostResident(unsafe.Add(m.host, uint64(i)*commitChunk), commitChunk)
		s.res[i] = vec
	}
	hp := off % commitChunk / uint64(hostPage)
	if hp >= uint64(len(vec)) || vec[hp]&1 == 0 {
		return false
	}
	return bytes.Equal(m.Page(pa), zeros[:])
}

var hostPage = os.Getpagesize()
