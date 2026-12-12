package vdso

import (
	"bytes"
	"debug/elf"
	"testing"
)

func TestBuildARM64(t *testing.T) {
	img, err := BuildARM64()
	if err != nil {
		t.Fatal(err)
	}
	if len(img.Bytes) != PageSize {
		t.Fatalf("image is %d bytes", len(img.Bytes))
	}
	f, err := elf.NewFile(bytes.NewReader(img.Bytes))
	if err != nil {
		t.Fatal(err)
	}
	if f.Type != elf.ET_DYN || f.Machine != elf.EM_AARCH64 {
		t.Fatalf("type %v machine %v", f.Type, f.Machine)
	}
	syms, err := f.DynamicSymbols()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"__kernel_clock_gettime": true, "__kernel_gettimeofday": true, "__kernel_clock_getres": true, "__kernel_rt_sigreturn": true}
	for _, s := range syms {
		if !want[s.Name] {
			t.Errorf("unexpected symbol %q", s.Name)
			continue
		}
		delete(want, s.Name)
		if s.Version != "LINUX_2.6.39" {
			t.Errorf("%s: version %q", s.Name, s.Version)
		}
		if elf.ST_TYPE(s.Info) != elf.STT_FUNC || elf.ST_BIND(s.Info) != elf.STB_GLOBAL || s.Section == elf.SHN_UNDEF {
			t.Errorf("%s: info %#x section %v", s.Name, s.Info, s.Section)
		}
		if int(s.Value) != img.Syms[s.Name] || s.Value%16 != 0 {
			t.Errorf("%s at %#x, want %#x", s.Name, s.Value, img.Syms[s.Name])
		}
	}
	for n := range want {
		t.Errorf("missing %s", n)
	}
	if soname, _ := f.DynString(elf.DT_SONAME); len(soname) != 1 || soname[0] != "linux-vdso.so.1" {
		t.Errorf("soname %v", soname)
	}
	// The SysV hash table must find every symbol.
	hash, _ := f.Section(".hash").Data()
	le := func(i int) uint32 {
		return uint32(hash[4*i]) | uint32(hash[4*i+1])<<8 | uint32(hash[4*i+2])<<16 | uint32(hash[4*i+3])<<24
	}
	nbucket := le(0)
	for i, s := range syms {
		found := false
		for j := le(2 + int(elfHash(s.Name)%nbucket)); j != 0; j = le(2 + int(nbucket) + int(j)) {
			if int(j) == i+1 {
				found = true
			}
		}
		if !found {
			t.Errorf("%s not reachable through .hash", s.Name)
		}
	}
}

func TestElfHash(t *testing.T) {
	// Values from the System V ABI reference implementation.
	for s, h := range map[string]uint32{"": 0, "printf": 0x077905a6, "exit": 0x0006cf04, "LINUX_2.6.39": 0x075fcb89} {
		if got := elfHash(s); got != h {
			t.Errorf("elfHash(%q) = %#x, want %#x", s, got, h)
		}
	}
}
