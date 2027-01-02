// Package mm implements a Linux process address space on top of AArch64
// stage-1 tables in guest physical memory: VMAs, demand paging, COW fork,
// mmap/munmap/mprotect/brk.
package mm

import (
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/pt"
)

const (
	PageSize = pt.PageSize
	pageMask = pt.PageMask

	UserTop   = pt.UserTop
	StackSize = 8 << 20
	MmapMin   = 0x0000_0000_1000_0000
)

// Linux mmap prot/flags.
const (
	PROT_READ  = 1
	PROT_WRITE = 2
	PROT_EXEC  = 4

	MAP_SHARED          = 0x01
	MAP_PRIVATE         = 0x02
	MAP_SHARED_VALIDATE = 0x03
	MAP_FIXED           = 0x10
	MAP_ANONYMOUS       = 0x20
	MAP_32BIT           = 0x40 // x86-64's; the kernel takes it out elsewhere
	MAP_GROWSDOWN       = 0x100
	MAP_NORESERVE       = 0x4000
	MAP_POPULATE        = 0x8000
	MAP_STACK           = 0x20000
	MAP_FIXED_NOREPLACE = 0x100000

	// MapNoMayWrite is bacon's, above the flags that programs pass (they
	// come in 32 bits): Linux's VM_MAYWRITE cleared, a shared mapping that
	// mprotect may not make writable (a memfd sealed against writes).
	MapNoMayWrite = 1 << 40
)

var (
	ErrFault = errors.New("EFAULT")
	ErrNoMem = errors.New("ENOMEM")
	ErrInval = errors.New("EINVAL")
	ErrExist = errors.New("EEXIST")
	ErrAcces = errors.New("EACCES")
)

// Phys is guest physical memory.
type Phys interface {
	pt.Memory
	Page(pa uint64) []byte
	Ref(pa uint64)
	RefCount(pa uint64) uint32
	ImageGet(id, off uint64, load func([]byte)) (uint64, error)
	// SharedGet returns a read-only page of the cross-container page
	// cache (false: not available), with a reference for the mapping.
	SharedGet(k pcache.Key, load func([]byte)) (uint64, bool)
}

// imageGetAter is implemented by a Phys that loads cached file pages
// several at a time (vm.PhysMem.ImageGetAt).
type imageGetAter interface {
	ImageGetAt(id, off uint64, load func(off uint64, b []byte)) (uint64, error)
}

// refCounter is implemented by a Phys that reads many reference counts
// at once (vm.PhysMem.RefCounts).
type refCounter interface {
	RefCounts(pas []uint64, counts []uint32)
}

// refCounts calls fn with the reference count of each page of pas.
func refCounts(phys Phys, pas []uint64, fn func(i int, refs uint32)) {
	if rc, ok := phys.(refCounter); ok {
		bp := countBufs.Get().(*[]uint32)
		counts := *bp
		if cap(counts) < len(pas) {
			counts = make([]uint32, len(pas))
		}
		counts = counts[:len(pas)]
		rc.RefCounts(pas, counts)
		for i, n := range counts {
			fn(i, n)
		}
		*bp = counts[:0]
		countBufs.Put(bp)
		return
	}
	for i, pa := range pas {
		fn(i, phys.RefCount(pa))
	}
}

// zeroPager is implemented by a Phys with a page of zeros that the zero
// sweep maps (vm.PhysMem.ZeroPage).
type zeroPager interface {
	ZeroPage() (uint64, bool)
}

// isZeroPage reports whether pa is the zero page.
func (as *AddressSpace) isZeroPage(pa uint64) bool {
	z, ok := as.basePhys().(zeroPager)
	if !ok {
		return false
	}
	zpa, ok := z.ZeroPage()
	return ok && pa == zpa
}

// countBufs keep the buffers of refCounts: /proc/PID/status and smaps of
// all processes, which system_server reads every few seconds, made one of
// each process's size every time.
var countBufs = sync.Pool{New: func() any { return new([]uint32) }}

// pageBufs are likewise for the pages' addresses.
var pageBufs = sync.Pool{New: func() any { return new([]uint64) }}

// sharedBlockGetter is implemented by a Phys whose shared page cache has
// blocks, for memory mapped in blocks (vm.PhysMem.SharedGetBlock).
type sharedBlockGetter interface {
	SharedGetBlock(k pcache.Key, off uint64, load func([]byte)) (uint64, bool)
}

// blockSpacer is implemented by a Phys that wants each address space to
// say where a page goes when it takes one (vm.PhysMem.NewBlockSpace).
type blockSpacer interface {
	NewBlockSpace() (alloc func(va, near uint64) (uint64, error), end func(), ok bool)
}

// aligner is implemented by a Phys whose mappings work best at addresses
// aligned more than to a page (vm.PhysMem.MmapAlign).
type aligner interface {
	MmapAlign() uint64
}

// MmapAlign passes on the alignment of the memory (aligner).
func (p *spacePhys) MmapAlign() uint64 {
	if a, ok := p.Phys.(aligner); ok {
		return a.MmapAlign()
	}
	return PageSize
}

// basePhys is the memory below the address space's own allocator.
func (as *AddressSpace) basePhys() Phys {
	if p, ok := as.phys.(*spacePhys); ok {
		return p.Phys
	}
	return as.phys
}

// allocAt takes a page for the virtual page va. For memory mapped in
// blocks, it tells where the other pages of va's block already are, so
// that the page can join them.
func (as *AddressSpace) allocAt(va uint64) (uint64, error) {
	if p, ok := as.phys.(*spacePhys); ok && p.allocAt != nil {
		return p.allocAt(va, as.blockOf(va))
	}
	return as.phys.AllocPage()
}

// blockOf returns the RAM block that the present pages of va's block are
// in, if they are all in one at their places, or 0.
func (as *AddressSpace) blockOf(va uint64) uint64 {
	const bsize = 4 * PageSize
	blk := va &^ (bsize - 1)
	var at uint64
	for q := blk; q < blk+bsize; q += PageSize {
		if q == pageDown(va) {
			continue
		}
		d := as.tables.Lookup(q)
		if !pt.Present(d) {
			continue
		}
		b := pt.OA(d) - (q - blk)
		if b%bsize != 0 || at != 0 && b != at {
			return 0
		}
		at = b
	}
	return at
}

// spacer is implemented by a Phys that keeps the pages of each address space
// together; see vm.PhysMem.NewSpace.
type spacer interface {
	NewSpace() (alloc func() (uint64, error), end func())
}

// spacePhys allocates pages for one address space.
type spacePhys struct {
	Phys
	alloc   func() (uint64, error)
	allocAt func(va, near uint64) (uint64, error) // if the memory is mapped in blocks
	end     func()
}

func (p *spacePhys) AllocPage() (uint64, error) { return p.alloc() }

// Layout passes on the layout of the memory, if it has one (layouter).
func (p *spacePhys) Layout() (pieBase, mmapTop, stackTop uint64, ok bool) {
	if l, ok := p.Phys.(layouter); ok {
		return l.Layout()
	}
	return 0, 0, 0, false
}

// KernelEntry passes on the page tables shared by all address spaces, if
// the memory has them (amd64.KernelHalf).
func (p *spacePhys) KernelEntry() uint64 {
	if k, ok := p.Phys.(interface{ KernelEntry() uint64 }); ok {
		return k.KernelEntry()
	}
	return 0
}

// PageKeyed is implemented by a mapping source whose page at off is
// immutable image content that all containers can share. load fills the
// key's bytes from that content (not from whatever the file holds later).
// size is that of a page or, for memory mapped in blocks, a block.
type PageKeyed interface {
	PageKey(off, size int64) (k pcache.Key, load func([]byte), ok bool)
}

// Identified is implemented by a file-backed mapping source whose read-only
// pages can be shared across mappings. CacheID returns the file's non-zero id
// (0 = not shareable). Whoever changes the file must invalidate its pages.
type Identified interface{ CacheID() uint64 }

// Backing is a file that can back a mapping.
type Backing interface {
	io.ReaderAt
}

// inMemory reports whether reading f is no file I/O, as it says itself.
func inMemory(f Backing) bool {
	m, ok := f.(interface{ InMemory() bool })
	return ok && m.InMemory()
}

// SharedObject backs MAP_SHARED mappings: a set of physical pages indexed by
// page offset, shared by every mapping of the object. The creator and every
// VMA hold the object; the pages are given back when the last of them lets go.
type SharedObject struct {
	mu    sync.Mutex
	users int
	pages map[uint64]uint64 // page index -> PA (holding one ref)
	clean map[uint64]uint64 // page index -> hash of the contents in the file
	file  Backing
	wfile FileWriter  // write-back target for MAP_SHARED file mappings
	wrote func(n int) // told about write-backs; may be nil
	phys  Phys
	near  uint64 // pages that a fault fills in (SetFaultAround); 0: one
	mem   uint64 // memory type of its pages in the page tables (pt.MemWC...)
	idle  func() // called when only the creator holds it again (SetIdle)
}

// SetIdle has f called whenever the last mapping lets go of the object and
// only its creator holds it, without the object's lock. The creator may then
// Release it, if nothing can map it any more.
func (o *SharedObject) SetIdle(f func()) {
	o.mu.Lock()
	o.idle = f
	o.mu.Unlock()
}

// Idle reports whether only the creator holds the object.
func (o *SharedObject) Idle() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.users == 1
}

// FileWriter is a file that shared mappings write back to.
type FileWriter interface {
	WriteAt(p []byte, off int64) (int, error)
	Size() int64
}

