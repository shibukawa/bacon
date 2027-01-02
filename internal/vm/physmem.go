package vm

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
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
	zeroMu   sync.Mutex
	zeroPA   atomic.Uint64  // the zero page (zeropage.go); 0: none yet
	pressure pressureCounts // reclaim and refaults, for the kernel's PSI (pressure.go); imgMu

	mapFn, unmapFn func(off, size uint64) error // see setRAMHooks

	// ram, if set, gives the chunks their memory instead of anonymous host
	// memory, so that other processes can map guest RAM too (sysemu_linux.go).
	ram ramBacking

	// Windows expose host memory that is not guest RAM; see window.go.
	windows winTable
	shared  *sharedPages // pages of the cross-container cache; see shared.go

	// blocks makes address spaces and the file cache take pages in blocks
	// of blockPages, for backends that map guest memory a block at a time
	// (the stub backend: the pages of a Mac are 16 KB).
	blocks   bool
	resv     []atomic.Uint64  // pages reserved and not used yet (Reserved)
	orphans  map[uint64]uint8 // block -> reserved pages no address space owns (keepOrphans)
	imgBlk   []atomic.Uint64  // blocks of the file cache, a bit each (FileBlock)
	wholeBlk []uint64         // blocks given out whole (allocBlock), a bit each; m.mu
	resvOnce sync.Once

	// layout, if set, is where address spaces put their stack, mmap area
	// and executables (mm.layouter): PIE base, mmap top, stack top.
	layout  *[3]uint64
	hintMin uint64 // see HintMin

	// windowAfter, if set, implements WindowAfter.
	windowAfter func(end uint64) (addr, size uint64)

	// kernelEntry is the top-level page table entry that every address
	// space shares, for a ring-0 stub (amd64.KernelHalf); 0 if none.
	kernelEntry uint64
}

// MmapAlign implements mm.aligner: memory mapped in blocks wants mappings
// to start at a block.
func (m *PhysMem) MmapAlign() uint64 {
	if m.blocks {
		return blockPages * arm64.PageSize
	}
	return arm64.PageSize
}

// Layout implements mm.layouter: the guest code of some backends cannot use
// the whole address space.
func (m *PhysMem) Layout() (pieBase, mmapTop, stackTop uint64, ok bool) {
	if m.layout == nil {
		return 0, 0, 0, false
	}
	return m.layout[0], m.layout[1], m.layout[2], true
}

// HintMin is the lowest address that mmap gives for a hint: below, the
// guest's memory cannot be used natively (the stub backend's stubLow), so
// a hint there is as none. MAP_FIXED still goes anywhere.
func (m *PhysMem) HintMin() uint64 { return m.hintMin }

