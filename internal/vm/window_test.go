package vm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/mm"
)

// Program memory moved into a window for the GPU: the window, and the host
// memory behind it, must go once the program unmaps it and the driver is done.
func TestWindowReleased(t *testing.T) {
	const size = 32 * pageSize
	m := newMem(t, 4096)
	m.setWindowHooks(
		func(uintptr, uint64, uint64, uint32) error { return nil },
		func(uint64, uint64) error { return nil }, 1<<36)
	as, err := mm.New(m, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, driverFirst := range []bool{false, true} {
		va, err := as.Mmap(0, size, mm.PROT_READ|mm.PROT_WRITE, mm.MAP_PRIVATE|mm.MAP_ANONYMOUS, nil, 0, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := as.CopyOut(va+3*pageSize, []byte("data")); err != nil { // the rest stays untouched
			t.Fatal(err)
		}
		h, err := AllocHost(size)
		if err != nil {
			t.Fatal(err)
		}
		freed := false
		w, err := m.AddWindow(h, size, true, func() { freed = true; FreeHost(h) })
		if err != nil {
			t.Fatal(err)
		}
		obj := mm.NewHostObject(m, w.PA, size/pageSize)
		err = as.ReplaceWithShared(va, size, obj)
		obj.Release()
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 4)
		if err := as.CopyIn(va+3*pageSize, b); err != nil || string(b) != "data" {
			t.Fatalf("%q, %v", b, err)
		}
		as.CopyOut(va+9*pageSize, []byte("new"))
		if s := w.bytes(w.PA+9*pageSize, 3); string(s) != "new" {
			t.Errorf("an untouched page is not in the window: %q", s)
		}
		unmap := func() { as.Munmap(va, size); as.ReleasePending() }
		drop := func() { m.PutWindow(w) }
		if driverFirst {
			unmap, drop = drop, unmap
		}
		unmap()
		if freed {
			t.Error("freed while in use")
		}
		drop()
		if !freed {
			t.Errorf("window leaked, %d references left", w.live.Load())
			m.windows.list = nil
		}
	}
	if n := len(m.windows.list); n != 0 {
		t.Errorf("%d windows left", n)
	}
}

// The host's memory goes away while the guest has the window: it gets other
// memory at the same place, and the window can still end as any other.
func TestWindowDetached(t *testing.T) {
	const size = 32 * pageSize
	m := newMem(t, 4096)
	var mapped uintptr
	m.setWindowHooks(
		func(h uintptr, _, _ uint64, _ uint32) error { mapped = h; return nil },
		func(uint64, uint64) error { mapped = 0; return nil }, 1<<36)
	h, err := AllocHost(size)
	if err != nil {
		t.Fatal(err)
	}
	freed := false
	w, err := m.AddWindow(h, size, true, func() { freed = true })
	if err != nil {
		t.Fatal(err)
	}
	copy(m.Bytes(w.PA+pageSize, 3), "old")
	if m.detached(w.PA) {
		t.Error("detached before it was")
	}
	m.DetachWindow(w)
	FreeHost(h)
	if mapped == 0 || mapped == h {
		t.Errorf("the guest has %#x mapped, the host's was %#x", mapped, h)
	}
	if !m.detached(w.PA + size - 1) {
		t.Error("an access that failed meanwhile is not repeated")
	}
	if b := m.Bytes(w.PA+pageSize, 3); b[0] != 0 {
		t.Errorf("the new memory has %q", b)
	}
	m.DetachWindow(w) // again: nothing
	for range size/pageSize + 1 {
		m.PutWindow(w)
	}
	if !freed || mapped != 0 {
		t.Errorf("freed %v, still mapped %#x", freed, mapped)
	}
	m.DetachWindow(w) // gone: nothing
	if mapped != 0 {
		t.Error("a window that is gone was mapped again")
	}
}
