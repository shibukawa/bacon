package vm

import (
	"errors"
	"fmt"
	"math/bits"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
)

// Guest RAM is reserved as a whole and backed by memory of the host in chunks:
// when one of their pages is needed, until some time after the last one was
// freed. A container so costs about what its programs use.

const (
	commitChunk = 2 << 20 // a chunk is also mapped as a whole, which locks it
	chunkPages  = commitChunk / arm64.PageSize
)

// A chunk can only be given back when all its pages are free, so pages that
// are likely to be freed together are kept together: those of the file cache,
// which stay after the program that read them has ended, and those of each
// address space that uses more than a little. The rest share chunks.

// A pageOwner is a group of pages with chunks of their own.
type pageOwner struct {
	partly bitset // its chunks with both free pages and pages in use
}

// ownAfter is how many pages an address space takes from the shared chunks
// before it gets its own: small programs would waste most of a chunk.
const ownAfter = 256

type ramChunk struct {
	free  [chunkPages / 64]uint64 // a bit for each free page
	zero  [chunkPages / 64]uint64 // a bit for each page not used since commit: still zero
	used  int                     // allocated pages
	owner *pageOwner              // of its pages, if any are in use
	file  bool                    // its memory maps a file (commitFile)
	kept  bool                    // a decommit failed: the memory may still hold what it had
	// seen and trimmed are free pages that a pass of trimSome found free,
	// and those whose memory it gave back to the host (trim.go).
	seen, trimmed [chunkPages / 64]uint64
}

// bitset is a set of small numbers with a fast way to find the first one.
type bitset struct {
	w  []uint64
	lo int // words before this one are empty
	n  int
}

func newBitset(n int) bitset { return bitset{w: make([]uint64, (n+63)/64)} }

func (b *bitset) set(i int) {
	if b.w[i/64]&(1<<(i%64)) == 0 {
		b.w[i/64] |= 1 << (i % 64)
		b.n++
		b.lo = min(b.lo, i/64)
	}
}

func (b *bitset) clear(i int) {
	if b.w[i/64]&(1<<(i%64)) != 0 {
		b.w[i/64] &^= 1 << (i % 64)
		b.n--
	}
}

func (b *bitset) has(i int) bool { return b.w[i/64]&(1<<(i%64)) != 0 }

// first returns the smallest member, or -1.
func (b *bitset) first() int {
	for ; b.lo < len(b.w); b.lo++ {
		if w := b.w[b.lo]; w != 0 {
			return b.lo*64 + bits.TrailingZeros64(w)
		}
	}
	return -1
}

// last returns the largest member, or -1.
func (b *bitset) last() int {
	for i := len(b.w) - 1; i >= b.lo; i-- {
		if w := b.w[i]; w != 0 {
			return i*64 + 63 - bits.LeadingZeros64(w)
		}
	}
	return -1
}

// chunkTable says which chunks have memory and free pages. Each chunk is in
// exactly one of the sets, or in none if all its pages are in use.
type chunkTable struct {
	c      []ramChunk
	partly bitset // some pages free, some in use; also in the set of the owner
	empty  bitset // has memory, but no page in use
	holes  bitset // has no memory

	anon, file *pageOwner

	used     int               // allocated pages
	usedNow  atomic.Int64      // used, for reading without mu (UsedNow)
	low      [releaseAfter]int // fewest empty chunks in the last periods, the current one first
	ticking  bool              // releaseSome is scheduled
	trimming bool              // trimSome is scheduled
	closed   bool
}

func (m *PhysMem) initChunks() {
	n := int((m.Size + commitChunk - 1) / commitChunk)
	t := &m.chunks
	*t = chunkTable{c: make([]ramChunk, n), partly: newBitset(n), empty: newBitset(n), holes: newBitset(n)}
	t.anon, t.file = t.newOwner(), t.newOwner()
	for i := range t.c {
		for p := range m.pagesIn(i) {
			t.c[i].free[p/64] |= 1 << (p % 64)
		}
		t.holes.set(i)
	}
}

func (t *chunkTable) newOwner() *pageOwner { return &pageOwner{partly: newBitset(len(t.c))} }

// setPartly and clearPartly say whether chunk i has both free and used pages.
func (t *chunkTable) setPartly(i int) {
	t.partly.set(i)
	t.c[i].owner.partly.set(i)
}

