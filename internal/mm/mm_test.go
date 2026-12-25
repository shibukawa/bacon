package mm_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

func newAS(t *testing.T) (*vm.PhysMem, *mm.AddressSpace) {
	pm, err := vm.NewPhysMem(0x4000_0000, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pm.Close)
	as, err := mm.New(pm, 1)
	if err != nil {
		t.Fatal(err)
	}
	return pm, as
}

func TestMmapCopyFork(t *testing.T) {
	pm, as := newAS(t)
	addr, err := as.Mmap(0, 3*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("hello across pages")
	if err := as.CopyOut(addr+4096-5, msg); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(msg))
	as.CopyIn(addr+4096-5, got)
	if !bytes.Equal(got, msg) {
		t.Fatalf("got %q", got)
	}
	used := pm.Used()
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.CopyOut(addr+4096-5, []byte("HELLO")); err != nil {
		t.Fatal(err)
	}
	as.CopyIn(addr+4096-5, got)
	if !bytes.Equal(got, msg) {
		t.Fatalf("parent changed: %q", got)
	}
	child.CopyIn(addr+4096-5, got)
	if string(got[:5]) != "HELLO" {
		t.Fatalf("child: %q", got)
	}
	child.Release()
	_ = used
	if err := as.Mprotect(addr, 4096, mm.PROT_READ); err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr, []byte("x")); err == nil {
		t.Fatal("write to RO succeeded")
	}
	if err := as.Poke(addr, []byte("x")); err != nil {
		t.Fatal(err)
	}
	as.Munmap(addr, 3*4096)
	if err := as.CopyIn(addr, got); err == nil {
		t.Fatal("read of unmapped succeeded")
	}
}

