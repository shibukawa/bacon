package vm

import (
	"math/bits"
	"os"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/arm64"
)

// A chunk goes back to the host only when all its pages are free (release),
// and few get so: page tables, the kernel's pages and the file cache are
// spread over them. Android with 700 MB freed (am kill-all) gave back 70 MB.
// So the free pages of chunks that keep memory are given back too, a page of
// the host at a time, once they were free for a trimPeriod: trimming. The
// chunk keeps its memory and its mapping in the guest; the system drops or
// zeroes the pages (hostDiscard), and faults them in again when they are
// used. What the pages held is gone or stale, which no one can tell: they
// are free, in no page table, and cleared when they are allocated again (a
// write from this process, which also makes a page the system may drop one
// it must keep, see trim_darwin.go).
var trimPeriod = 2 * time.Second // a variable for tests

// trimGroup is how many guest pages make a page of the host, the unit that
// trimming gives back.
var trimGroup = max(os.Getpagesize()/arm64.PageSize, 1)

// trims reports whether PhysMem trims its chunks: guest RAM of this
// process's own memory, in pages (not blocks), on a host that can discard
// (BACON_TRIM_RAM=0 turns it off).
func (m *PhysMem) trims() bool {
	return hostCanDiscard && m.ram == nil && !m.blocks && os.Getenv("BACON_TRIM_RAM") != "0"
}

// scheduleTrim is called with m.mu held after a page was freed.
func (m *PhysMem) scheduleTrim() {
	t := &m.chunks
	if t.trimming || t.closed || !m.trims() {
		return
	}
	t.trimming = true
	time.AfterFunc(trimPeriod, m.trimSome)
}

// trimSome gives back the groups of free pages that were free at the last
// pass too (seen), and marks those free now for the next one. It goes on
// while some are waiting.
func (m *PhysMem) trimSome() {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := &m.chunks
	waiting := false
	for i := range t.c {
		if t.closed {
			break
		}
		c := &t.c[i]
		if t.holes.has(i) || c.file || c.kept || c.used == m.pagesIn(i) {
			continue
		}
		if m.trimChunk(i) {
			waiting = true
		}
		if i%64 == 63 {
			m.mu.Unlock() // let others allocate
			m.mu.Lock()
		}
	}
	if !waiting || t.closed {
		t.trimming = false
		return
	}
	time.AfterFunc(trimPeriod, m.trimSome)
}

// trimChunk trims chunk i and reports whether some of its groups wait for
// the next pass. Called with m.mu held.
func (m *PhysMem) trimChunk(i int) (waiting bool) {
	c := &m.chunks.c[i]
	n := m.pagesIn(i)
	start := -1 // of the run of groups to give back
	flush := func(end int) {
		if start < 0 {
			return
		}
		off := uint64(i)*commitChunk + uint64(start)*arm64.PageSize
		zeroed, err := hostDiscard(unsafe.Add(m.host, off), uint64(end-start)*arm64.PageSize)
		if err == nil {
			for p := start; p < end; p++ {
				c.trimmed[p/64] |= 1 << (p % 64)
				if zeroed {
					c.zero[p/64] |= 1 << (p % 64)
				}
			}
		}
		start = -1
	}
	for g := 0; g+trimGroup <= n; g += trimGroup {
		free, seen, trimmed := true, true, true
		for p := g; p < g+trimGroup; p++ {
			bit := uint64(1) << (p % 64)
			free = free && c.free[p/64]&bit != 0
			seen = seen && c.seen[p/64]&bit != 0
			trimmed = trimmed && c.trimmed[p/64]&bit != 0
		}
		switch {
		case !free || trimmed:
			flush(g)
		case seen:
			if start < 0 {
				start = g
			}
		default:
			flush(g)
			for p := g; p < g+trimGroup; p++ {
				c.seen[p/64] |= 1 << (p % 64)
			}
			waiting = true
		}
	}
	flush(n - n%trimGroup)
	return waiting
}

// untrim forgets that page p of chunk c was free: it is taken.
func (c *ramChunk) untrim(p int) {
	c.seen[p/64] &^= 1 << (p % 64)
	c.trimmed[p/64] &^= 1 << (p % 64)
}

// Trimmed returns how much of committed guest RAM was given back to the
// host by trimming, in bytes.
func (m *PhysMem) Trimmed() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n uint64
	for i := range m.chunks.c {
		if m.chunks.holes.has(i) {
			continue
		}
		for _, w := range m.chunks.c[i].trimmed {
			n += uint64(bits.OnesCount64(w))
		}
	}
	return n * arm64.PageSize
}
