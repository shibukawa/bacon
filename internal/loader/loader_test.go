//go:build windows

package loader_test

import (
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/shibukawa/tct/internal/loader"
	"github.com/shibukawa/tct/internal/mm"
	"github.com/shibukawa/tct/internal/vm"
)

// TestLoadStatic builds a static Linux binary for the host architecture,
// loads it into a guest address space and checks the initial process state.
// It needs no hypervisor, so it also runs for GOARCH=amd64 under emulation.
func TestLoadStatic(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "hello")
	cmd := exec.Command("go", "build", "-o", exe, ".")
	cmd.Dir = filepath.Join("..", "..", "testdata", "hello")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot build test binary: %v\n%s", err, out)
	}
	f, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ef, err := elf.NewFile(f)
	if err != nil {
		t.Fatal(err)
	}

	pm, err := vm.NewPhysMem(vm.RAMBase, 256<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer pm.Close()
	as, err := mm.New(pm, 1)
	if err != nil {
		t.Fatal(err)
	}
	img, err := loader.Load(as, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if img.Entry != ef.Entry {
		t.Fatalf("entry %#x, want %#x", img.Entry, ef.Entry)
	}
	// The first bytes at the entry point must match the file.
	text := ef.Section(".text")
	want := make([]byte, 16)
	text.ReadAt(want, int64(ef.Entry-text.Addr))
	got := make([]byte, 16)
	if err := as.CopyIn(img.Entry, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("code at entry differs: %x vs %x", got, want)
	}

	top, err := as.SetupStack()
	if err != nil {
		t.Fatal(err)
	}
	sp, err := loader.BuildStack(as, top, img, []string{"/hello", "x"}, []string{"A=1"}, loader.StackOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if sp%16 != 0 {
		t.Fatalf("stack %#x not 16-byte aligned", sp)
	}
	var w [8]byte
	as.CopyIn(sp, w[:])
	if argc := binary.LittleEndian.Uint64(w[:]); argc != 2 {
		t.Fatalf("argc %d", argc)
	}
	as.CopyIn(sp+8, w[:])
	arg0, err := as.CopyInString(binary.LittleEndian.Uint64(w[:]), 64)
	if err != nil || arg0 != "/hello" {
		t.Fatalf("argv[0] %q %v", arg0, err)
	}
	// Walk auxv for AT_PLATFORM.
	p := sp + 8*(1+2+1+1+1)
	plat := ""
	for i := 0; i < 64; i++ {
		var kv [16]byte
		as.CopyIn(p+uint64(16*i), kv[:])
		k, v := binary.LittleEndian.Uint64(kv[:]), binary.LittleEndian.Uint64(kv[8:])
		if k == 0 {
			break
		}
		if k == loader.AT_PLATFORM {
			plat, _ = as.CopyInString(v, 32)
		}
	}
	wantPlat := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[runtime.GOARCH]
	if plat != wantPlat {
		t.Fatalf("AT_PLATFORM %q, want %q", plat, wantPlat)
	}
	t.Logf("%s: entry=%#x sp=%#x platform=%s", runtime.GOARCH, img.Entry, sp, plat)
}