func TestBrk(t *testing.T) {
	_, as := newAS(t)
	as.SetBrk(0x10_0000)
	if b := as.Brk(0x10_5000); b != 0x10_5000 {
		t.Fatalf("brk %#x", b)
	}
	if err := as.CopyOut(0x10_4ff0, make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
}

type memFile struct{ b []byte }

func (f *memFile) ReadAt(p []byte, off int64) (int, error)  { return copy(p, f.b[off:]), nil }
func (f *memFile) WriteAt(p []byte, off int64) (int, error) { return copy(f.b[off:], p), nil }
func (f *memFile) Size() int64                              { return int64(len(f.b)) }

// Shared mappings write back what the guest stored and nothing else.
func TestSharedWriteBack(t *testing.T) {
	pm, as := newAS(t)
	f := &memFile{b: bytes.Repeat([]byte("."), 2*4096+100)}
	o := mm.NewSharedObject(pm, f)
	o.SetWriter(f, nil)
	addr, err := as.Mmap(0, 3*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_SHARED, nil, 0, o, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []uint64{0, 4096, 8192} {
		if err := as.CopyOut(addr+off, []byte("guest")); err != nil {
			t.Fatal(err)
		}
	}
	o.WriteBack()
	if string(f.b[4096:4101]) != "guest" || string(f.b[8192:8197]) != "guest" || len(f.b) != 2*4096+100 {
		t.Fatal("stores did not reach the file")
	}

	copy(f.b, "host!") // edited behind our back
	as.CopyOut(addr+4096, []byte("again"))
	o.WriteBack()
	if string(f.b[:5]) != "host!" {
		t.Errorf("unchanged page overwrote the file: %q", f.b[:5])
	}
	if string(f.b[4096:4101]) != "again" {
		t.Errorf("second store lost: %q", f.b[4096:4101])
	}

	// The last store before munmap is written; then the pages are released
	// and a new mapping reads the file again.
	as.CopyOut(addr+4096, []byte("final"))
	as.Munmap(addr, 3*4096)
	as.ReleasePending()
	before := pm.Used()
	o.WriteBack()
	if string(f.b[4096:4101]) != "final" {
		t.Errorf("store before munmap lost: %q", f.b[4096:4101])
	}
	if n := before - pm.Used(); n != 3 {
		t.Errorf("%d pages released, want 3", n)
	}
	addr, _ = as.Mmap(0, 4096, mm.PROT_READ, mm.MAP_SHARED, nil, 0, o, "")
	b := make([]byte, 5)
	if err := as.CopyIn(addr, b); err != nil || string(b) != "host!" {
		t.Errorf("new mapping reads %q, %v", b, err)
	}
}

// Addresses must not change under a process when it forks.
func TestForkKeepsLayout(t *testing.T) {
	_, as := newAS(t)
	as.Randomize()
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	a, _ := as.FindFree(4096)
	b, _ := child.FindFree(4096)
	if a != b || as.TrampolineVA() != child.TrampolineVA() {
		t.Fatalf("layout changed: mmap %#x/%#x", a, b)
	}
}

// /proc/PID/smaps_rollup takes a process's mappings, then their pages: the
// process may end in between (Android's ActivityManager reads it of apps
// that it kills).
func TestPageStatsAfterRelease(t *testing.T) {
	_, as := newAS(t)
	const rw = mm.PROT_READ | mm.PROT_WRITE
	addr, err := as.Mmap(0, 4*4096, rw, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr, []byte("x")); err != nil {
		t.Fatal(err)
	}
	vmas := as.VMAs()
	if rss, _ := as.PageStats(addr, addr+4*4096); rss != 1 {
		t.Fatalf("rss %d, want 1", rss)
	}
	as.Release()
	for _, v := range vmas {
		if rss, shared := as.PageStats(v.Start, v.End); rss != 0 || shared != 0 {
			t.Fatalf("after Release: rss %d shared %d", rss, shared)
		}
	}
}

// An object nobody else owns goes away with its last mapping.
func TestSharedObjectLifetime(t *testing.T) {
	const size = 8 * 4096
	const rw, shared = mm.PROT_READ | mm.PROT_WRITE, mm.MAP_SHARED
	for _, c := range []struct {
		name string
		use  func(t *testing.T, as *mm.AddressSpace, addr uint64)
	}{
		{"munmap", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			as.Munmap(addr, size)
		}},
		{"munmap in pieces", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			as.Munmap(addr+2*4096, 4096) // leaves two
			as.Munmap(addr, 2*4096)
			check(t, as, addr+4*4096, "page 4")
			as.Munmap(addr, size)
		}},
		{"mprotect", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			if err := as.Mprotect(addr+4096, 2*4096, mm.PROT_READ); err != nil {
				t.Fatal(err)
			}
			as.Munmap(addr, 3*4096)
			check(t, as, addr+4*4096, "page 4")
			as.Munmap(addr, size)
		}},
		{"mremap", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			to, err := as.Mremap(addr, size, size, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			check(t, as, to+4*4096, "page 4")
			as.Munmap(to, size)
		}},
		{"mapped over", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			if _, err := as.Mmap(addr, size, rw, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS|mm.MAP_FIXED, nil, 0, nil, ""); err != nil {
				t.Fatal(err)
			}
			as.Munmap(addr, size)
		}},
		{"fork", func(t *testing.T, as *mm.AddressSpace, addr uint64) {
			child, err := as.Fork(2)
			if err != nil {
				t.Fatal(err)
			}
			as.Munmap(addr, size)
			as.ReleasePending()
			// Pages touched by nobody yet must still be the object's.
			if err := child.CopyOut(addr+6*4096, []byte("child")); err != nil {
				t.Fatal(err)
			}
			check(t, child, addr+4*4096, "page 4")
			child.Release()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pm, as := newAS(t)
			// Page table pages stay: let them be allocated first.
			warm, _ := as.Mmap(0, 2*size, rw, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS|mm.MAP_POPULATE, nil, 0, nil, "")
			as.Munmap(warm, 2*size)
			as.ReleasePending()
			before := pm.Used()
			o := mm.NewSharedObject(pm, nil)
			addr, err := as.Mmap(0, size, rw, shared, nil, 0, o, "")
			o.Release()
			if err != nil {
				t.Fatal(err)
			}
			if err := as.CopyOut(addr+4*4096, []byte("page 4")); err != nil {
				t.Fatal(err)
			}
			c.use(t, as, addr)
			as.ReleasePending()
			if n := pm.Used() - before; n != 0 {
				t.Errorf("%d pages leaked", n)
			}
		})
	}
}

