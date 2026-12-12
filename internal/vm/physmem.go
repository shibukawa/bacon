package vm

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"github.com/yoshi/tct/internal/arm64"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procVirtualAlloc = kernel32.NewProc("VirtualAlloc")
	procVirtualFree  = kernel32.NewProc("VirtualFree")
)

const (
	memCommit     = 0x1000
	memReserve    = 0x2000
	memRelease    = 0x8000
	pageReadWrite = 0x04
)

var ErrNoMem = errors.New("vm: out of guest memory")

// PhysMem is guest RAM: one host allocation mapped at guest PA Base.
// Pages are handed out individually and reference counted so that
// fork can share them copy-on-write.
type PhysMem struct {
	Base uint64 // guest physical base
	Size uint64
	host unsafe.Pointer

	mu   sync.Mutex
	free []uint32 // free page frame numbers (relative)
	next uint32   // first never-used frame
	ref  []uint32
}

func NewPhysMem(base, size uint64) (*PhysMem, error) {
	h, _, err := procVirtualAlloc.Call(0, uintptr(size), memReserve|memCommit, pageReadWrite)
	if h == 0 {
		return nil, fmt.Errorf("VirtualAlloc(%d): %w", size, err)
	}
	return &PhysMem{
		Base: base, Size: size, host: *(*unsafe.Pointer)(unsafe.Pointer(&h)),
		ref: make([]uint32, size/arm64.PageSize),
	}, nil
}

func (m *PhysMem) HostAddr() uintptr { return uintptr(m.host) }

func (m *PhysMem) Close() {
	if m.host != nil {
		procVirtualFree.Call(uintptr(m.host), 0, memRelease)
		m.host = nil
	}
}

// Bytes returns a host slice for guest physical [pa, pa+n).
func (m *PhysMem) Bytes(pa uint64, n int) []byte {
	off := pa - m.Base
	if pa < m.Base || off+uint64(n) > m.Size {
		panic(fmt.Sprintf("vm: PA %#x+%d out of range", pa, n))
	}
	return unsafe.Slice((*byte)(unsafe.Add(m.host, off)), n)
}

// Page returns the 4KB page containing pa.
func (m *PhysMem) Page(pa uint64) []byte {
	return m.Bytes(pa&^arm64.PageMask, arm64.PageSize)
}

func (m *PhysMem) AllocPage() (uint64, error) {
	m.mu.Lock()
	var pfn uint32
	if n := len(m.free); n > 0 {
		pfn = m.free[n-1]
		m.free = m.free[:n-1]
	} else if uint64(m.next) < m.Size/arm64.PageSize {
		pfn = m.next
		m.next++
	} else {
		m.mu.Unlock()
		return 0, ErrNoMem
	}
	m.ref[pfn] = 1
	m.mu.Unlock()
	pa := m.Base + uint64(pfn)<<arm64.PageShift
	clear(m.Page(pa))
	return pa, nil
}

// Ref increments the page reference count (for COW sharing).
func (m *PhysMem) Ref(pa uint64) {
	m.mu.Lock()
	m.ref[(pa-m.Base)>>arm64.PageShift]++
	m.mu.Unlock()
}

// RefCount returns the current reference count.
func (m *PhysMem) RefCount(pa uint64) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ref[(pa-m.Base)>>arm64.PageShift]
}

// FreePage drops one reference and frees the page when it reaches zero.
func (m *PhysMem) FreePage(pa uint64) {
	pfn := uint32((pa - m.Base) >> arm64.PageShift)
	m.mu.Lock()
	if m.ref[pfn] == 0 {
		m.mu.Unlock()
		panic(fmt.Sprintf("vm: double free of PA %#x", pa))
	}
	m.ref[pfn]--
	if m.ref[pfn] == 0 {
		m.free = append(m.free, pfn)
	}
	m.mu.Unlock()
}

// Used returns the number of allocated pages.
func (m *PhysMem) Used() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return int(m.next) - len(m.free)
}
