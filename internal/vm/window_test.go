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
