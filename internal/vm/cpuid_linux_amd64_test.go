package vm

import (
	"testing"

	"github.com/shibukawa/bacon/internal/kvm"
)

// TestVectorCPUID checks a CPU that has everything, unlike most that run the
// tests.
func TestVectorCPUID(t *testing.T) {
	const all = ^uint32(0)
	in := []kvm.CPUIDEntry{
		{Function: 1, EAX: all, EBX: all, ECX: all, EDX: all},
		{Function: 7, EAX: 1, EBX: all, ECX: all, EDX: all},
		{Function: 7, Index: 1, EAX: all, EBX: all, ECX: all, EDX: all},
		{Function: 0xD, EAX: 0x602E7, EBX: 11008, ECX: 11008},
		{Function: 0xD, Index: 1, EAX: 0x1F, EBX: 11008},
		{Function: 0xD, Index: 2, EAX: 256, EBX: 576},
		{Function: 0xD, Index: 5, EAX: 64, EBX: 1088},
		{Function: 0x1D}, {Function: 0x24},
	}
	for _, want := range []bool{true, false} {
		got, avx := vectorCPUID(in, want)
		if avx != want {
			t.Errorf("want %v: AVX = %v", want, avx)
		}
		n := 0
		for _, e := range got {
			switch {
			case e.Function == 1:
				if (e.ECX>>28&1 != 0) != want || e.ECX>>20&1 == 0 {
					t.Errorf("want %v: leaf 1 ecx=%#x", want, e.ECX)
				}
			case e.Function == 7 && e.Index == 0:
				if (e.EBX>>5&1 != 0) != want || e.EBX>>16&1 != 0 || e.EBX>>8&1 == 0 {
					t.Errorf("want %v: leaf 7 ebx=%#x", want, e.EBX)
				}
			case e.Function == 0xD && e.Index == 0:
				if e.EAX != 7 || e.ECX != XsaveSize {
					t.Errorf("want %v: leaf 0xD eax=%#x ecx=%d", want, e.EAX, e.ECX)
				}
			}
			if e.Function == 0xD {
				n++
			}
			if e.Function == 0x1D || e.Function == 0x24 {
				t.Errorf("leaf %#x is left", e.Function)
			}
		}
		if n != map[bool]int{true: 3}[want] {
			t.Errorf("want %v: %d XSAVE leaves", want, n)
		}
	}
	if in[0].ECX != all {
		t.Error("the input was changed")
	}
	if _, avx := vectorCPUID([]kvm.CPUIDEntry{{Function: 0xD, EAX: 3}}, true); avx {
		t.Error("AVX on a CPU without it")
	}
}
