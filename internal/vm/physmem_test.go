package vm

import (
	"sync"
	"sync/atomic"
	"testing"
)

func newMem(t *testing.T, pages int) *PhysMem {
	m, err := NewPhysMem(0x4000_0000, uint64(pages)<<12)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestImageInvalidate(t *testing.T) {
	m := newMem(t, 1024)
	content := byte('a')
	get := func(off uint64) (uint64, byte) {
		t.Helper()
		pa, err := m.ImageGet(7, off, func(b []byte) { b[0] = content })
		if err != nil {
			t.Fatal(err)
		}
		return pa, m.Page(pa)[0]
	}
	p0, _ := get(0)
	p1, _ := get(4096)
	p2, _ := get(8192)
	if again, _ := get(0); again != p0 {
		t.Fatal("page not shared")
	}
	m.FreePage(p0)

	content = 'b'
	m.ImageInvalidate(7, 4000, 200) // pages 0 and 1
	if _, c := get(0); c != 'b' {
		t.Errorf("page 0 is %c after a write", c)
	}
	if _, c := get(4096); c != 'b' {
		t.Errorf("page 1 is %c after a write", c)
	}
	if pa, _ := get(8192); pa != p2 {
		t.Error("page 2 was dropped by a write elsewhere")
	}
	if m.Page(p1)[0] != 'a' || m.RefCount(p1) != 1 {
		t.Error("existing mapping lost its page")
	}

	content = 'c'
	m.ImageInvalidate(7, 8191, -1)
	if _, c := get(8192); c != 'c' {
		t.Errorf("page 2 is %c after truncation", c)
	}
	m.ImageDisable(7)
	a, _ := get(0)
	b, _ := get(0)
	if n, _ := m.ImageStats(); a == b || n != 0 {
		t.Errorf("file still cached after ImageDisable (%d pages)", n)
	}
}

// A page read while the file changes must not stay in the cache.
func TestImageInvalidateDuringLoad(t *testing.T) {
	m := newMem(t, 1024)
	var content, written atomic.Uint32 // written: the write has returned
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 5000 {
				before := written.Load()
				pa, err := m.ImageGet(1, 0, func(b []byte) {
					v := content.Load()
					b[0], b[1], b[2] = byte(v), byte(v>>8), byte(v>>16)
				})
				if err != nil {
					t.Error(err)
					return
				}
				b := m.Page(pa)
				if got := uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16; got < before {
					t.Errorf("got version %d after write %d", got, before)
				}
				m.FreePage(pa)
			}
		})
	}
	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			v := content.Add(1)
			m.ImageInvalidate(1, 0, 3)
			written.Store(v)
		}
	})
	wg.Wait()
	close(stop)
	writer.Wait()
	m.ImageInvalidate(1, 0, -1)
	if used := m.Used(); used != 0 {
		t.Errorf("%d pages leaked", used)
	}
}

// Cached pages nobody maps are given back when memory runs out.
func TestImageReclaim(t *testing.T) {
	const pages = 4096
	m := newMem(t, pages)
	mapped, err := m.ImageGet(1, 0, func(b []byte) { b[0] = 'm' })
	if err != nil {
		t.Fatal(err)
	}
	for i := range uint64(3 * pages) {
		pa, err := m.ImageGet(2+i/100, i%100*4096, func([]byte) {})
		if err != nil {
			t.Fatalf("page %d: %v", i, err)
		}
		m.FreePage(pa) // unmapped again
	}
	for i := range pages - 1 {
		if _, err := m.AllocPage(); err != nil {
			t.Fatalf("anonymous page %d: %v", i, err)
		}
	}
	if m.Page(mapped)[0] != 'm' || m.RefCount(mapped) != 2 {
		t.Error("a mapped page was reclaimed")
	}
	if _, err := m.AllocPage(); err != ErrNoMem {
		t.Errorf("got %v, want ErrNoMem", err)
	}
	if n, _ := m.ImageStats(); n != 1 {
		t.Errorf("%d pages cached, want 1", n)
	}
}

func TestRefCounts(t *testing.T) {
	m := newMem(t, 1024)
	var pas []uint64
	for i := 0; i < 5; i++ {
		pa, err := m.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		for j := 0; j < i; j++ {
			m.Ref(pa)
		}
		pas = append(pas, pa)
	}
	img, err := m.ImageGet(7, 0, func([]byte) {})
	if err != nil {
		t.Fatal(err)
	}
	pas = append(pas, img)
	counts := make([]uint32, len(pas))
	m.RefCounts(pas, counts)
	for i, pa := range pas {
		if want := m.RefCount(pa); counts[i] != want {
			t.Errorf("page %d: RefCounts %d, RefCount %d", i, counts[i], want)
		}
	}
	if counts[0] != 1 || counts[4] != 5 {
		t.Errorf("counts %v, want 1 for the first and 5 for the fifth", counts)
	}
}
