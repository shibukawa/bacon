//go:build windows

package vm_test

import (
	"bytes"
	"testing"

	"github.com/shibukawa/tct/internal/vm"
	"github.com/shibukawa/tct/internal/whptest"
)

// TestSaveLoad saves one machine's RAM, closes it (one partition with
// mapped memory per process) and loads it into a new one.
func TestSaveLoad(t *testing.T) {
	whptest.Need(t)
	cfg := vm.Config{RAM: 256 << 20, VCPU: 2}
	src, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var pas []uint64
	for i := 0; i < 3000; i++ { // a few commit chunks
		pa, err := src.Mem.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		src.Mem.Page(pa)[0] = byte(i)
		pas = append(pas, pa)
	}
	src.Mem.Ref(pas[5])
	src.Mem.FreePage(pas[10])
	var buf bytes.Buffer
	img, err := src.Mem.Save(&buf)
	if err != nil {
		t.Fatal(err)
	}
	used := src.Mem.Used()
	src.Close()

	dst, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.Load(&buf, img); err != nil {
		t.Fatal(err)
	}
	for i, pa := range pas {
		if i != 10 && dst.Mem.Page(pa)[0] != byte(i) {
			t.Fatalf("page %d differs", i)
		}
	}
	if n := dst.Mem.RefCount(pas[5]); n != 2 {
		t.Fatalf("refcount %d, want 2", n)
	}
	if dst.Mem.Used() != used {
		t.Fatalf("used %d, want %d", dst.Mem.Used(), used)
	}
	if pa, _ := dst.Mem.AllocPage(); pa != pas[10] {
		t.Fatalf("free page %#x not reused (got %#x)", pas[10], pa)
	}
}