func (t *chunkTable) clearPartly(i int) {
	t.partly.clear(i)
	t.c[i].owner.partly.clear(i)
}

// spacePages allocates the pages of one address space.
type spacePages struct {
	m     *PhysMem
	n     int        // pages allocated so far, up to ownAfter
	own   *pageOwner // after that
	anon  *pageOwner // of the table that own belongs to; Load makes a new one
	ended bool
}

// NewSpace returns a function that allocates pages for an address space, and
// one to call when the address space is gone. The first still works then.
func (m *PhysMem) NewSpace() (alloc func() (uint64, error), end func()) {
	s := &spacePages{m: m}
	return func() (uint64, error) { return m.alloc(s.owner) }, s.end
}

// NewBlockSpace is NewSpace for memory that is mapped in blocks
// (PhysMem.blocks): alloc gets the virtual address of the page, and gives
// the pages of each virtual block from one block of RAM, at their place in
// it, so that the block can be mapped as a whole. ok is false for other
// memory.
func (m *PhysMem) NewBlockSpace() (alloc func(va, near uint64) (uint64, error), end func(), ok bool) {
	if !m.blocks {
		return nil, nil, false
	}
	m.initBlocks()
	s := &spacePages{m: m}
	b := &blockSpace{s: s, res: map[uint64]*blockRes{}, last: map[uint64]uint64{}}
	return b.alloc, b.end, true
}

// AllocBlock returns blockPages zeroed pages that start at a block, each
// with one reference, for memory mapped in blocks (mm's shared objects).
func (m *PhysMem) AllocBlock() (uint64, error) {
	if !m.blocks {
		return 0, errors.ErrUnsupported
	}
	return m.allocBlock(func() *pageOwner { return m.chunks.anon })
}

// AllocPageAlone returns a zeroed page with one reference. For memory mapped
// in blocks, it is page slot of a block of its own, whose other pages stay
// unused, so that it can be mapped by itself: the vvar page, which no copy
// may stand for, and the vDSO.
func (m *PhysMem) AllocPageAlone(slot int) (uint64, error) {
	if !m.blocks {
		return m.AllocPage()
	}
	pa, err := m.AllocBlock()
	if err != nil {
		return 0, err
	}
	pa += uint64(slot) * arm64.PageSize
	m.Alone(pa)
	return pa, nil
}

// Alone marks the other pages of the block of a page from AllocPageAlone as
// unused (Reserved), as after a restore.
func (m *PhysMem) Alone(pa uint64) {
	if !m.blocks {
		return
	}
	m.initBlocks()
	blk := pa &^ (blockPages*arm64.PageSize - 1)
	for k := uint64(0); k < blockPages; k++ {
		if q := blk + k*arm64.PageSize; q != pa {
			m.setReserved(q, true)
		}
	}
}

// Blocks reports whether memory is mapped in blocks of 16 KB (the stub
// backend's): address spaces then keep what is mapped alone in blocks of
// its own.
func (m *PhysMem) Blocks() bool { return m.blocks }

// blockSpace reserves a block of RAM for each virtual block that an address
// space takes pages for. The reservation holds the references of the pages
// it has not given out yet.
type blockSpace struct {
	mu   sync.Mutex
	s    *spacePages
	res  map[uint64]*blockRes // by virtual block number
	last map[uint64]uint64    // virtual block -> its RAM, once all given out
}

type blockRes struct {
	pa   uint64
	used uint8 // pages given out
}

var blockTrace = os.Getenv("BACON_STUB_TRACE") != ""

func (b *blockSpace) alloc(va, near uint64) (uint64, error) {
	pa, how, err := b.alloc1(va, near)
	if blockTrace {
		fmt.Fprintf(os.Stderr, "alloc %p va %#x -> %#x (%s)\n", b, va, pa, how)
	}
	return pa, err
}

