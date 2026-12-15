package vm

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/pcache"
)

var ErrNoMem = errors.New("vm: out of guest memory")

// PhysMem is guest RAM: one host allocation mapped at guest PA Base.
// Pages are handed out individually and reference counted so that
// fork can share them copy-on-write.
type PhysMem struct {
	Base uint64 // guest physical base
	Size uint64
	host unsafe.Pointer

	mu     sync.Mutex
	ref    []uint32   // by page frame number (relative)
	chunks chunkTable // which pages are free; see chunks.go

	imgMu    sync.Mutex            // taken before mu
	imgCache map[uint64]*imageFile // file id -> shared read-only pages
	imgPages int                   // pages in imgCache
	imgHits  uint64                // reuses of a cached page (pages saved)

	mapFn, unmapFn func(off, size uint64) error // see setRAMHooks

	// ram, if set, gives the chunks their memory instead of anonymous host
	// memory, so that other processes can map guest RAM too (sysemu_linux.go).
	ram ramBacking

	// Windows expose host memory that is not guest RAM; see window.go.
	windows winTable
	shared  *sharedPages // pages of the cross-container cache; see shared.go

	// kernelEntry is the top-level page table entry that every address
	// space shares, for a ring-0 stub (amd64.KernelHalf); 0 if none.
	kernelEntry uint64
}

// KernelEntry implements amd64.KernelHalf.
func (m *PhysMem) KernelEntry() uint64 { return m.kernelEntry }

func NewPhysMem(base, size uint64) (*PhysMem, error) {
	// Reserve the whole region; AllocPage commits what is needed.
	h, err := hostReserve(size)
	if err != nil {
		return nil, err
	}
	m := &PhysMem{
		Base: base, Size: size, host: h,
		ref: make([]uint32, size/arm64.PageSize), imgCache: map[uint64]*imageFile{},
	}
	m.initChunks()
	return m, nil
}

// ramBacking provides the host memory of guest RAM chunks. off is the
// chunk's offset in RAM, addr its address in this process.
type ramBacking interface {
	commit(addr unsafe.Pointer, off, size uint64) error
	decommit(addr unsafe.Pointer, off, size uint64) error
}

// setRAMHooks installs the functions that put [off, off+size) of guest RAM into
// the partition's guest physical address space and take it out. Must be called
// before the first AllocPage.
func (m *PhysMem) setRAMHooks(mapFn, unmapFn func(off, size uint64) error) {
	m.mapFn, m.unmapFn = mapFn, unmapFn
}

func (m *PhysMem) HostAddr() uintptr { return uintptr(m.host) }

func (m *PhysMem) Close() {
	m.StopRelease()
	if m.host != nil {
		hostRelease(m.host, m.Size)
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
	return m.alloc(func() *pageOwner { return m.chunks.anon })
}

// alloc calls owner with m.mu held.
func (m *PhysMem) alloc(owner func() *pageOwner) (uint64, error) {
	for {
		pa, err := m.allocPage(owner)
		if err == nil || !m.reclaim() {
			return pa, err
		}
	}
}

func (m *PhysMem) allocPage(owner func() *pageOwner) (uint64, error) {
	m.mu.Lock()
	pfn, zero, err := m.takePage(owner())
	if err != nil {
		m.mu.Unlock()
		return 0, err
	}
	m.ref[pfn] = 1
	m.mu.Unlock()
	pa := m.Base + uint64(pfn)<<arm64.PageShift
	// A page fresh from the commit is zero already. Not writing it also
	// matters on macOS, where memory that both this process and the guest
	// wrote counts twice in the footprint (what Activity Monitor shows).
	if !zero {
		clear(m.Page(pa))
	}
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
		m.putPage(pfn)
	}
	m.mu.Unlock()
}

// Used returns the number of allocated pages.
func (m *PhysMem) Used() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.chunks.used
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

	pa, err := m.alloc(func() *pageOwner { return m.chunks.file }) // ref = 1: the caller's mapping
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
			m.putPage(pfn)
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
