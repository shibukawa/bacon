package vm

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/pcache"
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

// commitChunk is the granularity at which reserved guest RAM is backed by
// real memory. The whole region is reserved up front (cheap address space),
// but committed 2 MiB at a time as the high-water mark grows, so an idle
// container charges only the memory it has actually touched.
const commitChunk = 2 << 20

// PhysMem is guest RAM: one host allocation mapped at guest PA Base.
// Pages are handed out individually and reference counted so that
// fork can share them copy-on-write.
type PhysMem struct {
	Base uint64 // guest physical base
	Size uint64
	host unsafe.Pointer

	mu        sync.Mutex
	free      []uint32 // free page frame numbers (relative)
	next      uint32   // first never-used frame
	ref       []uint32
	committed uint64 // bytes of the region committed so far (chunk-aligned)

	imgMu    sync.Mutex            // taken before mu
	imgCache map[uint64]*imageFile // file id -> shared read-only pages
	imgPages int                   // pages in imgCache
	imgHits  uint64                // reuses of a cached page (pages saved)

	// onCommit maps a freshly committed [off, off+size) host range into the
	// partition's guest physical address space. Guest RAM must be mapped
	// chunk by chunk because WHvMapGpaRange locks the host pages.
	onCommit func(off, size uint64) error

	// Windows expose host memory that is not guest RAM; see window.go.
	windows winTable
	shared  *sharedPages // pages of the cross-container cache; see shared.go
}

func NewPhysMem(base, size uint64) (*PhysMem, error) {
	// Reserve the whole region; commit lazily in AllocPage.
	h, _, err := procVirtualAlloc.Call(0, uintptr(size), memReserve, pageReadWrite)
	if h == 0 {
		return nil, fmt.Errorf("VirtualAlloc(reserve %d): %w", size, err)
	}
	return &PhysMem{
		Base: base, Size: size, host: *(*unsafe.Pointer)(unsafe.Pointer(&h)),
		ref: make([]uint32, size/arm64.PageSize), imgCache: map[uint64]*imageFile{},
	}, nil
}

// ensureCommitted makes sure the chunk holding relative offset off is backed.
// Called with m.mu held.
func (m *PhysMem) ensureCommitted(off uint64) error {
	if off < m.committed {
		return nil
	}
	end := (off/commitChunk + 1) * commitChunk
	if end > m.Size {
		end = m.Size
	}
	addr := unsafe.Add(m.host, m.committed)
	r, _, err := procVirtualAlloc.Call(uintptr(addr), uintptr(end-m.committed), memCommit, pageReadWrite)
	if r == 0 {
		return fmt.Errorf("VirtualAlloc(commit %d): %w", end-m.committed, err)
	}
	start := m.committed
	m.committed = end
	if m.onCommit != nil {
		if err := m.onCommit(start, end-start); err != nil {
			return err
		}
	}
	return nil
}

// SetCommitHook installs the GPA-mapping callback. Must be set before the
// first AllocPage.
func (m *PhysMem) SetCommitHook(fn func(off, size uint64) error) { m.onCommit = fn }

func (m *PhysMem) HostAddr() uintptr { return uintptr(m.host) }

func (m *PhysMem) Close() {
	if m.host != nil {
		procVirtualFree.Call(uintptr(m.host), 0, memRelease)
		m.host = nil
	}
}