// WindowAfter implements mm.windower: the stub backend keeps a window of
// its system call code after an executable at low addresses (see
// stub_fast_windows_arm64.go).
func (m *PhysMem) WindowAfter(end uint64) (addr, size uint64) {
	if m.windowAfter == nil {
		return 0, 0
	}
	return m.windowAfter(end)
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
		return m.shared.c.Page(i)[pa%uint64(m.shared.c.Unit()):][:n]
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
	var stalled time.Time // since the first reclaim: the caller waits for memory
	defer func() {
		if !stalled.IsZero() {
			m.addStall(time.Since(stalled))
		}
	}()
	for {
		pa, err := m.allocPage(owner)
		if err == nil {
			return pa, err
		}
		if stalled.IsZero() {
			stalled = time.Now()
		}
		if m.reclaimN(reclaimBatch, true) == 0 {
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
		if m.blocks {
			m.shared.addPage(pa&^arm64.PageMask, 1)
		}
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

// refBufs keep the buffers of RefCounts, which is called for every page of a
// process each time its memory use is read.
var refBufs = sync.Pool{New: func() any { return new(refBuf) }}

type refBuf struct {
	shared []uint32
	at     []int
}

// RefCounts is RefCount of each page of pas, into counts, taking m.mu once:
// /proc/<pid>/status counts the shared pages of a whole address space, and
// taking the lock for each would hold up every page fault meanwhile.
func (m *PhysMem) RefCounts(pas []uint64, counts []uint32) {
	b := refBufs.Get().(*refBuf)
	defer refBufs.Put(b)
	shared, at := b.shared[:0], b.at[:0] // indexes in the shared page cache, and where in pas they are
	defer func() { b.shared, b.at = shared[:0], at[:0] }()
	locked := false
	for i, pa := range pas {
		if j, ok := m.sharedIndex(pa); ok {
			shared, at = append(shared, j), append(at, i)
			continue
		}
		if pa >= m.Base+m.Size {
			if locked {
				m.mu.Unlock() // the windows have a lock of their own
				locked = false
			}
			counts[i] = 0
			if w := m.WindowAt(pa); w != nil {
				counts[i] = uint32(w.live.Load())
			}
			continue
		}
		if !locked {
			m.mu.Lock()
			locked = true
		}
		counts[i] = m.ref[(pa-m.Base)>>arm64.PageShift]
	}
	if locked {
		m.mu.Unlock()
	}
	if len(shared) > 0 {
		m.shared.c.RefsEach(shared, func(i, refs int) {
			counts[at[i]] = uint32(refs) + 1 // the cache's: never written in place
		})
	}
}

// inRAM reports whether pa is a page of guest RAM (not of the shared page
// cache or a window), whose references are in m.ref.
func (m *PhysMem) inRAM(pa uint64) bool {
	if _, ok := m.sharedIndex(pa); ok {
		return false
	}
	return pa >= m.Base && pa < m.Base+m.Size
}

// RefMany is Ref for each page of pas, with m.mu taken once (a fork).
func (m *PhysMem) RefMany(pas []uint64) {
	var other []uint64
	m.mu.Lock()
	for _, pa := range pas {
		if m.inRAM(pa) {
			m.ref[(pa-m.Base)>>arm64.PageShift]++
		} else {
			other = append(other, pa)
		}
	}
	m.mu.Unlock()
	for _, pa := range other {
		m.Ref(pa)
	}
}

// FreeMany is FreePage for each page of pas, with m.mu taken once for
// those that keep other references, and for all of them unless the memory
// is in blocks (the end of a process, a munmap).
func (m *PhysMem) FreeMany(pas []uint64) {
	var other []uint64
	m.mu.Lock()
	for _, pa := range pas {
		if !m.inRAM(pa) {
			other = append(other, pa)
			continue
		}
		pfn := uint32((pa - m.Base) >> arm64.PageShift)
		switch r := m.ref[pfn]; {
		case r > 1:
			m.ref[pfn]--
		case r == 1 && !m.blocks:
			m.ref[pfn] = 0
			m.putPage(pfn)
		default: // the last of a block, or a double free: FreePage knows
			other = append(other, pa)
		}
	}
	m.mu.Unlock()
	for _, pa := range other {
		m.FreePage(pa)
	}
}

// FreePage drops one reference and frees the page when it reaches zero.
func (m *PhysMem) FreePage(pa uint64) {
	if i, ok := m.sharedIndex(pa); ok {
		if m.blocks {
			m.shared.addPage(pa&^arm64.PageMask, ^uint32(0))
		}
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
	freed := m.ref[pfn] == 0
	if freed && m.blocks && m.blockBusy(pfn) {
		// A page of a block given out whole whose other pages are still
		// in use: kept for the block (an orphan, see takeOrphan) rather
		// than given to anything, a page table say, so that the block
		// can still be mapped whole once its address space needs the
		// page again (a munmap and a mmap over it).
		m.ref[pfn] = 1
		m.keepOrphans(pa&^(blockPages*arm64.PageSize-1), 1<<(pfn%blockPages))
		m.mu.Unlock()
		if m.imgBlk != nil {
			m.setFileBlock(pa, false)
		}
		clear(m.Page(pa))
		m.setReserved(pa, true)
		return
	}
	var orphans []uint64
	if freed {
		orphans = m.putFreed(pfn)
	}
	m.mu.Unlock()
	if orphans != nil {
		m.freeOrphans(pfn, orphans)
	}
}

// putFreed gives back page pfn, whose last reference went, and returns the
// orphans of its block that go with it (blockFreed), for freeOrphans.
// Called with m.mu held.
func (m *PhysMem) putFreed(pfn uint32) []uint64 {
	m.putPage(pfn)
	if m.imgBlk != nil {
		// The block no longer holds just the one file's pages.
		m.setFileBlock(m.Base+uint64(pfn)<<arm64.PageShift, false)
	}
	if !m.blocks {
		return nil
	}
	orphans := m.blockFreed(pfn)
	if orphans == nil {
		m.blockGone(pfn)
	}
	return orphans
}

// freeOrphans frees the orphans that putFreed returned for pfn. They go
// with the block's last page, all at once: freed one by one, each would
// keep the block busy for the next.
func (m *PhysMem) freeOrphans(pfn uint32, orphans []uint64) {
	for _, o := range orphans {
		m.setReserved(o, false)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range orphans {
		q := uint32((o - m.Base) >> arm64.PageShift)
		if m.ref[q] != 1 {
			panic(fmt.Sprintf("vm: orphan %#x with %d references", o, m.ref[q]))
		}
		m.ref[q] = 0
		m.putPage(q)
	}
	m.blockGone(pfn)
}

// keepOrphans keeps the unused pages of a block reservation (blockSpace)
// whose address space ended while other processes still use its pages,
// so that they can still map the block as a whole. blockFreed gives them
// back with the last of those pages. Called with m.mu held.
func (m *PhysMem) keepOrphans(pa uint64, unused uint8) {
	if m.orphans == nil {
		m.orphans = map[uint64]uint8{}
	}
	m.orphans[pa] |= unused
}

// blockFreed is called when page pfn was freed: if the others of its block
// that are not orphans are free too, it returns the orphans, to be freed.
// Called with m.mu held.
func (m *PhysMem) blockFreed(pfn uint32) []uint64 {
	first := pfn &^ (blockPages - 1)
	pa := m.Base + uint64(first)<<arm64.PageShift
	mask, ok := m.orphans[pa]
	if !ok {
		return nil
	}
	for k := uint32(0); k < blockPages; k++ {
		if mask&(1<<k) == 0 && m.ref[first+k] != 0 {
			return nil
		}
	}
	delete(m.orphans, pa)
	var out []uint64
	for k := uint64(0); k < blockPages; k++ {
		if mask&(1<<k) != 0 {
			out = append(out, pa+k*arm64.PageSize)
		}
	}
	return out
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
		m.pressure.loaded(id, off)
	}
	m.Ref(pa)
	return pa, nil
}

// ImageGetAt is ImageGet with a load that is told which offset to load.
// For memory mapped in blocks (PhysMem.blocks), it loads and caches the
// pages of the file's whole block at once, in a block of RAM, so that a
// mapping of the file can be mapped as whole blocks too.
func (m *PhysMem) ImageGetAt(id, off uint64, load func(off uint64, b []byte)) (uint64, error) {
	if !m.blocks {
		return m.ImageGet(id, off, func(b []byte) { load(off, b) })
	}
	m.initBlocks()
	const bsize = blockPages * arm64.PageSize
	bo := off &^ (bsize - 1)
	m.imgMu.Lock()
	f := m.imgCache[id]
	if f == nil {
		f = &imageFile{pages: map[uint64]uint64{}}
		m.imgCache[id] = f
	}
	if pa0, ok := f.pages[bo]; ok && (pa0-m.Base)%bsize == 0 {
		whole := true
		for k := uint64(1); k < blockPages; k++ {
			if pa, ok := f.pages[bo+k*arm64.PageSize]; !ok || pa != pa0+k*arm64.PageSize {
				whole = false
				break
			}
		}
		if whole {
			pa := pa0 + (off - bo)
			m.imgHits++
			m.Ref(pa)
			m.imgMu.Unlock()
			return pa, nil
		}
	}
	f.loading++
	gen := f.gen
	m.imgMu.Unlock()

	pa0, err := m.allocBlock(func() *pageOwner { return m.chunks.file })
	if err == nil {
		m.setFileBlock(pa0, true)
	}
	for err == nil {
		for k := uint64(0); k < blockPages; k++ {
			load(bo+k*arm64.PageSize, m.Page(pa0+k*arm64.PageSize))
		}
		m.imgMu.Lock()
		if f.gen == gen {
			break
		}
		gen = f.gen
		m.imgMu.Unlock()
		for k := uint64(0); k < blockPages; k++ {
			clear(m.Page(pa0 + k*arm64.PageSize))
		}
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
	pa := pa0 + (off - bo)
	if f.private {
		// Not cached: only the caller's page is kept.
		for k := uint64(0); k < blockPages; k++ {
			if p := pa0 + k*arm64.PageSize; p != pa {
				m.FreePage(p)
			}
		}
		return pa, nil
	}
	// The block replaces whatever pages of it were cached; each new page's
	// reference is the cache's.
	for k := uint64(0); k < blockPages; k++ {
		o := bo + k*arm64.PageSize
		if old, ok := f.pages[o]; ok {
			m.FreePage(old)
		} else {
			m.imgPages++
			m.pressure.loaded(id, o)
		}
		f.pages[o] = pa0 + k*arm64.PageSize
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
//
// They are freed as by FreePage, which keeps the blocks right: the block of
// such a page no longer holds just its file (FileBlock), nor is it given out
// whole. FreePage would keep a page of a whole block whose other pages are
// in use, as an orphan; here memory is short, so the block is given up
// (breakBlock) and the page freed for anything.
func (m *PhysMem) reclaim() bool { return m.reclaimN(reclaimBatch, true) > 0 }

// reclaimN is reclaim of up to n pages, which returns how many it freed; direct
// tells an allocation that waits for them from the kernel's kswapd.
func (m *PhysMem) reclaimN(n int, direct bool) int {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	type orphaned struct {
		pfn     uint32
		orphans []uint64
	}
	var later []orphaned
	freed := 0
	m.mu.Lock()
	for id, f := range m.imgCache {
		for o, pa := range f.pages {
			pfn := uint32((pa - m.Base) >> arm64.PageShift)
			if m.ref[pfn] != 1 {
				continue
			}
			if m.blocks && m.blockBusy(pfn) {
				m.breakBlock(pfn)
			}
			m.ref[pfn] = 0 // the cache's reference
			if orphans := m.putFreed(pfn); orphans != nil {
				later = append(later, orphaned{pfn, orphans})
			}
			delete(f.pages, o)
			m.imgPages--
			m.pressure.evicted(id, o)
			if freed++; freed == n {
				break
			}
		}
		m.imgDropEmpty(id, f)
		if freed == n {
			break
		}
	}
	m.mu.Unlock()
	for _, l := range later {
		m.freeOrphans(l.pfn, l.orphans)
	}
	m.pressure.reclaimed(n, freed, direct)
	return freed
}

// ImageStats returns the number of unique shared image pages and how many
// page copies were avoided by reuse.
func (m *PhysMem) ImageStats() (unique, saved int) {
	m.imgMu.Lock()
	defer m.imgMu.Unlock()
	return m.imgPages, int(m.imgHits)
}

// FileBlock reports whether the block at pa holds pages of one file of the
// file cache, all of them still in use. A backend may then map pages of it
// that the guest does not map, read-only, with the others: what they show
// is more of the same file.
func (m *PhysMem) FileBlock(pa uint64) bool {
	if _, ok := m.sharedIndex(pa); ok {
		return true
	}
	if m.imgBlk == nil || pa < m.Base || pa >= m.Base+m.Size {
		return false
	}
	b := (pa - m.Base) / (blockPages * arm64.PageSize)
	return m.imgBlk[b/64].Load()&(1<<(b%64)) != 0
}

func (m *PhysMem) setFileBlock(pa uint64, on bool) {
	if m.imgBlk == nil {
		return
	}
	b := (pa - m.Base) / (blockPages * arm64.PageSize)
	if on {
		m.imgBlk[b/64].Or(1 << (b % 64))
	} else if m.imgBlk[b/64].Load()&(1<<(b%64)) != 0 {
		m.imgBlk[b/64].And(^uint64(1 << (b % 64)))
	}
}