func check(t *testing.T, as *mm.AddressSpace, va uint64, want string) {
	t.Helper()
	b := make([]byte, len(want))
	if err := as.CopyIn(va, b); err != nil || string(b) != want {
		t.Errorf("at %#x: %q, %v", va, b, err)
	}
}

// A restored address space holds its shared objects like the saved one did.
func TestImportShared(t *testing.T) {
	const size = 8 * 4096
	pm, as := newAS(t)
	o := mm.NewSharedObject(pm, nil)
	addr, err := as.Mmap(0, size, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_SHARED, nil, 0, o, "")
	if err != nil {
		t.Fatal(err)
	}
	o.Release()
	if err := as.CopyOut(addr+4*4096, []byte("page 4")); err != nil {
		t.Fatal(err)
	}
	before := pm.Used()
	img, err := as.Export(nil, func(*mm.SharedObject) (int, error) { return 1, nil })
	if err != nil {
		t.Fatal(err)
	}
	so, _, _ := o.Export()
	// The copy takes the place of as, on the same memory.
	c := mm.ImportShared(pm, so, nil, nil)
	re := mm.Import(pm, img, nil, nil, func(int) *mm.SharedObject { return c })
	c.Release()

	re.Munmap(addr, 2*4096) // the rest still needs the object
	re.ReleasePending()
	re.DiscardPages(addr+4*4096, 4096)
	re.ReleasePending()
	check(t, re, addr+4*4096, "page 4")
	re.Munmap(addr, size)
	re.ReleasePending()
	if n := before - pm.Used(); n != 1 {
		t.Errorf("%d pages released, want 1", n)
	}
}

