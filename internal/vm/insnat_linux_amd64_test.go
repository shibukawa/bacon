package vm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/amd64"
	"github.com/shibukawa/bacon/internal/pcache"
)

// TestInsnAtShared: the CPUID that faulted is found in RAM and in a page of
// the shared page cache, where the code of images is. Guests got a SIGSEGV
// for it there, on CPUs that can make CPUID fault only (most Intel ones).
func TestInsnAtShared(t *testing.T) {
	c, err := pcache.Open(t.TempDir(), 8<<20)
	if err != nil {
		t.Skip(err)
	}
	defer c.Release()
	m := newMem(t, 4096)
	m.attachShared(c, 1<<48, func(uintptr, uint64, uint64, uint32) error { return nil })
	code := []byte{0x90, 0x0F, 0xA2} // nop; cpuid
	shared, ok := m.SharedGet(pcache.Key{Layer: 1, N: pcache.PageSize}, func(b []byte) { copy(b, code) })
	if !ok {
		t.Fatal("no page from the shared cache")
	}
	ram, err := m.AllocPage()
	if err != nil {
		t.Fatal(err)
	}
	copy(m.Page(ram), code)
	tables, err := amd64.New(m, false)
	if err != nil {
		t.Fatal(err)
	}
	for va, pa := range map[uint64]uint64{0x400000: shared, 0x500000: ram} {
		if err := tables.Map(va, pa, amd64.ProtRead|amd64.ProtExec, 0); err != nil {
			t.Fatal(err)
		}
		if !insnAt(m, tables.Root, va+1, 0x0F, 0xA2) {
			t.Errorf("CPUID at %#x (PA %#x) not found", va+1, pa)
		}
		if insnAt(m, tables.Root, va, 0x0F, 0xA2) {
			t.Errorf("CPUID found at %#x, where a NOP is", va)
		}
	}
}
