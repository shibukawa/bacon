package vfs

import (
	"sync"
	"testing"
)

// The size of a file of the writable layer is kept once known, and follows
// writes, truncation and holes.
func TestPrivateSize(t *testing.T) {
	d, err := NewFS(t.TempDir()).newData()
	if err != nil {
		t.Fatal(err)
	}
	h := d.(*HostData)
	if n := h.Size(); n != 0 {
		t.Fatalf("new: %d", n)
	}
	h.WriteAt(make([]byte, 100), 4000)
	if n := h.Size(); n != 4100 {
		t.Fatalf("after a write: %d", n)
	}
	h.WriteAt([]byte("x"), 10) // inside: no change
	if n := h.Size(); n != 4100 {
		t.Fatalf("after a write inside: %d", n)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() { h.WriteAt(make([]byte, 512), int64(i)*8192) })
	}
	wg.Wait()
	if n := h.Size(); n != 7*8192+512 {
		t.Fatalf("after writes together: %d", n)
	}
	if err := h.Truncate(50); err != nil {
		t.Fatal(err)
	}
	if n := h.Size(); n != 50 {
		t.Fatalf("after truncate: %d", n)
	}
	if err := h.Zero(0, 8192); err == nil {
		if n := h.Size(); n != 50 {
			t.Fatalf("after a hole: %d", n)
		}
	}
	fi, err := h.f.Stat()
	if err != nil || fi.Size() != h.Size() {
		t.Fatalf("host %d, kept %d (%v)", fi.Size(), h.Size(), err)
	}
}
