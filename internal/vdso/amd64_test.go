//go:build amd64

package vdso

import (
	"bytes"
	"debug/elf"
	"os"
	"testing"
)

// TestBuildAMD64 checks the x86-64 vDSO as a dynamic linker sees it: its
// symbols with their version, and the code at each of them.
func TestBuildAMD64(t *testing.T) {
	img, err := BuildAMD64()
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("BACON_VDSO_OUT"); out != "" {
		os.WriteFile(out, img.Bytes, 0o644) // for objdump
	}
	f, err := elf.NewFile(bytes.NewReader(img.Bytes))
	if err != nil {
		t.Fatal(err)
	}
	if f.Machine != elf.EM_X86_64 || f.Type != elf.ET_DYN {
		t.Errorf("machine %v, type %v", f.Machine, f.Type)
	}
	syms, err := f.DynamicSymbols()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]elf.Symbol{}
	for _, s := range syms {
		got[s.Name] = s
	}
	for _, name := range []string{"__vdso_clock_gettime", "__vdso_gettimeofday", "__vdso_time", "__vdso_clock_getres", "__vdso_getcpu", "clock_gettime", RtSigreturnAMD64} {
		s, ok := got[name]
		if !ok {
			t.Errorf("no %s", name)
			continue
		}
		if s.Version != "LINUX_2.6" || elf.ST_TYPE(s.Info) != elf.STT_FUNC || s.Size == 0 {
			t.Errorf("%s: version %q, info %#x, size %d", name, s.Version, s.Info, s.Size)
		}
		if img.Syms[name] != int(s.Value) {
			t.Errorf("%s at %#x, Syms says %#x", name, s.Value, img.Syms[name])
		}
	}
	// The trampoline is "mov eax, 15; syscall".
	at := img.Syms[RtSigreturnAMD64]
	if want := []byte{0xB8, 15, 0, 0, 0, 0x0F, 0x05}; !bytes.Equal(img.Bytes[at:at+7], want) {
		t.Errorf("rt_sigreturn: % x", img.Bytes[at:at+7])
	}
}