func (b *blockSpace) alloc1(va, near uint64) (uint64, string, error) {
	m := b.s.m
	vb, slot := va/(blockPages*arm64.PageSize), uint8(va/arm64.PageSize%blockPages)
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.res[vb]
	if _, ok := m.sharedIndex(near); ok {
		near = 0 // a block of the shared page cache: nothing joins it
	}
	if near != 0 && (r == nil || r.pa != near) {
		// The block's other pages are in the RAM block near (as copies
		// on write, after a mremap...): join them if the page there is
		// free.
		pa := near + uint64(slot)*arm64.PageSize
		if m.takeBack(pa) || m.takeOrphan(pa) {
			clear(m.Page(pa))
			return pa, "joined", nil
		}
	}
	if last := b.last[vb]; r == nil && last != 0 {
		// The block's RAM was all given out and is all free again (after
		// a munmap): use it again, if nothing else took any of it.
		delete(b.last, vb)
		if m.takeBackBlock(last) {
			r = &blockRes{pa: last}
			b.res[vb] = r
		}
	}
	if r != nil && r.used&(1<<slot) == 0 {
		return b.take(vb, r, slot), "reserved", nil
	}
	if r != nil {
		// The page was given out and freed since: take it back if nothing
		// else took it, rather than start another block.
		pa := r.pa + uint64(slot)*arm64.PageSize
		if m.takeBack(pa) || m.takeOrphan(pa) {
			clear(m.Page(pa))
			return pa, "taken back", nil
		}
	}
	pa, err := m.allocBlock(b.s.owner)
	if err != nil {
		// No block left: a page alone does too, if slowly.
		pa, err := m.alloc(b.s.owner)
		return pa, "single", err
	}
	if r != nil {
		b.release(r)
	}
	how := "new block"
	if r != nil {
		how = fmt.Sprintf("new block, slot used in %#x", r.pa)
	}
	r = &blockRes{pa: pa}
	b.res[vb] = r
	return b.take(vb, r, slot), how, nil
}

func (b *blockSpace) take(vb uint64, r *blockRes, slot uint8) uint64 {
	if r.used == 0 {
		for k := uint64(0); k < blockPages; k++ {
			b.s.m.setReserved(r.pa+k*arm64.PageSize, true)
		}
	}
	r.used |= 1 << slot
	if r.used == 1<<blockPages-1 {
		delete(b.res, vb)
		b.last[vb] = r.pa // for takeBack
	}
	pa := r.pa + uint64(slot)*arm64.PageSize
	b.s.m.setReserved(pa, false)
	// A backend may have let the guest at the reserved page (Reserved).
	clear(b.s.m.Page(pa))
	return pa
}

// takeBackBlock takes the block at pa if all its pages are free, each
// with one reference.
func (m *PhysMem) takeBackBlock(pa uint64) bool {
	pfn := uint32((pa - m.Base) >> arm64.PageShift)
	m.mu.Lock()
	for k := uint32(0); k < blockPages; k++ {
		if !m.isFree(pfn + k) {
			m.mu.Unlock()
			return false
		}
	}
	for k := uint32(0); k < blockPages; k++ {
		m.takeFree(pfn + k)
	}
	m.mu.Unlock()
	for k := uint64(0); k < blockPages; k++ {
		clear(m.Page(pa + k*arm64.PageSize))
	}
	return true
}

// isFree reports whether page pfn is free in a chunk with memory. Called
// with m.mu held.
func (m *PhysMem) isFree(pfn uint32) bool {
	t := &m.chunks
	i, p := int(pfn/chunkPages), pfn%chunkPages
	return m.ref[pfn] == 0 && !t.holes.has(i) && t.c[i].free[p/64]&(1<<(p%64)) != 0
}

// takeFree takes the free page pfn (isFree) with one reference. Called with
// m.mu held.
func (m *PhysMem) takeFree(pfn uint32) {
	t := &m.chunks
	i, p := int(pfn/chunkPages), pfn%chunkPages
	c := &t.c[i]
	if t.empty.has(i) {
		// The chunk had no page in use: it is in use again.
		t.empty.clear(i)
		t.low[0] = min(t.low[0], t.empty.n)
		c.owner = t.anon
		t.setPartly(i)
	}
	c.free[p/64] &^= 1 << (p % 64)
	c.zero[p/64] &^= 1 << (p % 64)
	c.untrim(int(p))
	c.used++
	t.used++
	t.usedNow.Store(int64(t.used))
	if c.used == m.pagesIn(i) {
		t.clearPartly(i)
	}
	m.ref[pfn] = 1
}

