package vm

import (
	"errors"
	"math/bits"
	"os"
	"slices"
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

	used    int               // allocated pages
	low     [releaseAfter]int // fewest empty chunks in the last periods, the current one first
	ticking bool              // releaseSome is scheduled
	closed  bool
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
			c.used++
			t.used++
			if c.used == m.pagesIn(i) {
				t.clearPartly(i)
			}
			return uint32(i*chunkPages + p), zero, nil
		}
	}
	panic("vm: no free page in a chunk that has one")
}

// putPage frees the page with frame number pfn. Called with m.mu held.
func (m *PhysMem) putPage(pfn uint32) {
	t := &m.chunks
	i, p := int(pfn/chunkPages), pfn%chunkPages
	c := &t.c[i]
	c.free[p/64] |= 1 << (p % 64)
	c.used--
	t.used--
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