// SetWriter enables write-back of mapped pages to w. wrote, unless nil, gets
// the size of each write.
func (o *SharedObject) SetWriter(w FileWriter, wrote func(n int)) {
	o.mu.Lock()
	o.wfile, o.wrote = w, wrote
	o.mu.Unlock()
}

// flush writes the file itself to disk, if it is on one.
func (o *SharedObject) flush() error {
	o.mu.Lock()
	w := o.wfile
	o.mu.Unlock()
	if s, ok := w.(interface{ Sync() error }); ok {
		return s.Sync()
	}
	return nil
}

// pageSeed hashes page contents to find the pages guests stored to.
var pageSeed = maphash.MakeSeed()

// WriteBack stores pages that guests changed into the file (up to its size)
// and forgets pages that are no longer mapped. Unchanged pages must not be
// written: the file may have been edited on the host since.
func (o *SharedObject) WriteBack() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.writeBack()
}

// writeBack is WriteBack with o.mu held.
func (o *SharedObject) writeBack() {
	if o.file == nil || len(o.pages) == 0 {
		return
	}
	var size int64
	if o.wfile != nil {
		size = o.wfile.Size()
	}
	buf := make([]byte, PageSize)
	for idx, pa := range o.pages {
		unused := o.phys.RefCount(pa) == 1 // before looking at the contents
		if off := int64(idx * PageSize); off < size {
			copy(buf, o.phys.Page(pa)) // guests may be storing to it
			if sum := maphash.Bytes(pageSeed, buf); sum != o.clean[idx] {
				n, err := o.wfile.WriteAt(buf[:min(PageSize, size-off)], off)
				if err != nil {
					continue
				}
				if o.wrote != nil {
					o.wrote(n)
				}
				o.clean[idx] = sum
			}
		}
		if unused {
			o.phys.FreePage(pa)
			delete(o.pages, idx)
			delete(o.clean, idx)
		}
	}
}

// Update copies data written through write(2) into resident pages so that
// mappings observe it.
func (o *SharedObject) Update(p []byte, off int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for len(p) > 0 {
		idx := uint64(off) / PageSize
		in := int(uint64(off) % PageSize)
		n := min(len(p), PageSize-in)
		if pa, ok := o.pages[idx]; ok {
			page := o.phys.Page(pa)
			changed := maphash.Bytes(pageSeed, page) != o.clean[idx]
			copy(page[in:], p[:n])
			if !changed {
				o.clean[idx] = maphash.Bytes(pageSeed, page)
			}
		}
		p = p[n:]
		off += int64(n)
	}
}

// Truncate zeroes resident bytes beyond size, after the file was truncated.
func (o *SharedObject) Truncate(size int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for idx, pa := range o.pages {
		if off := int64(idx * PageSize); off+PageSize > size {
			page := o.phys.Page(pa)
			changed := maphash.Bytes(pageSeed, page) != o.clean[idx]
			clear(page[max(size-off, 0):])
			if !changed {
				o.clean[idx] = maphash.Bytes(pageSeed, page)
			}
		}
	}
}

// HasWriter reports whether mapped pages are written back to a file.
func (o *SharedObject) HasWriter() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.wfile != nil
}

// NewSharedObject returns an object held by the caller, who must Release it.
func NewSharedObject(phys Phys, file Backing) *SharedObject {
	return &SharedObject{users: 1, pages: map[uint64]uint64{}, clean: map[uint64]uint64{}, file: file, phys: phys}
}

// page returns a page with a reference for the caller's mapping, and whether
// it had to be read from the file.
func (o *SharedObject) page(idx uint64) (pa uint64, read bool, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if pa, ok := o.pages[idx]; ok {
		o.phys.Ref(pa)
		return pa, false, nil
	}
	if o.pages == nil {
		o.pages = map[uint64]uint64{} // mapped again after the last user left
	}
	if pa, ok := o.blockPage(idx); ok {
		o.phys.Ref(pa)
		return pa, o.file != nil && !inMemory(o.file), nil
	}
	if pa, err = o.phys.AllocPage(); err != nil {
		return 0, false, err
	}
	o.load(idx, pa)
	o.pages[idx] = pa
	o.phys.Ref(pa)
	return pa, o.file != nil && !inMemory(o.file), nil
}

// resident calls take for each page of [idx, idx+n) that the object has.
// If take wants the page (to map it), it gets a reference for it. Nothing
// is read or allocated.
func (o *SharedObject) resident(idx, n uint64, take func(idx uint64) bool, got func(idx, pa uint64)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := idx; i < idx+n; i++ {
		if pa, ok := o.pages[i]; ok && take(i) {
			o.phys.Ref(pa)
			got(i, pa)
		}
	}
}

func (o *SharedObject) load(idx, pa uint64) {
	if o.file != nil {
		o.file.ReadAt(o.phys.Page(pa), int64(idx*PageSize))
		o.clean[idx] = maphash.Bytes(pageSeed, o.phys.Page(pa))
	}
}

// blockAllocator is implemented by memory that is mapped in blocks
// (vm.PhysMem.AllocBlock).
type blockAllocator interface {
	AllocBlock() (uint64, error)
}

// blockPage gives the object the pages of idx's whole block at once, for
// memory mapped in blocks, if none of them is there yet: mapped at a block
// (mmap aligns to one), they can then be mapped as a whole. Called with
// o.mu held.
func (o *SharedObject) blockPage(idx uint64) (uint64, bool) {
	phys := o.phys
	if p, ok := phys.(*spacePhys); ok {
		phys = p.Phys
	}
	b, ok := phys.(blockAllocator)
	if !ok {
		return 0, false
	}
	first := idx &^ 3
	for k := uint64(0); k < 4; k++ {
		if _, ok := o.pages[first+k]; ok {
			return 0, false
		}
	}
	pa0, err := b.AllocBlock()
	if err != nil {
		return 0, false
	}
	for k := uint64(0); k < 4; k++ {
		o.load(first+k, pa0+k*PageSize)
		o.pages[first+k] = pa0 + k*PageSize
	}
	return pa0 + (idx-first)*PageSize, true
}

// ReadAt and WriteAt access the object's memory from the host, without
// regard to a backing file.
func (o *SharedObject) ReadAt(p []byte, off uint64) error { return o.access(p, off, false) }

func (o *SharedObject) WriteAt(p []byte, off uint64) error { return o.access(p, off, true) }

func (o *SharedObject) access(p []byte, off uint64, write bool) error {
	for len(p) > 0 {
		pa, _, err := o.page(off / PageSize)
		if err != nil {
			return err
		}
		h := o.phys.Page(pa)[off%PageSize:]
		var n int
		if write {
			n = copy(h, p)
		} else {
			n = copy(p, h)
		}
		o.phys.FreePage(pa) // page's reference
		p = p[n:]
		off += uint64(n)
	}
	return nil
}

// Release ends the creator's use of the object. Mappings keep it alive.
func (o *SharedObject) Release() { o.hold(-1) }

// hold changes the number of users by n.
func (o *SharedObject) hold(n int) {
	o.mu.Lock()
	if o.users += n; o.users > 0 {
		idle := o.idle
		if n >= 0 || o.users != 1 {
			idle = nil
		}
		o.mu.Unlock()
		if idle != nil {
			idle()
		}
		return
	}
	defer o.mu.Unlock()
	// What guests stored goes to the file before the pages go. The unmap
	// that let go last writes back too, but after the object let go.
	o.writeBack()
	for _, pa := range o.pages {
		o.phys.FreePage(pa)
	}
	o.pages = nil
	clear(o.clean)
}

type VMA struct {
	Start, End uint64
	Prot       int
	Flags      int
	Name       string
	File       Backing       // private file mapping source
	Off        uint64        // file offset of Start
	Shared     *SharedObject // MAP_SHARED backing
}

func (v *VMA) private() bool { return v.Shared == nil }

type AddressSpace struct {
	mu     sync.Mutex
	phys   Phys
	tables *pt.Tables
	vmas   []*VMA // sorted, non overlapping
	ASID   uint16

	layout        Layout
	align         uint64 // of the addresses mmap picks (aligner)
	brkStart, brk uint64

	rss, peakRSS int // present pages, and the most there have been
	usage        usageCache

	onRead func(n int, d time.Duration) // see SetReadHook

	// TLBGen is bumped whenever a mapping is removed or restricted; vCPUs
	// running this address space must invalidate their TLB when it changes.
	TLBGen  atomic.Uint64
	pending []uint64 // pages awaiting TLB shootdown
	tlbLog  tlbLog

	watcher atomic.Pointer[watcher] // see Watch

	forkedFrom *AddressSpace // the parent, until this is released (reclaimCOW)
	cowCopied  []uint64      // pages of the parent's that this copied: va, pa

	native atomic.Pointer[any] // see SetNative

	released atomic.Bool // see Released
}

// watcher hears of invalidations as they happen (Watch).
type watcher struct {
	invalidate func(start, end uint64)
	released   func()
}

// Watch makes invalidate run for every change that removes or restricts
// mappings, after the page tables changed and before the pages can be
// reused, and released run when the address space is released. A vCPU
// backend whose TLB could be stale while it believes it is not running
// (vm without a hypervisor, where the guest shares a process with the code
// that reports it stopped) removes mappings there instead of at the next
// Run. The functions must not call into the address space. Only the first
// watcher is kept; Watch reports whether fn is it.
func (as *AddressSpace) Watch(invalidate func(start, end uint64), released func()) bool {
	return as.watcher.CompareAndSwap(nil, &watcher{invalidate, released})
}