// Bytes returns a host slice for guest physical [pa, pa+n).
func (m *PhysMem) Bytes(pa uint64, n int) []byte {
	if i, ok := m.sharedIndex(pa); ok {
		return m.shared.c.Page(i)[pa%pcache.PageSize:][:n]
	}
	if w := m.window(pa); w != nil {
		return w.bytes(pa, n)
	}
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

// AllocPage returns a zeroed page with one reference. When memory runs out it
// takes pages back from the file page cache.
func (m *PhysMem) AllocPage() (uint64, error) {
	for {
		pa, err := m.allocPage()
		if err == nil || !m.reclaim() {
			return pa, err
		}
	}
}

func (m *PhysMem) allocPage() (uint64, error) {
	m.mu.Lock()
	var pfn uint32
	if n := len(m.free); n > 0 {
		pfn = m.free[n-1]
		m.free = m.free[:n-1]
	} else if uint64(m.next) < m.Size/arm64.PageSize {
		pfn = m.next
		if err := m.ensureCommitted(uint64(pfn) << arm64.PageShift); err != nil {
			m.mu.Unlock()
			return 0, err
		}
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
	if i, ok := m.sharedIndex(pa); ok {
		m.shared.c.Ref(i)
		return
	}
	if w := m.window(pa); w != nil {
		w.live.Add(1)
		return
	}
	m.mu.Lock()
	m.ref[(pa-m.Base)>>arm64.PageShift]++
	m.mu.Unlock()
}

// RefCount returns the current reference count.
func (m *PhysMem) RefCount(pa uint64) uint32 {
	if i, ok := m.sharedIndex(pa); ok {
		return uint32(m.shared.c.Refs(i)) + 1 // the cache's: never written in place
	}
	if w := m.window(pa); w != nil {
		return uint32(w.live.Load())
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ref[(pa-m.Base)>>arm64.PageShift]
}

// FreePage drops one reference and frees the page when it reaches zero.
func (m *PhysMem) FreePage(pa uint64) {
	if i, ok := m.sharedIndex(pa); ok {
		m.shared.c.Unref(i)
		return
	}
	if w := m.window(pa); w != nil {
		m.PutWindow(w)
		return
	}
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

// imageFile holds the cached pages of one file.
type imageFile struct {
	pages   map[uint64]uint64 // offset -> page; the cache holds one reference
	gen     uint64            // bumped by every invalidation
	loading int               // ImageGet calls reading the file right now
	private bool              // never cache (see ImageDisable)
}

// ImageGet returns a read-only physical page holding the content for
// (id, off), loading it with load on first use. All mappings of the same
// read-only file page across processes in this container share it (copy on
// write via the normal refcount path). The cache keeps one reference so the
// page survives after every mapping unmaps, until the file changes
// (ImageInvalidate) or memory runs out (reclaim); the returned page carries
// an additional reference for the caller's mapping.
func (m *PhysMem) ImageGet(id, off uint64, load func([]byte)) (uint64, error) {
	m.imgMu.Lock()
	f := m.imgCache[id]
	if f == nil {
		f = &imageFile{pages: map[uint64]uint64{}}
		m.imgCache[id] = f
	}
	if pa, ok := f.pages[off]; ok {
		m.imgHits++
		m.Ref(pa) // under imgMu, so that the page cannot be reclaimed
		m.imgMu.Unlock()
		return pa, nil
	}
	f.loading++ // keeps f in imgCache, where an invalidation finds it
	gen := f.gen
	m.imgMu.Unlock()

	pa, err := m.AllocPage() // ref = 1: the caller's mapping
	for err == nil {
		load(m.Page(pa))
		m.imgMu.Lock()
		if f.gen == gen {
			break
		}
		// The file changed meanwhile; what was read may be old.
		gen = f.gen
		m.imgMu.Unlock()
		clear(m.Page(pa))
	}
	if err != nil {
		m.imgMu.Lock()
	}
	defer m.imgMu.Unlock()
	f.loading--
	if err != nil {
		m.imgDropEmpty(id, f)
		return 0, err
	}
	if f.private {
		return pa, nil
	}
	if existing, ok := f.pages[off]; ok { // lost a race; reuse the winner
		m.FreePage(pa)
		pa = existing
	} else {
		f.pages[off] = pa
		m.imgPages++
	}
	m.Ref(pa)
	return pa, nil
}

// imgDropEmpty forgets a file without pages. Called with imgMu held.
func (m *PhysMem) imgDropEmpty(id uint64, f *imageFile) {
	if len(f.pages) == 0 && f.loading == 0 && !f.private {
		delete(m.imgCache, id)
	}
}

// ImageInvalidate forgets the cached pages of file id that overlap
// [off, off+n); n < 0 means to the end of the file. Call it after changing
// the file. Existing mappings keep the pages they already use.
func (m *PhysMem) ImageInvalidate(id uint64, off, n int64) {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	if f := m.imgCache[id]; f != nil {
		m.imgInvalidate(f, off, n)
		m.imgDropEmpty(id, f)
	}
}

func (m *PhysMem) imgInvalidate(f *imageFile, off, n int64) {
	f.gen++
	drop := func(o, pa uint64) {
		delete(f.pages, o)
		m.imgPages--
		m.FreePage(pa)
	}
	first := uint64(off) &^ arm64.PageMask
	if n >= 0 && uint64(n)/arm64.PageSize < uint64(len(f.pages)) {
		for o := first; o < uint64(off+n); o += arm64.PageSize {
			if pa, ok := f.pages[o]; ok {
				drop(o, pa)
			}
		}
		return
	}
	for o, pa := range f.pages {
		if o >= first && (n < 0 || o < uint64(off+n)) {
			drop(o, pa)
		}
	}
}

// ImageDisable stops caching file id for good. Used once the file can change
// without a system call (writable shared mappings).
func (m *PhysMem) ImageDisable(id uint64) {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	f := m.imgCache[id]
	if f == nil {
		f = &imageFile{pages: map[uint64]uint64{}}
		m.imgCache[id] = f
	}
	m.imgInvalidate(f, 0, -1)
	f.private = true
}

// reclaimBatch limits how many cached pages one reclaim frees, so that a
// container short of memory does not lose its whole cache at once.
const reclaimBatch = 1024

// reclaim frees cached pages no mapping uses and reports whether it freed
// any. Pages are picked in map order, i.e. arbitrarily.
func (m *PhysMem) reclaim() bool {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	freed := 0
	for id, f := range m.imgCache {
		for o, pa := range f.pages {
			pfn := uint32((pa - m.Base) >> arm64.PageShift)
			if m.ref[pfn] != 1 {
				continue
			}
			m.ref[pfn] = 0
			m.free = append(m.free, pfn)
			delete(f.pages, o)
			m.imgPages--
			if freed++; freed == reclaimBatch {
				break
			}
		}
		m.imgDropEmpty(id, f)
		if freed == reclaimBatch {
			break
		}
	}
	return freed > 0
}

// ImageStats returns the number of unique shared image pages and how many
// page copies were avoided by reuse.
func (m *PhysMem) ImageStats() (unique, saved int) {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	return m.imgPages, int(m.imgHits)
}
