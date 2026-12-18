package vm_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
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
	src.Mem.FreePage(pas[1500]) // in a chunk that the new machine gets for the load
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
		if i != 10 && i != 1500 && dst.Mem.Page(pa)[0] != byte(i) {
			t.Fatalf("page %d differs", i)
		}
	}
	if n := dst.Mem.RefCount(pas[5]); n != 2 {
		t.Fatalf("refcount %d, want 2", n)
	}
	if dst.Mem.Used() != used {
		t.Fatalf("used %d, want %d", dst.Mem.Used(), used)
	}
	for _, i := range []int{10, 1500} {
		if pa, _ := dst.Mem.AllocPage(); pa != pas[i] {
			t.Fatalf("free page %#x not reused (got %#x)", pas[i], pa)
		} else if dst.Mem.Page(pa)[0] != 0 {
			t.Fatalf("reused page %d still holds what was saved", i)
		}
	}
}

// TestSaveLoadFile saves RAM into a file and loads it from there: chunks are
// mapped where the system can, and what the copy writes stays its own.
func TestSaveLoadFile(t *testing.T) {
	whptest.Need(t)
	cfg := vm.Config{RAM: 256 << 20, VCPU: 2}
	src, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var pas []uint64
	for i := 0; i < 3000; i++ {
		pa, err := src.Mem.AllocPage()
		if err != nil {
			t.Fatal(err)
		}
		src.Mem.Page(pa)[0] = byte(i)
		pas = append(pas, pa)
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "mem"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.Write(make([]byte, vm.SaveAlign)) // as if after a header
	img, err := src.Mem.Save(f)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat()
	n := fi.Size() - vm.SaveAlign
	src.Close()

	dst, err := vm.NewMachine(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	before := vm.FilesMapped()
	if _, err := dst.Load(io.NewSectionReader(f, vm.SaveAlign, n), img); err != nil {
		t.Fatal(err)
	}
	mapped := vm.FilesMapped() - before
	t.Logf("%d chunks mapped from the file", mapped)
	// The stub backend shares guest RAM with other processes, which a
	// private mapping of the file would not be.
	if (runtime.GOOS == "darwin" || runtime.GOOS == "windows") && os.Getenv("BACON_BACKEND") != "stub" && mapped == 0 {
		t.Error("no chunk was mapped")
	}
	for i, pa := range pas {
		if dst.Mem.Page(pa)[0] != byte(i) {
			t.Fatalf("page %d differs", i)
		}
	}
	saved := make([]byte, n)
	f.ReadAt(saved, vm.SaveAlign)
	for _, pa := range pas {
		dst.Mem.Page(pa)[0] ^= 0xff
	}
	again := make([]byte, n)
	f.ReadAt(again, vm.SaveAlign)
	if !bytes.Equal(saved, again) {
		t.Error("writes to the loaded memory changed the file")
	}
	// As container.Restore does: the file goes while it is mapped.
	f.Close()
	if err := os.Remove(f.Name()); err != nil {
		t.Errorf("remove the mapped file: %v", err)
	}
	if _, err := os.Stat(f.Name()); err == nil {
		t.Error("the mapped file is still there")
	}
	for i, pa := range pas {
		if dst.Mem.Page(pa)[0] != byte(i)^0xff {
			t.Fatalf("page %d lost after the file was removed", i)
		}
	}
}
