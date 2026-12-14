package vm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/pcache"
)

// The shared pages stay near RAM however large the address space is said to
// be, and the host windows do not overlap them.
func TestSharedAboveRAM(t *testing.T) {
	c, err := pcache.Open(t.TempDir(), 8<<20)
	if err != nil {
		t.Skip(err)
	}
	defer c.Release()
	nop := func(uintptr, uint64, uint64, uint32) error { return nil }
	m := newMem(t, 4096)
	m.attachShared(c, 1<<48, nop)
	m.setWindowHooks(nop, func(uint64, uint64) error { return nil }, 1<<48)
	s := m.shared
	if s == nil {
		t.Fatal("not attached")
	}
	end := m.Base + m.Size
	if s.base < end || s.base-end > 1<<30 {
		t.Errorf("shared pages at %#x, RAM ends at %#x", s.base, end)
	}
	if next := m.windows.next; next < s.base+s.size {
		t.Errorf("windows from %#x, shared pages end at %#x", next, s.base+s.size)
	}

	small := newMem(t, 4096)
	small.attachShared(c, small.Base+small.Size+1<<30, nop)
	if small.shared != nil {
		t.Error("attached without room")
	}
}