// takeBack takes the page at pa if it is free: a page of a block that an
// address space gave out and that was freed since.
func (m *PhysMem) takeBack(pa uint64) bool {
	pfn := uint32((pa - m.Base) >> arm64.PageShift)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.isFree(pfn) {
		return false
	}
	m.takeFree(pfn)
	return true
}

// ReserveFree makes the free page at pa, of a block whose other pages are
// in use, a reserved page of that block (keepOrphans), and reports whether
// it could: a backend that maps memory in blocks can then map the block
// whole. The address space whose block it is takes it when it needs the
// page (takeOrphan).
func (m *PhysMem) ReserveFree(pa uint64) bool {
	if !m.blocks || !m.takeBack(pa) {
		return false
	}
	clear(m.Page(pa))
	m.mu.Lock()
	m.keepOrphans(pa&^(blockPages*arm64.PageSize-1), 1<<((pa-m.Base)/arm64.PageSize%blockPages))
	m.mu.Unlock()
	m.setReserved(pa, true)
	return true
}

// takeOrphan takes the orphaned reserved page at pa (keepOrphans) for the
// address space of its block.
func (m *PhysMem) takeOrphan(pa uint64) bool {
	if !m.Reserved(pa) {
		return false
	}
	blk := pa &^ (blockPages*arm64.PageSize - 1)
	bit := uint8(1 << ((pa - m.Base) / arm64.PageSize % blockPages))
	m.mu.Lock()
	mask, ok := m.orphans[blk]
	if !ok || mask&bit == 0 {
		m.mu.Unlock()
		return false
	}
	if mask &^= bit; mask == 0 {
		delete(m.orphans, blk)
	} else {
		m.orphans[blk] = mask
	}
	m.mu.Unlock()
	m.setReserved(pa, false)
	return true // its reference is now the caller's
}

// release frees the pages of r that it did not give out.
func (b *blockSpace) release(r *blockRes) {
	for k := 0; k < blockPages; k++ {
		if r.used&(1<<k) == 0 {
			pa := r.pa + uint64(k)*arm64.PageSize
			b.s.m.setReserved(pa, false)
			b.s.m.FreePage(pa)
		}
	}
}

// initBlocks makes the tables of memory mapped in blocks.
func (m *PhysMem) initBlocks() {
	m.resvOnce.Do(func() {
		pages := m.Size / arm64.PageSize
		m.resv = make([]atomic.Uint64, (pages+63)/64)
		m.imgBlk = make([]atomic.Uint64, (pages/blockPages+63)/64)
	})
}

// Reserved reports whether pa is a page that an address space reserved
// with the others of its block and has not used yet. A backend that maps
// memory in blocks may map it with them, so that a block whose last pages
// are not mapped (the end of a mapping that ends inside the block) can
// still be mapped as a whole. Such a page is cleared before it is used.
func (m *PhysMem) Reserved(pa uint64) bool {
	if pa < m.Base || pa >= m.Base+m.Size {
		return false
	}
	pfn := (pa - m.Base) / arm64.PageSize
	return m.resv[pfn/64].Load()&(1<<(pfn%64)) != 0
}

func (m *PhysMem) setReserved(pa uint64, on bool) {
	pfn := (pa - m.Base) / arm64.PageSize
	w := &m.resv[pfn/64]
	if on {
		w.Or(1 << (pfn % 64))
	} else {
		w.And(^uint64(1 << (pfn % 64)))
	}
}

func (b *blockSpace) end() {
	b.mu.Lock()
	m := b.s.m
	for vb, r := range b.res {
		delete(b.res, vb)
		// Pages of the block that another process still uses (a child's
		// copies on write) keep the unused ones reserved with them.
		m.mu.Lock()
		shared := false
		for k := uint32(0); k < blockPages; k++ {
			pfn := uint32((r.pa-m.Base)>>arm64.PageShift) + k
			if r.used&(1<<k) != 0 && m.ref[pfn] != 0 {
				shared = true
			}
		}
		if shared {
			m.keepOrphans(r.pa, ^r.used&(1<<blockPages-1))
		}
		m.mu.Unlock()
		if !shared {
			b.release(r)
		}
	}
	clear(b.last)
	b.mu.Unlock()
	b.s.end()
}

// owner is called with m.mu held.
func (s *spacePages) owner() *pageOwner {
	if s.own == nil || s.anon != s.m.chunks.anon {
		s.own, s.anon = nil, s.m.chunks.anon
		if s.n++; s.ended || s.n <= ownAfter {
			return s.m.chunks.anon
		}
		s.own = s.m.chunks.newOwner()
	}
	return s.own
}