func TestUsage(t *testing.T) {
	_, as := newAS(t)
	file := &memFile{b: make([]byte, 4*4096)}
	anon, err := as.Mmap(0, 8*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	pm2 := make([]byte, 5*4096)
	if err := as.CopyOut(anon, pm2); err != nil {
		t.Fatal(err)
	}
	if _, err := as.Mmap(0, 4*4096, mm.PROT_READ, mm.MAP_PRIVATE, file, 0, nil, ""); err != nil {
		t.Fatal(err)
	}
	want := func(what string, as *mm.AddressSpace, size, rss, peak int) {
		t.Helper()
		if u := as.Usage(); u.Size != size || u.RSS != rss || u.Peak != peak || u.Anon != rss || u.Data != min(size, 8) {
			t.Errorf("%s: %+v, want size %d rss %d peak %d", what, u, size, rss, peak)
		}
	}
	want("written", as, 12, 5, 5)
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	if err := child.CopyOut(anon, pm2[:4096]); err != nil { // a copy, not one more
		t.Fatal(err)
	}
	want("fork", child, 12, 5, 5)
	child.Release()
	as.DiscardPages(anon, 2*4096)
	want("discard", as, 12, 3, 5)
	if err := as.Munmap(anon+2*4096, 4096); err != nil {
		t.Fatal(err)
	}
	if u := as.Usage(); u.Size != 11 || u.RSS != 2 {
		t.Errorf("unmap: %+v", u)
	}
	n, err := as.Mremap(anon+3*4096, 5*4096, 20*4096, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if u := as.Usage(); u.Size != 26 || u.RSS != 2 {
		t.Errorf("mremap to %#x: %+v", n, u)
	}
	as.Release()
	if u := as.Usage(); u != (mm.Usage{Peak: 5}) {
		t.Errorf("released: %+v", u)
	}
}

func TestReadHook(t *testing.T) {
	_, as := newAS(t)
	read := 0
	as.SetReadHook(func(n int, d time.Duration) {
		read += n
		if d < 0 || d > time.Minute {
			t.Error("took", d)
		}
	})
	file := &memFile{b: make([]byte, 4*4096)}
	addr, err := as.Mmap(0, 4*4096, mm.PROT_READ, mm.MAP_PRIVATE, file, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 2*4096)
	for range 2 { // the second time the pages are there
		if err := as.CopyIn(addr, b); err != nil {
			t.Fatal(err)
		}
	}
	if read != 2*4096 {
		t.Errorf("private mapping: read %d bytes, want %d", read, 2*4096)
	}
	anon, err := as.Mmap(0, 4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(anon, b[:4096]); err != nil {
		t.Fatal(err)
	}
	if read != 2*4096 {
		t.Errorf("anonymous memory counted as file I/O: %d", read)
	}
}

// TestFaultNear: a guest's fault on sequentially written anonymous memory
// fills in the pages after it, and one on read-only file pages maps those
// around it; bacon's own accesses fill in nothing more.
func TestFaultNear(t *testing.T) {
	_, as := newAS(t)
	anon, err := as.Mmap(0, 32*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	fault := func(va uint64, write bool) {
		t.Helper()
		if r := as.HandleFault(va, write, false); r != mm.FaultHandled {
			t.Fatalf("fault at %#x: %v", va, r)
		}
	}
	fault(anon+10*4096, true)
	if u := as.Usage(); u.RSS != 1 {
		t.Fatalf("a lone write: rss %d, want 1", u.RSS)
	}
	fault(anon+11*4096, true) // after a present page: 7 more
	if u := as.Usage(); u.RSS != 9 {
		t.Fatalf("a run: rss %d, want 9", u.RSS)
	}
	fault(anon+9*4096, true) // before a present page: growing down
	if u := as.Usage(); u.RSS != 10+7 {
		t.Fatalf("growing down: rss %d, want 17", u.RSS)
	}
	fault(anon+31*4096, false) // a read: nothing more
	if u := as.Usage(); u.RSS != 18 {
		t.Fatalf("a read: rss %d, want 18", u.RSS)
	}
}

// A fault in a shared mapping maps the pages around it that the object has
// already, and allocates none.
func TestFaultNearShared(t *testing.T) {
	const size = 64 * 4096
	const rw = mm.PROT_READ | mm.PROT_WRITE
	pm, as := newAS(t)
	o := mm.NewSharedObject(pm, nil)
	defer o.Release()
	a, err := as.Mmap(0, size, rw, mm.MAP_SHARED, nil, 0, o, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 8; i++ { // pages 0-7 of the object
		if err := as.CopyOut(a+i*4096, []byte{byte(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	other2, err := mm.New(pm, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer other2.Release()
	// Mapped from page 4 of the object on, at an address aligned to the
	// window: the window holds pages 4-19, of which 4-7 are there.
	b, err := other2.Mmap(0x100_0000, size-4*4096, rw, mm.MAP_SHARED|mm.MAP_FIXED, nil, 4*4096, o, "")
	if err != nil {
		t.Fatal(err)
	}
	used := pm.Used()
	if r := other2.HandleFault(b+2*4096, false, false); r != mm.FaultHandled {
		t.Fatalf("fault: %v", r)
	}
	if u := other2.Usage(); u.RSS != 4 {
		t.Errorf("rss %d, want the 4 pages that are there", u.RSS)
	}
	if n := pm.Used() - used; n > 3 { // the page tables to it
		t.Errorf("%d pages allocated", n)
	}
	for i := uint64(0); i < 4; i++ {
		got := make([]byte, 1)
		other2.CopyIn(b+i*4096, got)
		if got[0] != byte(i+5) {
			t.Errorf("page %d: %d", i, got[0])
		}
	}
}

// Fork copies page tables a leaf table at a time: across tables, with
// private pages made copy on write and shared ones not, and every page
// given back after both ends.
func TestForkAcrossTables(t *testing.T) {
	const size = 1200 * 4096 // three leaf tables
	const rw = mm.PROT_READ | mm.PROT_WRITE
	pm, as := newAS(t)
	before := pm.Used()
	priv, err := as.Mmap(0x20_0000-100*4096, size, rw, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS|mm.MAP_FIXED|mm.MAP_POPULATE, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	o := mm.NewSharedObject(pm, nil)
	shr, err := as.Mmap(0, size, rw, mm.MAP_SHARED|mm.MAP_POPULATE, nil, 0, o, "")
	o.Release()
	if err != nil {
		t.Fatal(err)
	}
	for _, va := range []uint64{priv, priv + 600*4096, priv + size - 4096} {
		as.CopyOut(va, []byte("parent"))
	}
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := child.Usage().RSS, as.Usage().RSS; got != want {
		t.Errorf("child rss %d, parent %d", got, want)
	}
	for _, va := range []uint64{priv, priv + 600*4096, priv + size - 4096} {
		check(t, child, va, "parent")
		child.CopyOut(va, []byte("child!"))
		check(t, as, va, "parent")
	}
	child.CopyOut(shr+700*4096, []byte("shared"))
	check(t, as, shr+700*4096, "shared")
	child.Release()
	as.Munmap(priv, size)
	as.Munmap(shr, size)
	as.ReleasePending()
	// Page tables stay.
	if n := pm.Used() - before; n > 16 {
		t.Errorf("%d pages left", n)
	}
}

// TestUsageCached checks that what Usage keeps between calls (the walk of
// the page tables) never hides a change of the mappings or pages.
func TestUsageCached(t *testing.T) {
	_, as := newAS(t)
	defer as.Release()
	rw, anon := mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS
	a, err := as.Mmap(0, 4*4096, rw, anon, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if u := as.Usage(); u.Size != 4 || u.RSS != 0 {
		t.Fatalf("mapped: %+v", u)
	}
	as.Usage() // cached now
	if err := as.CopyOut(a, make([]byte, 2*4096)); err != nil {
		t.Fatal(err)
	}
	if u := as.Usage(); u.RSS != 2 || u.Anon != 2 {
		t.Fatalf("written: %+v, want rss 2 anon 2", u)
	}
	// A mapping next to it may merge with it: one VMA still, larger.
	if _, err := as.Mmap(a+4*4096, 4*4096, rw, anon|mm.MAP_FIXED, nil, 0, nil, ""); err != nil {
		t.Fatal(err)
	}
	if u := as.Usage(); u.Size != 8 || u.RSS != 2 {
		t.Fatalf("grown: %+v, want size 8 rss 2", u)
	}
}

// TestMmap32Bit: MAP_32BIT puts mappings in the second GiB, as x86-64 Linux
// does (ART keeps those addresses in 32 bits), a hint above it too.
func TestMmap32Bit(t *testing.T) {
	_, as := newAS(t)
	const rw, anon = mm.PROT_READ | mm.PROT_WRITE, mm.MAP_PRIVATE | mm.MAP_ANONYMOUS
	for _, hint := range []uint64{0, 0x7f00_0000_0000, 0x5000_0000} {
		addr, err := as.Mmap(hint, 0x4000, rw, anon|mm.MAP_32BIT, nil, 0, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if addr < 0x4000_0000 || addr+0x4000 > 0x8000_0000 {
			t.Errorf("hint %#x: mapped at %#x", hint, addr)
		}
		if hint == 0x5000_0000 && addr != hint {
			t.Errorf("a free hint below 2 GiB not taken: %#x", addr)
		}
	}
	if addr, err := as.Mmap(0, 0x4000, rw, anon, nil, 0, nil, ""); err != nil || addr < 0x1_0000_0000 {
		t.Errorf("without MAP_32BIT: %#x, %v", addr, err)
	}
}
