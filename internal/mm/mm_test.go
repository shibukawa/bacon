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
