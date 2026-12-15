package vm

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// hooked records which chunks are mapped into the partition.
func hooked(t *testing.T, chunks int) (*PhysMem, map[uint64]bool) {
	m := newMem(t, chunks*chunkPages)
	mapped := map[uint64]bool{}
	m.setRAMHooks(func(off, size uint64) error {
		if mapped[off] || size != commitChunk {
			t.Errorf("map %#x+%#x", off, size)
		}
		mapped[off] = true
		return nil
	}, func(off, size uint64) error {
		if !mapped[off] || size != commitChunk {
			t.Errorf("unmap %#x+%#x", off, size)
		}
		delete(mapped, off)
		return nil
	})
	return m, mapped
}

func alloc(t *testing.T, m *PhysMem, n int) []uint64 {
	t.Helper()
	pas := make([]uint64, n)
	for i := range pas {
		pa, err := m.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range m.Page(pa) {
			if b != 0 {
				t.Fatalf("page %d is not zeroed", i)
			}
		}
		m.Page(pa)[0], m.Page(pa)[4095] = 1, 2
		pas[i] = pa
	}
	return pas
}

func waitCommitted(t *testing.T, m *PhysMem, want uint64) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); m.Committed() > want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d MB still committed, want %d", m.Committed()>>20, want>>20)
		}
	}
}

func TestReleaseChunks(t *testing.T) {
	m, mapped := hooked(t, 40)
	keep := alloc(t, m, 1)
	pas := alloc(t, m, 30*chunkPages)
	if c := m.Committed(); c != 31*commitChunk {
		t.Fatalf("%d MB committed", c>>20)
	}
	for _, pa := range pas {
		m.FreePage(pa)
	}
	if c := m.Committed(); c != 31*commitChunk {
		t.Errorf("released at once: %d MB left", c>>20)
	}
	waitCommitted(t, m, (1+keepEmpty)*commitChunk)
	m.mu.Lock()
	if len(mapped) != 1+keepEmpty {
		t.Errorf("%d chunks mapped", len(mapped))
	}
	m.mu.Unlock()
	if p := m.Page(keep[0]); p[0] != 1 || p[4095] != 2 {
		t.Error("a page in use changed")
	}
	alloc(t, m, 40*chunkPages-1) // the holes are filled again
	if _, err := m.AllocPage(); err != ErrNoMem {
		t.Errorf("got %v, want ErrNoMem", err)
	}
}

// Pages of the file cache must not keep the memory of a program that ended.
func TestFilePagesApart(t *testing.T) {
	m, _ := hooked(t, 40)
	var pas []uint64
	for i := range 20 * chunkPages {
		pas = append(pas, alloc(t, m, 1)...)
		if i%100 == 0 {
			pa, err := m.ImageGet(1, uint64(i)*4096, func(b []byte) { b[0] = 'f' })
			if err != nil {
				t.Fatal(err)
			}
			m.FreePage(pa) // unmapped, but cached
		}
	}
	for _, pa := range pas {
		m.FreePage(pa)
	}
	waitCommitted(t, m, (1+keepEmpty)*commitChunk)
	if n, _ := m.ImageStats(); n == 0 || m.Used() != n {
		t.Errorf("%d pages cached, %d used", n, m.Used())
	}
}

// Memory that is needed again and again must not come and go.
func TestKeepsNeeded(t *testing.T) {
	m, _ := hooked(t, 40)
	maps, mapFn := 0, m.mapFn
	m.mapFn = func(off, size uint64) error { maps++; return mapFn(off, size) }
	for range 5 {
		for _, pa := range alloc(t, m, 30*chunkPages) {
			m.FreePage(pa)
		}
		time.Sleep(releaseAfter * releasePeriod / 3)
	}
	m.mu.Lock()
	if maps != 30 {
		t.Errorf("mapped %d chunks, want 30", maps)
	}
	m.mu.Unlock()
	waitCommitted(t, m, keepEmpty*commitChunk)
}

// keptRAM gives a chunk memory once and never takes it: every decommit fails.
type keptRAM map[uint64]bool

func (r keptRAM) commit(addr unsafe.Pointer, off, size uint64) error {
	if !r[off] {
		r[off] = true
		return hostCommit(addr, size)
	}
	return nil
}

func (r keptRAM) decommit(addr unsafe.Pointer, off, size uint64) error {
	return errors.New("no")
}

// Where a decommit failed, the next commit finds the old memory: its pages
// must not be taken as zero.
func TestDecommitFails(t *testing.T) {
	m, _ := hooked(t, 40)
	m.ram = keptRAM{}
	for _, pa := range alloc(t, m, 30*chunkPages) {
		m.FreePage(pa)
	}
	waitCommitted(t, m, keepEmpty*commitChunk)
	alloc(t, m, 40*chunkPages) // checks that each page is zero
}

