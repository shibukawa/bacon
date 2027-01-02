package mm_test

import (
	"bytes"
	"testing"

	"github.com/shibukawa/bacon/internal/mm"
)

// Memory on the zero page (after a sweep) takes no memory of its own, reads
// zeros, and a write gives the page its own copy, in this process and after
// a fork, without touching the zero page.
func TestZeroPage(t *testing.T) {
	pm, as := newAS(t)
	const n = 64
	addr, err := as.Mmap(0, n*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr, make([]byte, n*4096)); err != nil {
		t.Fatal(err)
	}
	zero := func(pa uint64) bool { return bytes.Equal(pm.Page(pa), make([]byte, 4096)) }
	as.DropZero(as.ProtectZero(zero), zero)
	as.ReleasePending()
	used := pm.Used()
	b := make([]byte, 4096)
	for i := 1; i < n; i++ {
		if err := as.CopyIn(addr+uint64(i)*4096, b); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, make([]byte, 4096)) {
			t.Fatalf("page %d is not zero", i)
		}
	}
	if d := pm.Used() - used; d != 0 {
		t.Errorf("reading %d pages took %d pages", n-1, d)
	}
	msg := []byte("written")
	if err := as.CopyOut(addr+5*4096, msg); err != nil {
		t.Fatal(err)
	}
	if d := pm.Used() - used; d != 1 {
		t.Errorf("a write took %d pages, want 1", d)
	}
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	if err := child.CopyOut(addr+6*4096, msg); err != nil {
		t.Fatal(err)
	}
	for _, a := range []*mm.AddressSpace{as, child} {
		for _, i := range []int{4, 7} {
			a.CopyIn(addr+uint64(i)*4096, b)
			if !bytes.Equal(b, make([]byte, 4096)) {
				t.Fatalf("page %d is not zero after writes", i)
			}
		}
	}
	as.CopyIn(addr+6*4096, b[:len(msg)])
	if bytes.Equal(b[:len(msg)], msg) {
		t.Error("the child's write shows in the parent")
	}
	// mprotect to writable keeps it shared: a write still copies.
	if err := as.Mprotect(addr, n*4096, mm.PROT_READ); err != nil {
		t.Fatal(err)
	}
	if err := as.Mprotect(addr, n*4096, mm.PROT_READ|mm.PROT_WRITE); err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr+8*4096, msg); err != nil {
		t.Fatal(err)
	}
	as.CopyIn(addr+9*4096, b)
	if !bytes.Equal(b, make([]byte, 4096)) {
		t.Fatal("a write after mprotect changed the zero page")
	}
	if err := as.Munmap(addr, n*4096); err != nil {
		t.Fatal(err)
	}
	as.ReleasePending()
}

// The zero sweep frees the written pages that hold zeros (and no others),
// which read zeros after and can be written again; a page written between
// the two steps is kept.
func TestZeroSweep(t *testing.T) {
	pm, as := newAS(t)
	const n = 16
	addr, err := as.Mmap(0, n*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		b := make([]byte, 4096)
		if i%2 == 1 {
			b[4095] = byte(i)
		}
		if err := as.CopyOut(addr+uint64(i)*4096, b); err != nil {
			t.Fatal(err)
		}
	}
	zero := func(pa uint64) bool { return bytes.Equal(pm.Page(pa), make([]byte, 4096)) }
	pm.ZeroPage() // made on first use
	used := pm.Used()
	cand := as.ProtectZero(zero)
	if len(cand) != n {
		t.Fatalf("%d candidates, want %d", len(cand)/2, n/2)
	}
	if got := as.DropZero(cand, zero); got != n/2 {
		t.Errorf("dropped %d, want %d", got, n/2)
	}
	as.ReleasePending()
	if d := used - pm.Used(); d != n/2 {
		t.Errorf("freed %d pages, want %d", d, n/2)
	}
	// A page written between the steps (as a vCPU would after the fault
	// that made it writable again) stays.
	if err := as.CopyOut(addr+2*4096+100, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr+10*4096, make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	cand = as.ProtectZero(zero)
	if len(cand) != 2 || cand[0] != addr+10*4096 {
		t.Fatalf("candidates %x, want page 10 alone", cand)
	}
	if err := as.CopyOut(addr+10*4096+200, []byte{2}); err != nil {
		t.Fatal(err)
	}
	if got := as.DropZero(cand, zero); got != 0 {
		t.Errorf("dropped %d written pages", got)
	}
	b := make([]byte, 4096)
	for i := range n {
		as.CopyIn(addr+uint64(i)*4096, b)
		want := make([]byte, 4096)
		switch {
		case i == 2:
			want[100] = 1
		case i == 10:
			want[200] = 2
		case i%2 == 1:
			want[4095] = byte(i)
		}
		if !bytes.Equal(b, want) {
			t.Fatalf("page %d changed", i)
		}
	}
	if err := as.CopyOut(addr+4*4096, []byte("again")); err != nil {
		t.Fatal(err)
	}
	as.CopyIn(addr+6*4096, b)
	if !bytes.Equal(b, make([]byte, 4096)) {
		t.Fatal("a write after the sweep changed the zero page")
	}
	// Nothing is left to sweep but what is not zero.
	if c := as.ProtectZero(zero); len(c) != 0 {
		t.Errorf("second sweep found %d pages", len(c)/2)
	}
}

// Zero pages that a fork shares (copy on write) are swept in each address
// space, and freed when the last lets go.
func TestZeroSweepFork(t *testing.T) {
	pm, as := newAS(t)
	const n = 8
	addr, err := as.Mmap(0, n*4096, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(addr, make([]byte, n*4096)); err != nil {
		t.Fatal(err)
	}
	child, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Release()
	zero := func(pa uint64) bool { return bytes.Equal(pm.Page(pa), make([]byte, 4096)) }
	pm.ZeroPage()
	used := pm.Used()
	if got := as.DropZero(as.ProtectZero(zero), zero); got != n {
		t.Errorf("parent dropped %d, want %d", got, n)
	}
	as.ReleasePending()
	if d := used - pm.Used(); d != 0 {
		t.Errorf("freed %d pages the child still maps", d)
	}
	if got := child.DropZero(child.ProtectZero(zero), zero); got != n {
		t.Errorf("child dropped %d, want %d", got, n)
	}
	child.ReleasePending()
	if d := used - pm.Used(); d != n {
		t.Errorf("freed %d pages, want %d", d, n)
	}
	if err := child.CopyOut(addr+4096, []byte("child")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4096)
	as.CopyIn(addr+4096, b)
	if !bytes.Equal(b, make([]byte, 4096)) {
		t.Fatal("the child's write shows in the parent")
	}
}