// Released reports whether Release was called: nothing runs the address
// space any more.
func (as *AddressSpace) Released() bool { return as.released.Load() }

// SetNative attaches what a backend needs to run the program's code
// natively (vm's translation of a program at low addresses), for the
// address space and its forks.
func (as *AddressSpace) SetNative(x any) { as.native.Store(&x) }

// Native returns what SetNative attached.
func (as *AddressSpace) Native() any {
	if x := as.native.Load(); x != nil {
		return *x
	}
	return nil
}

// tlbLog remembers what the last invalidations were for, so that a vCPU
// whose flushes are costly (vm without a hypervisor) can flush less.
type tlbLog struct {
	mu   sync.Mutex
	ring [64]struct{ start, end uint64 }
	n    uint64 // invalidations recorded
}

// invalidate bumps TLBGen for a change to the mappings of [start, end).
func (as *AddressSpace) invalidate(start, end uint64) {
	as.logInvalidation(start, end)
	if w := as.watcher.Load(); w != nil {
		w.invalidate(start, end)
	}
}

// logInvalidation bumps TLBGen for [start, end): the vCPUs flush before
// they run this address space again. Alone (without invalidate's watcher),
// it is for changes that only widen rights, which need no shootdown.
func (as *AddressSpace) logInvalidation(start, end uint64) {
	l := &as.tlbLog
	l.mu.Lock()
	r := &l.ring[l.n%uint64(len(l.ring))]
	r.start, r.end = start, end
	as.TLBGen.Add(1)
	l.n++
	l.mu.Unlock()
}

// Invalidated calls fn for the ranges whose mappings changed after TLB
// generation since. It reports false if they are not all known any more;
// then everything must be flushed.
func (as *AddressSpace) Invalidated(since uint64, fn func(start, end uint64)) bool {
	l := &as.tlbLog
	l.mu.Lock()
	defer l.mu.Unlock()
	count := as.TLBGen.Load() - since
	if count > l.n || count > uint64(len(l.ring)) {
		return false // or TLBGen was set (checkpoint), or since is ahead
	}
	for i := l.n - count; i < l.n; i++ {
		r := &l.ring[i%uint64(len(l.ring))]
		fn(r.start, r.end)
	}
	return true
}

func New(phys Phys, asid uint16) (*AddressSpace, error) {
	if p, ok := phys.(*spacePhys); ok { // of the parent
		phys = p.Phys
	}
	if s, ok := phys.(spacer); ok {
		alloc, end := s.NewSpace()
		sp := &spacePhys{Phys: phys, alloc: alloc, end: end}
		if b, ok := phys.(blockSpacer); ok {
			if allocAt, bend, ok := b.NewBlockSpace(); ok {
				// Pages for user memory come in blocks; the rest (page
				// tables) one at a time as before.
				sp.allocAt = allocAt
				sp.end = func() { bend(); end() }
			}
		}
		phys = sp
	}
	t, err := pt.New(phys, false)
	if err != nil {
		return nil, err
	}
	return &AddressSpace{phys: phys, tables: t, ASID: asid, layout: fixedLayout(phys), align: mmapAlign(phys)}, nil
}

// TTBR0 returns the TTBR0_EL1 value for this address space.
func (as *AddressSpace) TTBR0() uint64 {
	return pt.RootValue(as.tables.Root, as.ASID)
}

func pageDown(v uint64) uint64 { return v &^ pageMask }
func pageUp(v uint64) uint64   { return (v + pageMask) &^ pageMask }

func toArmProt(prot int) pt.Prot {
	var p pt.Prot
	if prot&PROT_READ != 0 {
		p |= pt.ProtRead
	}
	if prot&PROT_WRITE != 0 {
		p |= pt.ProtWrite | pt.ProtRead
	}
	if prot&PROT_EXEC != 0 {
		p |= pt.ProtExec | pt.ProtRead
	}
	return p
}

func (as *AddressSpace) find(va uint64) *VMA {
	i := sort.Search(len(as.vmas), func(i int) bool { return as.vmas[i].End > va })
	if i < len(as.vmas) && as.vmas[i].Start <= va {
		return as.vmas[i]
	}
	return nil
}

// FindVMA returns a copy of the VMA containing va.
func (as *AddressSpace) FindVMA(va uint64) (VMA, bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	v := as.find(va)
	if v == nil {
		return VMA{}, false
	}
	return *v, true
}

// VMAs returns a snapshot (for /proc/self/maps).
func (as *AddressSpace) VMAs() []VMA {
	as.mu.Lock()
	defer as.mu.Unlock()
	out := make([]VMA, len(as.vmas))
	for i, v := range as.vmas {
		out[i] = *v
	}
	return out
}

func (as *AddressSpace) insert(v *VMA) {
	i := sort.Search(len(as.vmas), func(i int) bool { return as.vmas[i].Start >= v.Start })
	as.vmas = append(as.vmas, nil)
	copy(as.vmas[i+1:], as.vmas[i:])
	as.vmas[i] = v
}

func (as *AddressSpace) free(start, end uint64) bool {
	for _, v := range as.vmas {
		if v.Start < end && v.End > start {
			return false
		}
	}
	return true
}

// hintMin is the lowest address a hint of mmap may give (vm.PhysMem.HintMin).
func (as *AddressSpace) hintMin() uint64 {
	if h, ok := as.basePhys().(interface{ HintMin() uint64 }); ok {
		return max(h.HintMin(), as.layout.HintMin)
	}
	return as.layout.HintMin
}

// mmapAlign is the alignment of the addresses mmap picks on phys (aligner).
func mmapAlign(phys Phys) uint64 {
	if a, ok := phys.(aligner); ok && a.MmapAlign() > PageSize {
		return a.MmapAlign()
	}
	return PageSize
}

// findGap searches top-down for a free range of length below top. For
// memory mapped in blocks (align), a range never shares a block with
// another mapping: a block of mixed pages is slow.
func (as *AddressSpace) findGap(length, top uint64) (uint64, bool) {
	return as.findGapIn(length, MmapMin, top)
}

// Where x86-64 Linux puts mappings of MAP_32BIT: the second GiB.
const (
	map32Floor = 0x4000_0000
	map32Top   = 0x8000_0000
)

// findGapIn is findGap above floor.
func (as *AddressSpace) findGapIn(length, floor, top uint64) (uint64, bool) {
	a := as.align
	length = (length + a - 1) &^ (a - 1)
	end := top
	for i := len(as.vmas) - 1; i >= -1; i-- {
		lo := floor
		if i >= 0 {
			v := as.vmas[i]
			if v.Start >= end {
				continue
			}
			lo = max(v.End, floor)
		}
		lo = (lo + a - 1) &^ (a - 1)
		if e := end &^ (a - 1); lo < e && e-lo >= length {
			return e - length, true
		}
		if i >= 0 && as.vmas[i].Start < end {
			end = as.vmas[i].Start
		}
	}
	return 0, false
}

// unmapLocked removes [start,end) splitting VMAs and releasing pages.
// dirtyObjs lists file-backed shared objects mapped in [start,end).
func dirtyObjs(as *AddressSpace, start, end uint64) []*SharedObject {
	seen := map[*SharedObject]bool{}
	var out []*SharedObject
	for _, v := range as.vmas {
		if v.Shared != nil && v.Start < end && v.End > start && !seen[v.Shared] && v.Shared.HasWriter() {
			seen[v.Shared] = true
			out = append(out, v.Shared)
		}
	}
	return out
}