// end lets others use what is left in the chunks of s: pages that are still
// shared with a child process.
func (s *spacePages) end() {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	t := &s.m.chunks
	if s.own != nil {
		for i := range t.c {
			if c := &t.c[i]; c.owner == s.own {
				c.owner = t.anon
				if t.partly.has(i) {
					t.anon.partly.set(i)
				}
			}
		}
	}
	s.own, s.ended = nil, true
}

// pagesIn returns the number of pages of chunk i; the last may be smaller.
func (m *PhysMem) pagesIn(i int) int {
	return int(min(commitChunk, m.Size-uint64(i)*commitChunk) / arm64.PageSize)
}

// commit gives chunk i, a hole, memory and makes it empty.
func (m *PhysMem) commit(i int) error {
	off, size := uint64(i)*commitChunk, uint64(m.pagesIn(i))*arm64.PageSize
	addr := unsafe.Add(m.host, off)
	if m.ram != nil {
		if err := m.ram.commit(addr, off, size); err != nil {
			return err
		}
	} else if err := hostCommit(addr, size); err != nil {
		return err
	}
	if m.mapFn != nil {
		if err := m.mapFn(off, size); err != nil {
			m.decommit(addr, off, size)
			return err
		}
	}
	c := &m.chunks.c[i]
	c.file = false
	c.seen, c.trimmed = [chunkPages / 64]uint64{}, [chunkPages / 64]uint64{}
	// The system zeroes what it commits, but where a decommit failed the
	// commit can find the old memory still there: its pages are cleared
	// when they are allocated.
	if !c.kept {
		for p := range m.pagesIn(i) {
			c.zero[p/64] |= 1 << (p % 64)
		}
	}
	c.kept = false
	m.chunks.holes.clear(i)
	m.chunks.empty.set(i)
	return nil
}

// commitFile gives chunk i, a hole, the pages of f at off, copy-on-write
// (see Load). It fails, and leaves the hole, where the system cannot map
// files there.
func (m *PhysMem) commitFile(i int, f *os.File, off int64) error {
	start, size := uint64(i)*commitChunk, uint64(m.pagesIn(i))*arm64.PageSize
	addr := unsafe.Add(m.host, start)
	if m.ram != nil {
		// A private copy of the file could not be shared with other
		// processes; the caller copies the pages instead.
		return errors.ErrUnsupported
	}
	if err := hostMapFile(addr, size, f, off); err != nil {
		return err
	}
	if m.mapFn != nil {
		if err := m.mapFn(start, size); err != nil {
			if hostDecommit(addr, size) != nil {
				m.chunks.c[i].kept = true
			}
			return err
		}
	}
	m.chunks.c[i].file = true
	m.chunks.holes.clear(i)
	m.chunks.empty.set(i)
	filesMapped.Add(1)
	return nil
}

// decommit takes the memory of a chunk. If that fails, the memory stays and
// the next commit finds it there, with what it held.
func (m *PhysMem) decommit(addr unsafe.Pointer, off, size uint64) {
	var err error
	if m.ram != nil {
		err = m.ram.decommit(addr, off, size)
	} else {
		err = hostDecommit(addr, size)
	}
	if err != nil {
		m.chunks.c[off/commitChunk].kept = true
	}
}

// filesMapped counts the chunks commitFile mapped (for tests).
var filesMapped atomic.Int64

// release takes the memory of chunk i, which is empty, and makes it a hole.
func (m *PhysMem) release(i int) error {
	off, size := uint64(i)*commitChunk, uint64(m.pagesIn(i))*arm64.PageSize
	if m.unmapFn != nil {
		if err := m.unmapFn(off, size); err != nil {
			return err
		}
	}
	m.decommit(unsafe.Add(m.host, off), off, size)
	m.chunks.empty.clear(i)
	m.chunks.holes.set(i)
	return nil
}

