package mm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/pt"
	"github.com/shibukawa/bacon/internal/vm"
)

// TestReclaimCOW: when a forked child is released, the parent's pages that
// the fork made read-only and that are its alone again become writable,
// without a fault; those still shared (with a second child) stay as they are.
func TestReclaimCOW(t *testing.T) {
	pm, err := vm.NewPhysMem(0x4000_0000, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pm.Close)
	as, err := New(pm, 1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := as.Mmap(0, 2*PageSize, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS, nil, 0, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := as.CopyOut(a, make([]byte, 2*PageSize)); err != nil {
		t.Fatal(err)
	}
	writable := func(va uint64) bool {
		as.mu.Lock()
		defer as.mu.Unlock()
		return pt.Writable(as.tables.Lookup(va))
	}
	c1, err := as.Fork(2)
	if err != nil {
		t.Fatal(err)
	}
	if writable(a) || writable(a+PageSize) {
		t.Fatal("writable after fork")
	}
	if err := c1.CopyOut(a+PageSize, []byte{1}); err != nil { // the child's own copy
		t.Fatal(err)
	}
	c2, err := as.Fork(3)
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.CopyOut(a+PageSize, []byte{2}); err != nil { // so is this
		t.Fatal(err)
	}
	c2.ReleasePending()
	gen := as.TLBGen.Load()
	c1.Release()
	if writable(a) {
		t.Error("page 0 is still shared with the second child")
	}
	if !writable(a + PageSize) {
		t.Error("page 1 is the parent's alone after the first child")
	}
	if as.TLBGen.Load() == gen {
		t.Error("no flush requested")
	}
	c2.Release()
	if !writable(a) {
		t.Error("page 0 is the parent's alone after both")
	}
}