// Sync writes back shared file mappings in a range (msync), and on to the
// disk if flush is set.
func (as *AddressSpace) Sync(start, length uint64, flush bool) error {
	as.mu.Lock()
	objs := dirtyObjs(as, start, start+length)
	as.mu.Unlock()
	var first error
	for _, o := range objs {
		o.WriteBack()
		if flush {
			if err := o.flush(); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

func (as *AddressSpace) unmapLocked(start, end uint64) {
	objs := dirtyObjs(as, start, end)
	defer func() {
		for _, o := range objs {
			o.WriteBack()
		}
	}()
	var out []*VMA
	for _, v := range as.vmas {
		if v.End <= start || v.Start >= end {
			out = append(out, v)
			continue
		}
		before := len(out)
		if v.Start < start {
			l := *v
			l.End = start
			out = append(out, &l)
		}
		if v.End > end {
			r := *v
			if r.File != nil {
				r.Off += end - r.Start
			} else if r.Shared != nil {
				r.Off += end - r.Start
			}
			r.Start = end
			out = append(out, &r)
		}
		if v.Shared != nil {
			// Pages still in the page tables have their own references.
			v.Shared.hold(len(out) - before - 1)
		}
	}
	as.vmas = out
	as.dropPages(start, end)
}

// dropPages takes the pages in a range out of the page tables. The caller
// holds as.mu.
func (as *AddressSpace) dropPages(start, end uint64) {
	removed := false
	as.tables.Update(start, end, func(va, d uint64) uint64 {
		as.rss--
		as.deferFree(pt.OA(d))
		removed = true
		return 0
	})
	if removed {
		as.invalidate(start, end)
	}
}

// MapAnon implements loader.AddressSpace.
func (as *AddressSpace) MapAnon(addr, length uint64, prot int, fixed bool, name string) (uint64, error) {
	flags := MAP_PRIVATE | MAP_ANONYMOUS
	if fixed {
		flags |= MAP_FIXED
	}
	return as.Mmap(addr, length, prot, flags, nil, 0, nil, name)
}

// MapFile implements loader.AddressSpace: a fixed private file mapping.
func (as *AddressSpace) MapFile(addr, length uint64, prot int, file io.ReaderAt, off uint64, name string) error {
	_, err := as.Mmap(addr, length, prot, MAP_PRIVATE|MAP_FIXED, file, off, nil, name)
	return err
}

// Mmap creates a mapping. file is used for private file mappings, shared for
// MAP_SHARED ones (anonymous or file).
func (as *AddressSpace) Mmap(addr, length uint64, prot, flags int, file Backing, off uint64, shared *SharedObject, name string) (uint64, error) {
	if length == 0 || off&pageMask != 0 {
		return 0, ErrInval
	}
	length = pageUp(length)
	as.mu.Lock()
	defer as.mu.Unlock()
	if flags&(MAP_FIXED|MAP_FIXED_NOREPLACE) != 0 {
		if addr&pageMask != 0 || addr+length > UserTop || addr+length < addr {
			return 0, ErrInval
		}
		if flags&MAP_FIXED_NOREPLACE != 0 && !as.free(addr, addr+length) {
			return 0, ErrExist
		}
		as.unmapLocked(addr, addr+length)
	} else {
		addr = pageDown(addr)
		floor, top := uint64(MmapMin), as.layout.MmapTop
		if flags&MAP_32BIT != 0 {
			// Below 2 GiB, as ART's low_4gb wants it on x86-64: it
			// keeps such addresses in 32 bits.
			floor, top = map32Floor, map32Top
		}
		if addr == 0 || addr < MmapMin || addr < as.hintMin() || addr+length > top || !as.free(addr, addr+length) {
			var ok bool
			addr, ok = as.findGapIn(length, floor, top)
			if !ok {
				return 0, ErrNoMem
			}
		}
	}
	if as.align > PageSize {
		// Memory mapped in blocks: a backend may have mapped a block that
		// this mapping shares with others, with their rights.
		as.invalidate(addr&^(as.align-1), (addr+length+as.align-1)&^(as.align-1))
	}
	v := &VMA{Start: addr, End: addr + length, Prot: prot, Flags: flags, Name: name, Off: off, Shared: shared}
	if shared == nil {
		v.File = file
	} else {
		shared.hold(1)
	}
	as.insert(v)
	if flags&MAP_POPULATE != 0 {
		for va := v.Start; va < v.End; va += PageSize {
			as.faultLocked(va, false)
		}
	}
	return addr, nil
}

func (as *AddressSpace) Munmap(addr, length uint64) error {
	if addr&pageMask != 0 || length == 0 {
		return ErrInval
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	as.unmapLocked(addr, addr+pageUp(length))
	return nil
}

func (as *AddressSpace) Mprotect(addr, length uint64, prot int) error {
	if addr&pageMask != 0 {
		return ErrInval
	}
	end := addr + pageUp(length)
	as.mu.Lock()
	defer as.mu.Unlock()
	// Verify the whole range is mapped.
	const access = PROT_READ | PROT_WRITE | PROT_EXEC
	opened := false // some of it could not be accessed, and now can
	for va := addr; va < end; {
		v := as.find(va)
		if v == nil {
			return ErrNoMem
		}
		if prot&PROT_WRITE != 0 && v.Flags&MapNoMayWrite != 0 {
			return ErrAcces
		}
		opened = opened || v.Prot&access == 0 && prot&access != 0
		va = v.End
	}
	var out []*VMA
	for _, v := range as.vmas {
		if v.End <= addr || v.Start >= end {
			out = append(out, v)
			continue
		}
		before := len(out)
		if v.Start < addr {
			l := *v
			l.End = addr
			out = append(out, &l)
		}
		m := *v
		m.Off += max(addr, v.Start) - v.Start
		m.Start = max(addr, v.Start)
		m.End = min(end, v.End)
		m.Prot = prot
		out = append(out, &m)
		if v.End > end {
			r := *v
			r.Off += end - v.Start
			r.Start = end
			out = append(out, &r)
		}
		if v.Shared != nil {
			v.Shared.hold(len(out) - before - 1)
		}
	}
	as.vmas = out
	ap := toArmProt(prot)
	restricted := false
	var v *VMA
	as.tables.Update(addr, end, func(va, d uint64) uint64 {
		if v == nil || va < v.Start || va >= v.End {
			v = as.find(va)
		}
		p := ap
		if v.private() && as.phys.RefCount(pt.OA(d)) > 1 {
			p &^= pt.ProtWrite // keep COW
		}
		sw := d & (pt.SwCOW | pt.SwShared | pt.MemMask)
		nd := pt.PTE(pt.OA(d), p) | sw
		restricted = restricted || pt.Restricts(d, nd)
		return nd
	})
	if opened && as.align > PageSize {
		// Memory mapped in blocks: a backend may have mapped a block with
		// pages that could not be accessed, as unused ones (see Covered).
		// What the program stored there now would be lost when the page is
		// filled in (glibc's malloc grows its arenas like this).
		as.invalidate(addr&^(as.align-1), (end+as.align-1)&^(as.align-1))
	} else if restricted {
		as.invalidate(addr, end)
	}
	return nil
}

// SetBrk sets the initial break (loader): start plus the layout's offset.
func (as *AddressSpace) SetBrk(start uint64) {
	as.mu.Lock()
	as.layout.Window = 0
	if w, ok := as.basePhys().(windower); ok {
		if addr, size := w.WindowAfter(start); size != 0 {
			as.layout.Window, start = addr, addr+size
		}
	}
	as.brkStart = pageUp(start) + as.layout.BrkOffset
	if as.align > PageSize {
		// Memory mapped in blocks: the heap's first page ends a block, so
		// that a guard page there (musl's malloc puts one) has a block of
		// its own and the heap starts at the next.
		as.brkStart = (as.brkStart+PageSize+as.align-1)&^(as.align-1) - PageSize
	}
	as.brk = as.brkStart
	as.mu.Unlock()
}

// SetHeap moves the heap of a new program (after SetBrk) to brk, plus the
// layout's offset, and keeps hints of mmap at hintMin or above: for a
// backend whose code cannot reach memory near the executable (vm's stub,
// for a program at low addresses).
func (as *AddressSpace) SetHeap(brk, hintMin uint64) {
	as.SetBrk(brk)
	as.mu.Lock()
	as.layout.HintMin = hintMin
	as.mu.Unlock()
}

// Brk implements brk(2).
func (as *AddressSpace) Brk(newBrk uint64) uint64 {
	as.mu.Lock()
	defer as.mu.Unlock()
	if newBrk < as.brkStart {
		return as.brk
	}
	oldEnd, newEnd := pageUp(as.brk), pageUp(newBrk)
	switch {
	case newEnd > oldEnd:
		if !as.free(oldEnd, newEnd) {
			return as.brk
		}
		if as.align > PageSize {
			// A backend may have mapped the block as it was (see Mmap).
			as.invalidate(oldEnd&^(as.align-1), (newEnd+as.align-1)&^(as.align-1))
		}
		if v := as.find(oldEnd - 1); v != nil && v.Name == "[heap]" && v.End == oldEnd {
			v.End = newEnd
		} else {
			as.insert(&VMA{Start: oldEnd, End: newEnd, Prot: PROT_READ | PROT_WRITE, Flags: MAP_PRIVATE | MAP_ANONYMOUS, Name: "[heap]"})
		}
	case newEnd < oldEnd:
		as.unmapLocked(newEnd, oldEnd)
	}
	as.brk = newBrk
	return as.brk
}

// SetupStack maps the main thread stack and returns the initial stack pointer.
func (as *AddressSpace) SetupStack() (uint64, error) {
	_, err := as.Mmap(as.layout.StackTop-StackSize, StackSize, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS|MAP_FIXED|MAP_GROWSDOWN, nil, 0, nil, "[stack]")
	return as.layout.StackTop - as.layout.StackOffset, err
}

// FaultResult tells the vCPU loop what happened.
type FaultResult int

const (
	FaultHandled FaultResult = iota
	FaultSegv                // no mapping (SEGV_MAPERR)
	FaultAccess              // permission (SEGV_ACCERR)
	FaultOOM
)

// HandleFault resolves an EL0 abort at va.
func (as *AddressSpace) HandleFault(va uint64, write, exec bool) FaultResult {
	va = Untag(va)
	as.mu.Lock()
	defer as.mu.Unlock()
	v := as.find(va)
	if v == nil {
		return FaultSegv
	}
	if write && v.Prot&PROT_WRITE == 0 || exec && v.Prot&PROT_EXEC == 0 ||
		!write && !exec && v.Prot&(PROT_READ|PROT_WRITE|PROT_EXEC) == 0 {
		return FaultAccess
	}
	r := as.faultLocked(va, write)
	if r == FaultHandled {
		as.faultNear(va, write)
	}
	return r
}

// Covered reports whether a mapping covers va, and whether it may be
// accessed at all: a backend that maps the pages of a block together may
// map those of its pages that no accessible mapping covers as they are
// (vm.PhysMem.Reserved), but must have the others faulted in.
func (as *AddressSpace) Covered(va uint64) (covered, accessible bool) {
	as.mu.Lock()
	defer as.mu.Unlock()
	v := as.find(va)
	return v != nil, v != nil && v.Prot&(PROT_READ|PROT_WRITE|PROT_EXEC) != 0
}

// faultAround fills in the other pages of va's block for memory mapped in
// blocks (blockSpacer), as far as mappings cover them, so that the block
// can be mapped as a whole: pages are otherwise filled in one fault at a
// time. A backend may map the block's pages that no mapping covers as
// they are (vm.PhysMem.Reserved), but not ones that a mapping does.
func (as *AddressSpace) faultAround(va uint64) {
	sp, ok := as.phys.(*spacePhys)
	if !ok || sp.allocAt == nil {
		return
	}
	const bsize = 4 * PageSize
	blk := va &^ (bsize - 1)
	for q := blk; q < blk+bsize; q += PageSize {
		if q == pageDown(va) || pt.Present(as.tables.Lookup(q)) {
			continue
		}
		if v := as.find(q); v != nil && v.Prot&(PROT_READ|PROT_WRITE|PROT_EXEC) != 0 {
			as.faultPage(q, false)
		}
	}
	// The pages of a file around it too, as Linux does (fault_around_bytes):
	// a fault costs the stub backend much more than a page in from the
	// cache, and the blocks there can then be mapped at once.
	const around = 16 * PageSize
	v := as.find(va)
	if v == nil || v.File == nil || v.Shared != nil || v.Prot&(PROT_READ|PROT_EXEC) == 0 {
		return
	}
	lo, hi := max(va&^(around-1), v.Start), min(va&^(around-1)+around, v.End)
	for q := lo; q < hi; q += PageSize {
		if (q < blk || q >= blk+bsize) && !pt.Present(as.tables.Lookup(q)) {
			as.faultPage(q, false)
		}
	}
}

// Fault-around: every fault costs an exit from the guest (several
// microseconds where leaving a VM flushes branch predictors), so a fault
// also fills in pages that are likely to be touched next, where that costs
// little memory.
const (
	// fileAround is the aligned window of read-only file pages of the
	// image that a fault on one of them maps (as Linux's
	// fault_around_bytes). They are in the shared page cache: no memory
	// of the container's own.
	fileAround = 64 * PageSize
	// anonAhead is how many pages after a written anonymous page are
	// allocated with it when the page before it is there too, so that
	// the memory is filled from one end (a heap, .bss, a stack growing
	// down from the other end).
	anonAhead = 7
	// sharedAround is the aligned window of a shared mapping (MAP_SHARED,
	// System V and POSIX shared memory) whose pages, those the object has
	// already, a fault maps.
	sharedAround = 16 * PageSize
)

// faultNear fills in pages around va after the guest's fault, for memory
// that is not mapped in blocks (faultAround). Bacon's own accesses
// (CopyIn...) cost no exit and fill in nothing more.
func (as *AddressSpace) faultNear(va uint64, write bool) {
	if as.inBlocks() {
		return
	}
	page := pageDown(va)
	v := as.find(page)
	if v == nil {
		return
	}
	if o := v.Shared; o != nil {
		if o.near > 1 {
			size := o.near * PageSize
			lo := max(page/size*size, v.Start)
			for q := lo; q < min(page/size*size+size, v.End); q += PageSize {
				if !pt.Present(as.tables.Lookup(q)) && as.faultPage(q, false) != FaultHandled {
					return
				}
			}
			return
		}
		// The pages around that the object has already, as Linux maps
		// those of the page cache (filemap_map_pages): processes that
		// share memory (PostgreSQL's shared buffers, which its backends
		// touch after another one did) would otherwise fault on each.
		// Nothing is allocated or read for it.
		lo := max(page&^(sharedAround-1), v.Start)
		hi := min(page&^(sharedAround-1)+sharedAround, v.End)
		prot, sw := toArmProt(v.Prot), pt.SwShared|o.mem
		first := (v.Off + lo - v.Start) / PageSize
		at := func(idx uint64) uint64 { return lo + (idx-first)*PageSize }
		o.resident(first, (hi-lo)/PageSize, func(idx uint64) bool {
			q := at(idx)
			return q != page && !pt.Present(as.tables.Lookup(q))
		}, func(idx, pa uint64) {
			as.tables.Map(at(idx), pa, prot, sw)
			as.addRSS(1)
		})
		return
	}
	d := as.tables.Lookup(page)
	switch {
	case v.File != nil && !pt.Writable(d) && d&pt.SwShared == 0:
		if _, ok := v.File.(PageKeyed); !ok {
			return
		}
		prot := toArmProt(v.Prot) &^ pt.ProtWrite
		lo := max(page&^(fileAround-1), v.Start)
		hi := min(page&^(fileAround-1)+fileAround, v.End)
		for q := lo; q < hi; q += PageSize {
			if q == page || pt.Present(as.tables.Lookup(q)) {
				continue
			}
			pa, ok := as.sharedFilePage(v, q, false)
			if !ok {
				return
			}
			as.tables.Map(q, pa, prot, 0)
			as.addRSS(1)
		}
	case v.File == nil && write && v.Prot&PROT_WRITE != 0 && pt.Writable(d):
		step := uint64(PageSize)
		switch {
		case page == v.Start || pt.Present(as.tables.Lookup(page-PageSize)):
		case page+PageSize == v.End || pt.Present(as.tables.Lookup(page+PageSize)):
			step = -step // growing down
		default:
			return
		}
		prot := toArmProt(v.Prot)
		q := page
		for range anonAhead {
			q += step
			if q < v.Start || q >= v.End || pt.Present(as.tables.Lookup(q)) {
				return
			}
			pa, err := as.allocAt(q)
			if err != nil {
				return
			}
			as.tables.Map(q, pa, prot, 0)
			as.addRSS(1)
		}
	}
}

// reclaimCOW makes writable again the pages that a fork made read-only and
// that are the parent's alone now that the child is gone (cow: virtual and
// physical addresses of those that it shared or copied): a shell that forks a command would
// otherwise fault on each page that it writes afterwards. It only widens
// rights: the vCPUs flush when they enter next, with no shootdown.
func (as *AddressSpace) reclaimCOW(cow []uint64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.released.Load() || as.inBlocks() {
		return
	}
	lo, hi := uint64(UserTop), uint64(0)
	for i := 0; i+1 < len(cow); i += 2 {
		va, pa := cow[i], cow[i+1]
		d := as.tables.Lookup(va)
		if !pt.Present(d) || pt.OA(d) != pa || pt.Writable(d) || d&pt.SwCOW == 0 || as.phys.RefCount(pa) != 1 {
			continue
		}
		v := as.find(va)
		if v == nil || v.Prot&PROT_WRITE == 0 || !v.private() {
			continue
		}
		as.tables.Set(va, pt.PTE(pa, toArmProt(v.Prot)))
		lo, hi = min(lo, va), max(hi, va+PageSize)
	}
	if lo < hi {
		as.logInvalidation(lo, hi)
	}
}

// PrefaultMax is the largest new anonymous mapping that Prefault fills in.
const PrefaultMax = 16 * PageSize

// Prefault fills in the writable private anonymous pages of [addr,
// addr+length), a new mapping (or break) of the guest's that is no larger
// than PrefaultMax: the guest is about to use it (musl's malloc maps a page
// at a time), and the mapping's system call has left the guest already,
// where each fault would leave it once more.
func (as *AddressSpace) Prefault(addr, length uint64) {
	if length == 0 || pageUp(length) > PrefaultMax || as.inBlocks() {
		return
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	for va := pageDown(addr); va < addr+length; va += PageSize {
		v := as.find(va)
		if v == nil || v.File != nil || v.Shared != nil || v.Prot&PROT_WRITE == 0 || pt.Present(as.tables.Lookup(va)) {
			continue
		}
		pa, err := as.allocAt(va)
		if err != nil {
			return
		}
		as.tables.Map(va, pa, toArmProt(v.Prot), 0)
		as.addRSS(1)
	}
}

// unshareAround makes writable the pages around page (written, ours alone
// now) that are ours alone too but still read-only from a fork: the other
// side of a fork that has exited or exec'd leaves a run of them, each of
// which would fault. It costs no memory, and widening needs no flush.
func (as *AddressSpace) unshareAround(v *VMA, page uint64, prot pt.Prot) {
	if as.inBlocks() {
		return
	}
	lo := max(page&^(fileAround-1), v.Start)
	hi := min(page&^(fileAround-1)+fileAround, v.End)
	as.tables.Range(lo, hi, func(q, d uint64) {
		if q == page || !pt.Readable(d) || pt.Writable(d) || d&pt.SwShared != 0 || as.phys.RefCount(pt.OA(d)) != 1 {
			return
		}
		as.tables.Set(q, pt.PTE(pt.OA(d), prot))
	})
}

func (as *AddressSpace) readPage(f Backing, b []byte, off int64) {
	start := time.Now()
	f.ReadAt(b, off)
	if !inMemory(f) {
		as.fileRead(PageSize, start)
	}
}

func (as *AddressSpace) fileRead(n int, start time.Time) {
	if as.onRead != nil {
		as.onRead(n, time.Since(start))
	}
}

// SetReadHook makes the address space report how many bytes it reads from
// files for page faults, and how long that takes. f must not use the address
// space.
func (as *AddressSpace) SetReadHook(f func(n int, d time.Duration)) {
	as.mu.Lock()
	as.onRead = f
	as.mu.Unlock()
}

func (as *AddressSpace) faultLocked(va uint64, write bool) FaultResult {
	r := as.faultPage(va, write)
	if r == FaultHandled {
		as.faultAround(va)
		if as.inBlocks() {
			// A new private writable page (.data, .bss) whose block has
			// pages of a file still shared read-only: those are copied
			// too, or the block stays in pieces.
			if d := as.tables.Lookup(pageDown(va)); pt.Writable(d) && d&pt.SwShared == 0 && as.blockOf(va) == 0 {
				as.copyBlockMates(pageDown(va))
			}
		}
	}
	return r
}

// faultPage resolves a fault at va, for that page alone.
func (as *AddressSpace) faultPage(va uint64, write bool) FaultResult {
	page := pageDown(va)
	v := as.find(page)
	if v == nil {
		return FaultSegv
	}
	d := as.tables.Lookup(page)
	prot := toArmProt(v.Prot)
	if !pt.Present(d) {
		var pa uint64
		var err error
		var sw uint64
		if v.Shared != nil {
			var read bool
			start := time.Now()
			pa, read, err = v.Shared.page((v.Off + page - v.Start) / PageSize)
			if err != nil {
				return FaultOOM
			}
			if read {
				as.fileRead(PageSize, start)
			}
			sw = pt.SwShared | v.Shared.mem
		} else if spa, ok := as.sharedFilePage(v, page, write); ok {
			// Image file page: one copy for all containers, read-only.
			pa = spa
			prot &^= pt.ProtWrite
		} else if id, ok := shareableID(v); ok && !(write && v.Prot&PROT_WRITE != 0) {
			// Reading a private file page: share one copy across all mappings
			// in this container. It is mapped read-only, so a store copies it
			// out through the normal refcount path.
			fileOff := int64(v.Off + page - v.Start)
			if g, ok := as.basePhys().(imageGetAter); ok {
				pa, err = g.ImageGetAt(id, uint64(fileOff), func(off uint64, b []byte) {
					as.readPage(v.File, b, int64(off))
				})
			} else {
				pa, err = as.phys.ImageGet(id, uint64(fileOff), func(b []byte) {
					as.readPage(v.File, b, fileOff)
				})
			}
			if err != nil {
				return FaultOOM
			}
			prot &^= pt.ProtWrite
		} else {
			pa, err = as.allocAt(page)
			if err != nil {
				return FaultOOM
			}
			if v.File != nil {
				as.readPage(v.File, as.phys.Page(pa), int64(v.Off+page-v.Start))
			}
		}
		as.tables.Map(page, pa, prot, sw)
		as.addRSS(1)
		return FaultHandled
	}
	if write && !pt.Writable(d) && v.Prot&PROT_WRITE != 0 {
		old := pt.OA(d)
		// For memory mapped in blocks, a page that is ours alone is copied
		// too, with its block's other read-only pages (copyBlockMates),
		// so that the block ends up in one block of RAM.
		if d&pt.SwShared == 0 && (as.phys.RefCount(old) > 1 || as.inBlocks()) {
			pa, err := as.allocAt(page)
			if err != nil {
				return FaultOOM
			}
			if !as.isZeroPage(old) { // a new page is zero already
				copy(as.phys.Page(pa), as.phys.Page(old))
			}
			if d&pt.SwCOW != 0 && as.forkedFrom != nil {
				as.cowCopied = append(as.cowCopied, page, old)
			}
			as.deferFree(old)
			as.tables.Map(page, pa, prot, 0)
			as.copyBlockMates(page)
			as.invalidate(page, page+PageSize)
		} else {
			// Ours alone: it only becomes writable, which needs no
			// flush (a stale entry faults, and the fault finds this).
			as.tables.Set(page, pt.PTE(old, prot)|d&(pt.SwShared|pt.MemMask))
			if d&pt.SwShared == 0 {
				as.unshareAround(v, page, prot)
			}
		}
		return FaultHandled
	}
	// Spurious: a stale TLB entry. Where the fault itself removed it,
	// going on is enough; elsewhere the TLB must be flushed.
	if !pt.StaleFaultFlushes {
		as.invalidate(page, page+PageSize)
	}
	return FaultHandled
}

// inBlocks reports whether the memory is mapped in blocks (blockSpacer).
func (as *AddressSpace) inBlocks() bool {
	sp, ok := as.phys.(*spacePhys)
	return ok && sp.allocAt != nil
}

// copyBlockMates follows a copy on write of page, or a new private
// writable page, for memory mapped in blocks (blockSpacer): the other
// pages of its block that are read-only and private (copies still to be
// made, or code and RELRO next to .data) are copied too, into the same
// block of RAM, so that the block can be mapped as a whole. Writable
// pages are left alone: another thread may be writing them.
func (as *AddressSpace) copyBlockMates(page uint64) {
	if !as.inBlocks() {
		return
	}
	const bsize = 4 * PageSize
	blk := page &^ (bsize - 1)
	for q := blk; q < blk+bsize; q += PageSize {
		if q == page {
			continue
		}
		v := as.find(q)
		if v == nil || v.Shared != nil {
			continue
		}
		d := as.tables.Lookup(q)
		if !pt.Present(d) || !pt.Valid(d) || pt.Writable(d) || d&pt.SwShared != 0 {
			continue
		}
		pa, err := as.allocAt(q)
		if err != nil {
			return
		}
		old := pt.OA(d)
		copy(as.phys.Page(pa), as.phys.Page(old))
		as.deferFree(old)
		as.tables.Map(q, pa, toArmProt(v.Prot), 0)
	}
	as.invalidate(blk, blk+bsize)
}

// resolve returns the host bytes backing [va, va+n) within one page,
// faulting pages in. If check is set, EL0 permissions are enforced.
func (as *AddressSpace) resolve(va uint64, write, check bool) ([]byte, error) {
	va = Untag(va)
	page := pageDown(va)
	for tries := 0; tries < 3; tries++ {
		d := as.tables.Lookup(page)
		if pt.Present(d) && pt.Valid(d) && (!write || pt.Writable(d)) {
			return as.phys.Page(pt.OA(d))[va-page:], nil
		}
		v := as.find(page)
		if v == nil {
			return nil, ErrFault
		}
		if check && (write && v.Prot&PROT_WRITE == 0 || !write && v.Prot&(PROT_READ|PROT_WRITE|PROT_EXEC) == 0) {
			return nil, ErrFault
		}
		if !check && write && v.Prot&PROT_WRITE == 0 {
			// Poke into a read-only page (loader): break COW, write in place.
			if r := as.faultLocked(page, false); r != FaultHandled {
				return nil, ErrFault
			}
			d = as.tables.Lookup(page)
			old := pt.OA(d)
			if as.phys.RefCount(old) > 1 {
				pa, err := as.allocAt(page)
				if err != nil {
					return nil, ErrNoMem
				}
				copy(as.phys.Page(pa), as.phys.Page(old))
				as.deferFree(old)
				as.tables.Set(page, pt.PTE(pa, toArmProt(v.Prot)))
				as.invalidate(page, page+PageSize)
				return as.phys.Page(pa)[va-page:], nil
			}
			return as.phys.Page(old)[va-page:], nil
		}
		if r := as.faultLocked(page, write); r != FaultHandled {
			return nil, ErrFault
		}
	}
	return nil, ErrFault
}

func (as *AddressSpace) copy(va uint64, b []byte, write, check bool) error {
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.released.Load() {
		// Its tables are gone (another process's memory, process_vm_readv,
		// whose owner just ended).
		return ErrFault
	}
	va = Untag(va)
	for len(b) > 0 {
		if va >= UserTop {
			return ErrFault
		}
		h, err := as.resolve(va, write, check)
		if err != nil {
			return err
		}
		var n int
		if write {
			n = copy(h, b)
		} else {
			n = copy(b, h)
		}
		b = b[n:]
		va += uint64(n)
	}
	return nil
}

// Poke writes ignoring protections (loader, signal frames).
func (as *AddressSpace) Poke(va uint64, b []byte) error { return as.copy(va, b, true, false) }

// Peek reads whatever is mapped, also what the program itself may not read
// (for debuggers).
func (as *AddressSpace) Peek(va uint64, b []byte) error { return as.copy(va, b, false, false) }

// Patch is Poke for programs that run already (debuggers setting
// breakpoints): the vCPUs forget the old instructions. A file that is mapped
// read-only and shared stays as it is.
func (as *AddressSpace) Patch(va uint64, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	end := va + uint64(len(b))
	for p := pageDown(va); p < end; p += PageSize {
		v, ok := as.FindVMA(p)
		if !ok || v.Shared != nil && v.Prot&PROT_WRITE == 0 {
			return ErrFault
		}
	}
	if err := as.Poke(va, b); err != nil {
		return err
	}
	as.mu.Lock()
	as.invalidate(pageDown(va), pageUp(end))
	as.mu.Unlock()
	return nil
}

// CopyIn reads user memory (EFAULT on bad access).
func (as *AddressSpace) CopyIn(va uint64, b []byte) error { return as.copy(va, b, false, true) }

// CopyOut writes user memory (EFAULT on bad access).
func (as *AddressSpace) CopyOut(va uint64, b []byte) error { return as.copy(va, b, true, true) }

// CopyInString reads a NUL terminated string of at most max bytes, the NUL
// included: as Linux's PATH_MAX, a longer one is ENAMETOOLONG.
func (as *AddressSpace) CopyInString(va uint64, max int) (string, error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	var out []byte
	for len(out) < max {
		h, err := as.resolve(va, false, true)
		if err != nil {
			return "", err
		}
		// A page may hold more than is left: the NUL must come within max.
		h = h[:min(len(h), max-len(out))]
		for i, c := range h {
			if c == 0 {
				return string(append(out, h[:i]...)), nil
			}
		}
		out = append(out, h...)
		va += uint64(len(h))
	}
	return "", fmt.Errorf("ENAMETOOLONG")
}

// Fork returns a copy-on-write duplicate.
func (as *AddressSpace) Fork(asid uint16) (*AddressSpace, error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	child, err := New(as.phys, asid)
	if err != nil {
		return nil, err
	}
	child.layout = as.layout
	child.native.Store(as.native.Load())
	child.brkStart, child.brk = as.brkStart, as.brk
	child.forkedFrom = as
	for _, v := range as.vmas {
		c := *v
		child.vmas = append(child.vmas, &c)
		if c.Shared != nil {
			c.Shared.hold(1)
		}
	}
	// The child's references, taken a batch at a time: the parent holds
	// the pages meanwhile.
	refs := make([]uint64, 0, 512)
	ferr := as.tables.Copy(child.tables, 0, UserTop, func(va, d uint64) (uint64, uint64) {
		if refs = append(refs, pt.OA(d)); len(refs) == cap(refs) {
			refAll(as.phys, refs)
			refs = refs[:0]
		}
		if d&pt.SwShared == 0 && pt.Writable(d) {
			d = pt.MakeReadOnly(d) | pt.SwCOW
		}
		child.addRSS(1)
		return d, d
	})
	refAll(as.phys, refs)
	as.invalidate(0, UserTop)
	return child, ferr
}

// manyRefs is implemented by a Phys that takes or drops several references
// at once for less than one at a time (vm.PhysMem).
type manyRefs interface {
	RefMany(pas []uint64)
	FreeMany(pas []uint64)
}

func batchPhys(p Phys) (manyRefs, bool) {
	if sp, ok := p.(*spacePhys); ok {
		p = sp.Phys
	}
	m, ok := p.(manyRefs)
	return m, ok
}

// refAll takes a reference for each page of pas.
func refAll(p Phys, pas []uint64) {
	if m, ok := batchPhys(p); ok {
		m.RefMany(pas)
		return
	}
	for _, pa := range pas {
		p.Ref(pa)
	}
}

// freeAll drops a reference for each page of pas.
func freeAll(p Phys, pas []uint64) {
	if m, ok := batchPhys(p); ok {
		m.FreeMany(pas)
		return
	}
	for _, pa := range pas {
		p.FreePage(pa)
	}
}

// Release frees all pages and tables.
func (as *AddressSpace) Release() {
	as.released.Store(true)
	as.mu.Lock()
	// The pages that the fork shared with the parent, as virtual and
	// physical addresses, for reclaimCOW.
	var cow []uint64
	parent := as.forkedFrom
	as.forkedFrom = nil
	if parent != nil {
		cow = as.cowCopied
		as.tables.Range(0, UserTop, func(va, d uint64) {
			if d&pt.SwCOW != 0 {
				cow = append(cow, va, pt.OA(d))
			}
		})
	}
	as.unmapLocked(0, UserTop)
	as.tables.Free()
	as.mu.Unlock()
	if w := as.watcher.Load(); w != nil {
		w.released()
	}
	as.ReleasePending()
	if len(cow) > 0 {
		parent.reclaimCOW(cow)
	}
	if p, ok := as.phys.(*spacePhys); ok {
		p.end()
	}
}

// deferFree queues a page whose mapping was removed. It must not be reused
// until every vCPU running this address space has invalidated its TLB, so
// the kernel calls ReleasePending after the shootdown. Called with as.mu held.
func (as *AddressSpace) deferFree(pa uint64) {
	as.pending = append(as.pending, pa)
}

// ReleasePending frees pages queued by deferFree.
func (as *AddressSpace) ReleasePending() { as.releasePending(nil) }

// ReleasePendingAt is ReleasePending for a caller that has seen every vCPU
// flush generation gen. If the mappings have changed since, it leaves the
// pages for later: some may have been queued after that.
func (as *AddressSpace) ReleasePendingAt(gen uint64) { as.releasePending(&gen) }

func (as *AddressSpace) releasePending(gen *uint64) {
	as.mu.Lock()
	if gen != nil && as.TLBGen.Load() != *gen {
		as.mu.Unlock()
		return
	}
	p := as.pending
	as.pending = nil
	as.mu.Unlock()
	freeAll(as.phys, p)
}

// MapFixedPage maps one existing physical page (shared, e.g. the signal
// trampoline) at va.
func (as *AddressSpace) MapFixedPage(va, pa uint64, prot int, name string) error {
	obj := NewSharedObject(as.phys, nil)
	as.phys.Ref(pa)
	obj.pages[0] = pa
	defer obj.Release()
	_, err := as.Mmap(va, PageSize, prot, MAP_SHARED|MAP_FIXED, nil, 0, obj, name)
	return err
}

// word calls f with a host pointer to the aligned guest word at va, faulting it
// in (and breaking COW if write). The pointer must not be used after f: once
// the page is unmapped, its memory may be given back to Windows.
func (as *AddressSpace) word(va uint64, write bool, f func(*uint32)) error {
	if va&3 != 0 {
		return ErrInval
	}
	as.mu.Lock()
	defer as.mu.Unlock()
	h, err := as.resolve(va, write, true)
	if err != nil {
		return err
	}
	f((*uint32)(unsafe.Pointer(&h[0])))
	return nil
}

// Load32 atomically reads the aligned guest word at va.
func (as *AddressSpace) Load32(va uint64) (v uint32, err error) {
	err = as.word(va, false, func(p *uint32) { v = atomic.LoadUint32(p) })
	return v, err
}

// Update32 atomically replaces the aligned guest word at va by f of it and
// returns the old value.
func (as *AddressSpace) Update32(va uint64, f func(uint32) uint32) (old uint32, err error) {
	err = as.word(va, true, func(p *uint32) {
		for {
			old = atomic.LoadUint32(p)
			if atomic.CompareAndSwapUint32(p, old, f(old)) {
				return
			}
		}
	})
	return old, err
}

// PhysAddr returns the guest physical address backing va (0 if unmapped).
func (as *AddressSpace) PhysAddr(va uint64) uint64 {
	as.mu.Lock()
	defer as.mu.Unlock()
	h, err := as.resolve(va, false, true)
	if err != nil || h == nil {
		return 0
	}
	d := as.tables.Lookup(va)
	return pt.OA(d) | va&pageMask
}

// SharedAt reports whether va lies in a MAP_SHARED mapping, whose pages
// other address spaces can map too.
func (as *AddressSpace) SharedAt(va uint64) bool {
	as.mu.Lock()
	defer as.mu.Unlock()
	v := as.find(va)
	return v != nil && v.Shared != nil
}

// DiscardPages drops the pages in a range (MADV_DONTNEED); they are
// refilled on the next fault (zero or from the backing file/object).
func (as *AddressSpace) DiscardPages(addr, length uint64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.dropPages(pageDown(addr), addr+pageUp(length))
}

// FreeAnon drops the pages of private anonymous mappings in [addr,
// addr+length), which read as zeros again (MADV_FREE, which Linux may do as
// late as it likes). Pages of other mappings stay.
func (as *AddressSpace) FreeAnon(addr, length uint64) {
	start, end := pageDown(addr), addr+pageUp(length)
	as.mu.Lock()
	defer as.mu.Unlock()
	for _, v := range as.vmas {
		if v.End <= start || v.Start >= end || v.File != nil || v.Shared != nil {
			continue
		}
		as.dropPages(max(v.Start, start), min(v.End, end))
	}
}

// MergeAdjacent merges the VMA containing va with its successor if they are
// compatible anonymous mappings.
func (as *AddressSpace) MergeAdjacent(va uint64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	for i := 0; i+1 < len(as.vmas); i++ {
		a, b := as.vmas[i], as.vmas[i+1]
		if a.Start <= va && va < a.End && a.End == b.Start && a.Prot == b.Prot &&
			a.File == nil && b.File == nil && a.Shared == nil && b.Shared == nil {
			a.End = b.End
			as.vmas = append(as.vmas[:i+1], as.vmas[i+2:]...)
			return
		}
	}
}

// MergeRange merges the VMAs of [start, end) that Linux would have as one:
// anonymous, private and alike in protection, flags and name. mprotect and
// naming split them; mremap takes a range only within one.
func (as *AddressSpace) MergeRange(start, end uint64) {
	as.mu.Lock()
	defer as.mu.Unlock()
	for i := 0; i+1 < len(as.vmas); {
		a, b := as.vmas[i], as.vmas[i+1]
		if b.Start >= end || a.End <= start || a.End != b.Start || a.Prot != b.Prot || a.Flags != b.Flags || a.Name != b.Name ||
			a.File != nil || b.File != nil || a.Shared != nil || b.Shared != nil {
			i++
			continue
		}
		a.End = b.End
		as.vmas = append(as.vmas[:i+1], as.vmas[i+2:]...)
	}
}

// Mremap moves [old, old+oldSize) to a new location of newSize bytes.
func (as *AddressSpace) Mremap(old, oldSize, newSize, newAddr uint64, flags int) (uint64, error) {
	as.mu.Lock()
	defer as.mu.Unlock()
	v := as.find(old)
	if v == nil || old+oldSize > v.End {
		return 0, ErrFault
	}
	tmpl := *v
	if flags&MAP_FIXED != 0 {
		if newAddr&pageMask != 0 {
			return 0, ErrInval
		}
		as.unmapLocked(newAddr, newAddr+newSize)
	} else {
		var ok bool
		newAddr, ok = as.findGap(newSize, as.layout.MmapTop)
		if !ok {
			return 0, ErrNoMem
		}
	}
	nv := tmpl
	nv.Start, nv.End = newAddr, newAddr+newSize
	nv.Off = tmpl.Off + (old - tmpl.Start)
	if nv.Shared != nil {
		nv.Shared.hold(1) // before the old mapping goes
	}
	// Move PTEs.
	type mv struct{ va, d uint64 }
	var moves []mv
	as.tables.Range(old, old+oldSize, func(va, d uint64) {
		if va-old < newSize {
			moves = append(moves, mv{va, d})
		}
	})
	for _, m := range moves {
		as.tables.Unmap(m.va)
	}
	as.unmapLocked(old, old+oldSize)
	keep := min(oldSize, newSize)
	// Blocks whose four pages all move (memory mapped in blocks).
	full := map[uint64]int{}
	for _, m := range moves {
		full[m.va&^(4*PageSize-1)]++
	}
	for _, m := range moves {
		dst := newAddr + (m.va - old)
		if as.inBlocks() && m.d&pt.SwShared == 0 &&
			(!wholeBlockMoves(m.va, old, newAddr, keep) || full[m.va&^(4*PageSize-1)] != 4) {
			// Memory mapped in blocks: a page of a block that does not
			// move as a whole is copied, so that the new mapping's blocks
			// are each in one block of RAM.
			if pa, err := as.allocAt(dst); err == nil {
				src := pt.OA(m.d)
				copy(as.phys.Page(pa), as.phys.Page(src))
				as.tables.Map(dst, pa, toArmProt(nv.Prot), 0)
				as.deferFree(src)
				continue
			}
		}
		as.tables.Set(dst, m.d)
	}
	as.insert(&nv)
	as.invalidate(old, old+oldSize)
	as.invalidate(newAddr, newAddr+newSize)
	return newAddr, nil
}

// wholeBlockMoves reports whether va's block lies within the n bytes that
// mremap moves from old to dst, to a block (memory mapped in blocks).
func wholeBlockMoves(va, old, dst, n uint64) bool {
	const bsize = 4 * PageSize
	blk := va &^ (bsize - 1)
	return (dst-old)%bsize == 0 && blk >= old && blk+bsize <= old+n
}

// addRSS counts n pages that have become present. Called with as.mu held.
func (as *AddressSpace) addRSS(n int) {
	as.rss += n
	as.peakRSS = max(as.peakRSS, as.rss)
}

// Usage is how much memory an address space uses, in pages.
type Usage struct {
	Size int // mapped
	RSS  int // present
	Peak int // the most that have been present

	// The present pages by kind: private memory, unmodified pages of files,
	// and memory that mappings share.
	Anon, File, Shmem int

	Data, Stack, Text int // mapped: private writable, stack, code
}

// Usage returns the memory use. It looks at every present page.
func (as *AddressSpace) Usage() Usage {
	as.mu.Lock()
	defer as.mu.Unlock()
	u := Usage{RSS: as.rss, Peak: as.peakRSS}
	for _, v := range as.vmas {
		n := int((v.End - v.Start) / PageSize)
		u.Size += n
		switch {
		case v.Name == "[stack]":
			u.Stack += n
		case v.Prot&PROT_EXEC != 0:
			u.Text += n
		case v.private() && v.Prot&PROT_WRITE != 0:
			u.Data += n
		}
	}
	u.File, u.Shmem = as.pageKinds()
	u.Anon = max(u.RSS-u.File-u.Shmem, 0)
	return u
}

// pageKinds returns how many present pages are unmodified pages of files,
// and how many are of memory that mappings share. It walks the page tables
// of the whole address space, milliseconds for an Android app with
// thousands of mappings, and /proc/<pid>/status, stat and statm all ask,
// lmkd and top for every process again and again: so the counts are kept
// while no page has come or gone and no mapping has been removed or
// restricted (TLBGen), for at most usageMaxAge (pages that other processes
// stop sharing move from File to Anon without any of that). Called with
// as.mu held.
func (as *AddressSpace) pageKinds() (file, shmem int) {
	c := &as.usage
	gen := as.TLBGen.Load()
	if c.valid && c.rss == as.rss && c.gen == gen && c.nvmas == len(as.vmas) && time.Since(c.at) < usageMaxAge {
		return c.file, c.shmem
	}
	bp := pageBufs.Get().(*[]uint64)
	filePages := (*bp)[:0]
	defer func() { *bp = filePages[:0]; pageBufs.Put(bp) }()
	for _, v := range as.vmas {
		as.tables.Range(v.Start, v.End, func(_, d uint64) {
			switch {
			case v.Shared != nil:
				shmem++
			case v.File != nil:
				filePages = append(filePages, pt.OA(d))
			}
		})
	}
	refCounts(as.basePhys(), filePages, func(_ int, refs uint32) {
		if refs > 1 {
			file++ // the cache's copy, not one of its own
		}
	})
	*c = usageCache{file: file, shmem: shmem, rss: as.rss, gen: gen, nvmas: len(as.vmas), at: time.Now(), valid: true}
	return file, shmem
}

// usageCache is what pageKinds counted, and when.
type usageCache struct {
	file, shmem int
	rss         int
	gen         uint64
	nvmas       int
	at          time.Time
	valid       bool
}

const usageMaxAge = time.Second

// PeakRSS returns the most pages that have been present.
func (as *AddressSpace) PeakRSS() int {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.peakRSS
}

// RSS returns the number of present pages.
func (as *AddressSpace) RSS() int {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.rss
}

// PageStats returns resident and shared (refcount > 1) page counts in a range.
func (as *AddressSpace) PageStats(start, end uint64) (rss, shared int) {
	as.mu.Lock()
	defer as.mu.Unlock()
	// A process that exits meanwhile (/proc/PID/smaps of it) has no tables
	// any more.
	if as.released.Load() {
		return 0, 0
	}
	bp := pageBufs.Get().(*[]uint64)
	pas := (*bp)[:0]
	defer func() { *bp = pas[:0]; pageBufs.Put(bp) }()
	as.tables.Range(start, end, func(va, d uint64) {
		pas = append(pas, pt.OA(d))
	})
	rss = len(pas)
	refCounts(as.basePhys(), pas, func(_ int, refs uint32) {
		if refs > 1 {
			shared++
		}
	})
	return
}

// NewHostObject returns a shared object whose pages are the n guest physical
// pages starting at pa (a window onto host memory). The caller passes in one
// reference per page.
func NewHostObject(phys Phys, pa uint64, n uint64) *SharedObject {
	o := NewSharedObject(phys, nil)
	for i := uint64(0); i < n; i++ {
		o.pages[i] = pa + i*PageSize
	}
	return o
}

// SetFaultAround has a fault on one page of o fill in those around it too,
// pages in all, for an object that has all its pages (NewHostObject). It is
// for before o is mapped.
func (o *SharedObject) SetFaultAround(pages uint64) { o.near = pages }

// SetMemType makes the entries of o's pages give them memory type t
// (pt.MemWC, pt.MemUC; pt.MemWB is the default): for memory that a device
// writes without the CPU's caches. It is for before o is mapped.
func (o *SharedObject) SetMemType(t uint64) { o.mem = t & pt.MemMask }

// ReplaceWithShared copies [va, va+length) into obj and maps obj there
// instead, keeping the protection. The range must lie in one VMA.
//
// Writes by other threads during the copy can be lost.
func (as *AddressSpace) ReplaceWithShared(va, length uint64, obj *SharedObject) error {
	as.mu.Lock()
	v := as.find(va)
	if v == nil || va&pageMask != 0 || va+length > v.End {
		as.mu.Unlock()
		return ErrFault
	}
	prot, name := v.Prot, v.Name
	for off := uint64(0); off < length; off += PageSize {
		if v.Shared == nil && v.File == nil && !pt.Present(as.tables.Lookup(va+off)) {
			continue // still zero
		}
		h, err := as.resolve(va+off, false, false)
		if err != nil {
			as.mu.Unlock()
			return err
		}
		pa, _, err := obj.page(off / PageSize)
		if err != nil {
			as.mu.Unlock()
			return err
		}
		copy(as.phys.Page(pa), h[:PageSize])
		as.phys.FreePage(pa) // page's reference; obj keeps its own
	}
	as.mu.Unlock()
	_, err := as.Mmap(va, length, prot, MAP_SHARED|MAP_FIXED, nil, 0, obj, name)
	return err
}

// sharedFilePage gets the page of a private file mapping from the
// cross-container cache, unless the fault is a store to a writable mapping
// (which needs its own copy anyway).
func (as *AddressSpace) sharedFilePage(v *VMA, page uint64, write bool) (uint64, bool) {
	if v.File == nil || write && v.Prot&PROT_WRITE != 0 {
		return 0, false
	}
	pk, ok := v.File.(PageKeyed)
	if !ok {
		return 0, false
	}
	off, size := v.Off+page-v.Start, uint64(PageSize)
	g, blocks := as.basePhys().(sharedBlockGetter)
	if blocks = blocks && as.inBlocks(); blocks {
		size = pcache.BlockSize
	}
	k, load, ok := pk.PageKey(int64(off&^(size-1)), int64(size))
	if !ok {
		return 0, false
	}
	read := func(b []byte) {
		start := time.Now()
		load(b)
		as.fileRead(len(b), start)
	}
	if blocks {
		return g.SharedGetBlock(k, off&(size-1), read)
	}
	return as.phys.SharedGet(k, read)
}

// shareableID returns the cache id for a private file mapping whose pages
// can come from the shared page cache, or false for anonymous mappings and
// files that cannot be cached. Writable mappings share pages until written.
func shareableID(v *VMA) (uint64, bool) {
	if v.File == nil {
		return 0, false
	}
	if idf, ok := v.File.(Identified); ok {
		if id := idf.CacheID(); id != 0 {
			return id, true
		}
	}
	return 0, false
}