// takePage allocates a page and returns its frame number, and whether the page
// is still zero from the commit. The lowest chunk comes first, so that the
// others can get empty. Called with m.mu held.
func (m *PhysMem) takePage(o *pageOwner) (uint32, bool, error) {
	t := &m.chunks
	i := o.partly.first()
	if i < 0 {
		var err error
		if i = t.empty.first(); i < 0 {
			if i = t.holes.first(); i >= 0 {
				if err = m.commit(i); err != nil {
					i = -1
				}
			}
		}
		if i >= 0 {
			t.empty.clear(i)
			t.low[0] = min(t.low[0], t.empty.n)
			t.c[i].owner = o
			t.setPartly(i)
		} else if i = t.partly.first(); i < 0 { // else a page of another owner's chunk
			if err == nil {
				err = ErrNoMem
			}
			return 0, false, err
		}
	}
	c := &t.c[i]
	for w, b := range c.free {
		if b != 0 {
			p := w*64 + bits.TrailingZeros64(b)
			c.free[w] &^= 1 << (p % 64)
			zero := c.zero[w]&(1<<(p%64)) != 0
			c.zero[w] &^= 1 << (p % 64)
			c.untrim(p)
			c.used++
			t.used++
			t.usedNow.Store(int64(t.used))
			if c.used == m.pagesIn(i) {
				t.clearPartly(i)
			}
			return uint32(i*chunkPages + p), zero, nil
		}
	}
	panic("vm: no free page in a chunk that has one")
}

// blockPages is how many pages make a block (16 KB, the page of a Mac), for
// backends that map guest memory in blocks (PhysMem.blocks).
const blockPages = 4

// nibbles has the lowest bit of each 4-bit group of a word.
const nibbles = 0x1111_1111_1111_1111

// takeBlock takes blockPages free pages that start at a multiple of
// blockPages, and returns the first frame number and which pages were
// still zero (a bit each). Called with m.mu held.
func (m *PhysMem) takeBlock(o *pageOwner) (uint32, uint8, error) {
	t := &m.chunks
	find := func(i int) int {
		c := &t.c[i]
		for w, b := range c.free {
			if f := b & (b >> 1) & (b >> 2) & (b >> 3) & nibbles; f != 0 {
				return w*64 + bits.TrailingZeros64(f)
			}
		}
		return -1
	}
	i, p := -1, -1
	for j := o.partly.first(); j >= 0 && j < len(t.c); j++ {
		if o.partly.has(j) {
			if p = find(j); p >= 0 {
				i = j
				break
			}
		}
	}
	if i < 0 {
		var err error
		if i = t.empty.first(); i < 0 {
			if i = t.holes.first(); i >= 0 {
				if err = m.commit(i); err != nil {
					i = -1
				}
			}
		}
		if i < 0 {
			if err == nil {
				err = ErrNoMem
			}
			return 0, 0, err
		}
		t.empty.clear(i)
		t.low[0] = min(t.low[0], t.empty.n)
		t.c[i].owner = o
		t.setPartly(i)
		p = find(i)
		if p < 0 {
			panic("vm: no free block in an empty chunk")
		}
	}
	c := &t.c[i]
	var zero uint8
	for k := 0; k < blockPages; k++ {
		q := p + k
		c.free[q/64] &^= 1 << (q % 64)
		c.untrim(q)
		if c.zero[q/64]&(1<<(q%64)) != 0 {
			zero |= 1 << k
		}
		c.zero[q/64] &^= 1 << (q % 64)
	}
	c.used += blockPages
	t.used += blockPages
	t.usedNow.Store(int64(t.used))
	if c.used == m.pagesIn(i) {
		t.clearPartly(i)
	}
	return uint32(i*chunkPages + p), zero, nil
}

// allocBlock returns a block of blockPages zeroed pages, aligned to the
// block, each with one reference.
func (m *PhysMem) allocBlock(owner func() *pageOwner) (uint64, error) {
	for {
		m.mu.Lock()
		pfn, zero, err := m.takeBlock(owner())
		if err != nil {
			m.mu.Unlock()
			if m.reclaim() {
				continue
			}
			return 0, err
		}
		for k := uint32(0); k < blockPages; k++ {
			m.ref[pfn+k] = 1
		}
		if m.wholeBlk == nil {
			m.wholeBlk = make([]uint64, (m.Size/arm64.PageSize/blockPages+63)/64)
		}
		b := pfn / blockPages
		m.wholeBlk[b/64] |= 1 << (b % 64)
		m.mu.Unlock()
		pa := m.Base + uint64(pfn)<<arm64.PageShift
		for k := 0; k < blockPages; k++ {
			if zero&(1<<k) == 0 {
				clear(m.Page(pa + uint64(k)*arm64.PageSize))
			}
		}
		return pa, nil
	}
}