// A chunk that cannot be committed must not be lost.
func TestCommitFails(t *testing.T) {
	m, _ := hooked(t, 4)
	fail, ok := errors.New("no"), m.mapFn
	m.mapFn = func(off, size uint64) error { return fail }
	if _, err := m.AllocPage(); err != fail {
		t.Errorf("got %v", err)
	}
	m.mapFn = ok
	alloc(t, m, 4*chunkPages)
}

func TestSaveWithHoles(t *testing.T) {
	m, _ := hooked(t, 40)
	pas := alloc(t, m, 30*chunkPages)
	for i, pa := range pas {
		if i != 25*chunkPages+3 && i != 7 {
			m.FreePage(pa)
		}
	}
	waitCommitted(t, m, (2+keepEmpty)*commitChunk)
	var b bytes.Buffer
	img, err := m.Save(&b)
	if err != nil {
		t.Fatal(err)
	}
	if b.Len() != 2*commitChunk {
		t.Errorf("saved %d MB for two pages", b.Len()>>20)
	}
	n, _ := hooked(t, 40)
	alloc(t, n, 3*chunkPages) // what a new machine uses itself; replaced
	if _, err := n.Load(&b, img); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{7, 25*chunkPages + 3} {
		if p := n.Page(pas[i]); p[0] != 1 || p[4095] != 2 || n.RefCount(pas[i]) != 1 {
			t.Errorf("page %d differs", i)
		}
	}
	if n.Used() != 2 {
		t.Errorf("%d pages used", n.Used())
	}
	alloc(t, n, 40*chunkPages-2)
}

// Pages keep their contents while chunks come and go.
func TestChunksConcurrent(t *testing.T) {
	m := newMem(t, 64*chunkPages)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(1, uint64(g)))
			for round := range 12 {
				var mine []uint64
				for i := range r.IntN(6 * chunkPages) {
					pa, err := m.AllocPage()
					if err != nil {
						t.Error(err)
						return
					}
					m.Page(pa)[i%4096] = byte(g + 1)
					mine = append(mine, pa)
				}
				time.Sleep(time.Duration(r.IntN(200)) * time.Millisecond)
				for i, pa := range mine {
					if m.Page(pa)[i%4096] != byte(g+1) {
						t.Errorf("round %d: page %d changed", round, i)
						return
					}
					m.FreePage(pa)
				}
				time.Sleep(time.Duration(r.IntN(900)) * time.Millisecond)
			}
		})
	}
	wg.Wait()
	if m.Used() != 0 {
		t.Errorf("%d pages leaked", m.Used())
	}
	waitCommitted(t, m, keepEmpty*commitChunk)
}

func BenchmarkAllocFree(b *testing.B) {
	m, err := NewPhysMem(0x4000_0000, 1<<30)
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	pas := make([]uint64, 10000)
	for b.Loop() {
		for i := range pas {
			pas[i], _ = m.AllocPage()
		}
		for _, pa := range pas {
			m.FreePage(pa)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(pas)), "ns/page")
}

// A program that ends gives back its memory even if it ran next to another.
func TestSpacesApart(t *testing.T) {
	m, _ := hooked(t, 64)
	type space struct {
		alloc func() (uint64, error)
		end   func()
		pas   []uint64
	}
	var s [4]space
	for i := range s {
		s[i].alloc, s[i].end = m.NewSpace()
	}
	for range 10 * chunkPages {
		for i := range s {
			pa, err := s[i].alloc()
			if err != nil {
				t.Fatal(err)
			}
			s[i].pas = append(s[i].pas, pa)
		}
	}
	for _, p := range s[:3] {
		for i, pa := range p.pas {
			if i != 5000 { // shared with a child
				m.FreePage(pa)
			}
		}
		p.end()
	}
	// Two shared chunks of the small parts, 10 of the last, one for each child.
	waitCommitted(t, m, (2+10+3+keepEmpty)*commitChunk)
	for _, pa := range s[3].pas {
		m.FreePage(pa)
	}
	s[3].end()
	for range 3 {
		m.FreePage(s[0].pas[5000])
		copy(s[:], s[1:])
	}
	if _, err := s[0].alloc(); err != nil || m.Used() != 1 {
		t.Errorf("after the end: %v, %d pages used", err, m.Used())
	}
	// When there is no other memory, the pages of any chunk are used.
	a, _ := m.NewSpace()
	for range ownAfter + chunkPages/2 {
		a()
	}
	alloc(t, m, m.pagesFree())
	if _, err := m.AllocPage(); err != ErrNoMem {
		t.Errorf("got %v, want ErrNoMem", err)
	}
}

func (m *PhysMem) pagesFree() int { return len(m.ref) - m.Used() }
