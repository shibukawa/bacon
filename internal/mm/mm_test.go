package mm_test

import (
	"bytes"
	"testing"

	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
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
	o.SetWriter(f)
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