// blockBusy reports whether pfn is a page of a block given out whole
// (allocBlock) whose other pages are in use, orphans aside. Called with
// m.mu held.
func (m *PhysMem) blockBusy(pfn uint32) bool {
	b := pfn / blockPages
	if m.wholeBlk == nil || m.wholeBlk[b/64]&(1<<(b%64)) == 0 {
		return false
	}
	first := b * blockPages
	orphans := m.orphans[m.Base+uint64(first)<<arm64.PageShift]
	for k := uint32(0); k < blockPages; k++ {
		if first+k != pfn && orphans&(1<<k) == 0 && m.ref[first+k] != 0 {
			return true
		}
	}
	return false
}

// breakBlock forgets that pfn's block was given out whole while its pages
// are in use: each is freed for itself from now on, not kept as an orphan
// (blockBusy). Orphans it already has go as before, with the last of the
// others (blockFreed). Called with m.mu held.
func (m *PhysMem) breakBlock(pfn uint32) {
	b := pfn / blockPages
	m.wholeBlk[b/64] &^= 1 << (b % 64)
}

// blockGone forgets that pfn's block was given out whole once all its
// pages are free. Called with m.mu held.
func (m *PhysMem) blockGone(pfn uint32) {
	b := pfn / blockPages
	if m.wholeBlk == nil || m.wholeBlk[b/64]&(1<<(b%64)) == 0 {
		return
	}
	for k := uint32(0); k < blockPages; k++ {
		if m.ref[b*blockPages+k] != 0 {
			return
		}
	}
	m.wholeBlk[b/64] &^= 1 << (b % 64)
}

// putPage frees the page with frame number pfn. Called with m.mu held.
func (m *PhysMem) putPage(pfn uint32) {
	t := &m.chunks
	i, p := int(pfn/chunkPages), pfn%chunkPages
	c := &t.c[i]
	c.free[p/64] |= 1 << (p % 64)
	c.used--
	t.used--
	t.usedNow.Store(int64(t.used))
	m.scheduleTrim()
	if c.used > 0 {
		t.setPartly(i)
		return
	}
	t.clearPartly(i)
	c.owner = nil
	t.empty.set(i)
	m.scheduleRelease()
}

const (
	// keepEmpty chunks are never released, for programs that start and end.
	keepEmpty = 4
	// Getting a chunk back costs much more than keeping it, so only those are
	// released that were not needed for releaseAfter periods: a program that
	// uses much memory again and again keeps it.
	releasePeriod = 500 * time.Millisecond
	releaseAfter  = 6
)

// scheduleRelease is called with m.mu held.
func (m *PhysMem) scheduleRelease() {
	t := &m.chunks
	if t.ticking || t.closed || t.empty.n <= keepEmpty {
		return
	}
	t.ticking = true
	t.low = [releaseAfter]int{} // not known: none
	t.low[0] = t.empty.n
	time.AfterFunc(releasePeriod, m.releaseSome)
}

// releaseSome runs after each period while there are chunks to release.
func (m *PhysMem) releaseSome() {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &m.chunks
	unneeded := slices.Min(t.low[:]) - keepEmpty
	for n := (unneeded + 1) / 2; n > 0 && !t.closed && t.empty.n > keepEmpty; n-- {
		if m.release(t.empty.last()) != nil {
			break
		}
		for i := range t.low {
			t.low[i]--
		}
		m.mu.Unlock() // let others allocate
		m.mu.Lock()
	}
	if t.closed || t.empty.n <= keepEmpty {
		t.ticking = false
		return
	}
	copy(t.low[1:], t.low[:])
	t.low[0] = t.empty.n
	time.AfterFunc(releasePeriod, m.releaseSome)
}

// StopRelease must be called before the partition is closed.
func (m *PhysMem) StopRelease() {
	m.mu.Lock()
	m.chunks.closed = true
	m.mu.Unlock()
}

// Committed returns how much memory of the host guest RAM uses, in bytes.
func (m *PhysMem) Committed() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return uint64(len(m.chunks.c)-m.chunks.holes.n) * commitChunk
}
