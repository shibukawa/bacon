//go:build amd64 && (windows || linux)

package vm_test

import (
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// snippets runs pieces of user code on one vCPU.
type snippets struct {
	t  *testing.T
	v  *vm.VCPU
	as *mm.AddressSpace
}

func newSnippets(t *testing.T, noAVX bool) (*snippets, *vm.Machine) {
	t.Helper()
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 2, NoAVX: noAVX})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(codeBase, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Release)
	v.Fetch = as.CopyIn
	return &snippets{t, v, as}, m
}

// run executes code with the registers r, and then reads them back. It
// reports whether the code got to its end, as opposed to an illegal
// instruction.
func (s *snippets) run(r *vm.Regs, code ...byte) bool {
	s.t.Helper()
	if err := s.as.Poke(codeBase, append(code, 0x0F, 0x05)); err != nil { // syscall
		s.t.Fatal(err)
	}
	if err := s.v.SetRoot(s.as.TTBR0()); err != nil {
		s.t.Fatal(err)
	}
	r.RIP = codeBase
	if err := s.v.SetRegs(r); err != nil {
		s.t.Fatal(err)
	}
	for {
		var tr vm.Trap
		if err := s.v.Run(true, &tr); err != nil {
			s.t.Fatal(err)
		}
		switch tr.Kind {
		case vm.TrapPageFault:
			if res := s.as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				s.t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			if err := s.v.Resume(&tr); err != nil {
				s.t.Fatal(err)
			}
		case vm.TrapSyscall, vm.TrapIllegal:
			if err := s.v.GetRegs(r); err != nil {
				s.t.Fatal(err)
			}
			return tr.Kind == vm.TrapSyscall
		default:
			s.t.Fatalf("unexpected trap %d (%s)", tr.Kind, tr.Info())
		}
	}
}

// cpuid returns eax, ebx, ecx, edx.
func (s *snippets) cpuid(leaf, sub uint32) (o [4]uint32) {
	s.t.Helper()
	r := vm.NewUserRegs(codeBase, 0)
	r.GPR[vm.RAX], r.GPR[vm.RCX] = uint64(leaf), uint64(sub)
	if !s.run(&r, 0x0F, 0xA2, 0x89, 0xCE) { // cpuid; mov esi, ecx (SYSCALL changes RCX)
		s.t.Fatal("CPUID faulted")
	}
	for i, g := range []int{vm.RAX, vm.RBX, vm.RSI, vm.RDX} {
		o[i] = uint32(r.GPR[g])
	}
	return o
}

const (
	eax = iota
	ebx
	ecx
	edx
)

// TestX64CPUIDTellsTheTruth checks that the guest can execute the vector
// extensions that CPUID offers. Programs such as llama.cpp look at the
// feature bits only, not at OSXSAVE and XCR0.
func TestX64CPUIDTellsTheTruth(t *testing.T) {
	features := []struct {
		name      string
		leaf, sub uint32
		reg, bit  int
		needAVX   bool
		code      []byte // nil: never offered, as bacon does not save its registers
	}{
		{"AVX", 1, 0, ecx, 28, true, []byte{0xC5, 0xFC, 0x58, 0xC1}},                    // vaddps ymm
		{"F16C", 1, 0, ecx, 29, true, []byte{0xC4, 0xE2, 0x7D, 0x13, 0xC1}},             // vcvtph2ps ymm
		{"FMA", 1, 0, ecx, 12, true, []byte{0xC4, 0xE2, 0x75, 0xB8, 0xC2}},              // vfmadd231ps ymm
		{"AVX2", 7, 0, ebx, 5, true, []byte{0xC5, 0xFD, 0xFE, 0xC1}},                    // vpaddd ymm
		{"BMI1", 7, 0, ebx, 3, false, []byte{0xC4, 0xE2, 0x70, 0xF2, 0xC2}},             // andn
		{"BMI2", 7, 0, ebx, 8, false, []byte{0xC4, 0xE2, 0x68, 0xF5, 0xC1}},             // bzhi
		{"VAES", 7, 0, ecx, 9, true, []byte{0xC4, 0xE2, 0x75, 0xDC, 0xC2}},              // vaesenc ymm
		{"VPCLMULQDQ", 7, 0, ecx, 10, true, []byte{0xC4, 0xE3, 0x75, 0x44, 0xC2, 0x00}}, // vpclmulqdq ymm
		{"AVX-VNNI", 7, 1, eax, 4, true, []byte{0xC4, 0xE2, 0x75, 0x50, 0xC2}},          // vpdpbusd ymm
		{"MPX", 7, 0, ebx, 14, true, nil},
		{"AVX512F", 7, 0, ebx, 16, true, nil},
		{"AVX512DQ", 7, 0, ebx, 17, true, nil},
		{"AVX512IFMA", 7, 0, ebx, 21, true, nil},
		{"AVX512CD", 7, 0, ebx, 28, true, nil},
		{"AVX512BW", 7, 0, ebx, 30, true, nil},
		{"AVX512VL", 7, 0, ebx, 31, true, nil},
		{"AVX512VBMI", 7, 0, ecx, 1, true, nil},
		{"AVX512VBMI2", 7, 0, ecx, 6, true, nil},
		{"AVX512VNNI", 7, 0, ecx, 11, true, nil},
		{"AVX512BITALG", 7, 0, ecx, 12, true, nil},
		{"AVX512VPOPCNTDQ", 7, 0, ecx, 14, true, nil},
		{"AVX512VP2INTERSECT", 7, 0, edx, 8, true, nil},
		{"AMX-BF16", 7, 0, edx, 22, true, nil},
		{"AVX512FP16", 7, 0, edx, 23, true, nil},
		{"AMX-TILE", 7, 0, edx, 24, true, nil},
		{"AMX-INT8", 7, 0, edx, 25, true, nil},
		{"AVX512BF16", 7, 1, eax, 5, true, nil},
		{"AMX-FP16", 7, 1, eax, 21, true, nil},
		{"AVX10", 7, 1, edx, 19, true, nil},
		{"APX", 7, 1, edx, 21, true, nil},
	}
	for _, noAVX := range []bool{false, true} {
		name := "default"
		if noAVX {
			name = "NoAVX"
		}
		t.Run(name, func(t *testing.T) {
			s, m := newSnippets(t, noAVX)
			if !vm.CPUIDAnswered(m) {
				t.Skip("CPUID runs on the host and cannot be changed (no CPUID faulting, or ptrace)")
			}
			// A stub without KVM has the host's XCR0, and XSAVE leaves
			// that say so.
			ownXCR0 := m.Backend() != "systrap"
			if noAVX && m.HasAVX() {
				t.Fatal("NoAVX has no effect")
			}
			leaf1 := s.cpuid(1, 0)
			if got := leaf1[ecx]>>27&1 != 0; got != m.HasAVX() {
				t.Errorf("OSXSAVE = %v, HasAVX = %v", got, m.HasAVX())
			}
			if got := leaf1[ecx]>>28&1 != 0; got != m.HasAVX() {
				t.Errorf("CPUID offers AVX: %v, HasAVX = %v", got, m.HasAVX())
			}
			r := vm.NewUserRegs(codeBase, 0)
			if ok := s.run(&r, 0x0F, 0x01, 0xD0); ownXCR0 && ok != m.HasAVX() { // xgetbv
				t.Errorf("XGETBV runs: %v, HasAVX = %v", ok, m.HasAVX())
			} else if ownXCR0 && ok && uint32(r.GPR[vm.RAX]) != 7 {
				t.Errorf("XCR0 = %#x, want 7", uint32(r.GPR[vm.RAX]))
			}
			if m.HasAVX() && ownXCR0 {
				if d := s.cpuid(0xD, 0); d[eax]&7 != 7 || d[ebx] != vm.XsaveSize || d[ecx] < vm.XsaveSize {
					t.Errorf("CPUID leaf 0xD = %#x, want at least 7 for XCR0, size = %#x", d, vm.XsaveSize)
				}
			}
			maxSub := s.cpuid(7, 0)[eax]
			for _, f := range features {
				if f.sub > maxSub || s.cpuid(f.leaf, f.sub)[f.reg]>>f.bit&1 == 0 {
					continue
				}
				t.Logf("CPUID offers %s", f.name)
				if f.needAVX && !m.HasAVX() || f.code == nil {
					t.Errorf("CPUID offers %s, whose registers the guest does not have", f.name)
					continue
				}
				r := vm.NewUserRegs(codeBase, 0)
				if !s.run(&r, f.code...) {
					t.Errorf("CPUID offers %s, but its instruction faults", f.name)
				}
			}
		})
	}
}

// TestX64AVXState checks that the whole YMM registers are part of the user
// context: read after a trap, written, and kept when the vCPU gives up its VP.
func TestX64AVXState(t *testing.T) {
	s, m := newSnippets(t, false)
	if !m.HasAVX() {
		whptest.Skip(t, "needs AVX; the hypervisor says: ", vm.WhyNoAVX(m))
	}
	r := vm.NewUserRegs(codeBase, 0)
	for i := range r.XMM {
		n := uint64(i + 1)
		r.XMM[i] = [2]uint64{n, n << 8}
		r.YMMH[i] = [2]uint64{n << 16, n << 24}
	}
	r.ST[0] = [2]uint64{0x8000_0000_0000_0000, 0x3FFF} // 1.0
	r.FpCS[0] = 0x037F | 7<<11<<16 | 0x80<<32          // st(0) in use
	want := r
	if !s.run(&r, 0xC5, 0xFD, 0xD4, 0xC1) { // vpaddq ymm0, ymm0, ymm1
		t.Fatal("AVX2 instruction faulted")
	}
	for i := range 2 {
		want.XMM[0][i] += want.XMM[1][i]
		want.YMMH[0][i] += want.YMMH[1][i]
	}
	check := func(when string) {
		t.Helper()
		if r.XMM != want.XMM || r.YMMH != want.YMMH {
			t.Errorf("%s: xmm=%x ymmh=%x", when, r.XMM, r.YMMH)
		}
		if r.ST[0] != want.ST[0] || r.FpCS[0] != want.FpCS[0] {
			t.Errorf("%s: st0=%x fpcs=%#x, want %x %#x", when, r.ST[0], r.FpCS[0], want.ST[0], want.FpCS[0])
		}
		if uint32(r.XmmCS[1]) != uint32(want.XmmCS[1]) {
			t.Errorf("%s: mxcsr=%#x", when, uint32(r.XmmCS[1]))
		}
	}
	check("after a trap")

	if err := s.v.Park(); err != nil {
		t.Fatal(err)
	}
	// Another thread uses the VPs meanwhile.
	var others []*vm.VCPU
	for range 2 { // all there are
		o, err := m.AcquireVCPU()
		if err != nil {
			t.Fatal(err)
		}
		other := vm.NewUserRegs(codeBase, 0)
		other.YMMH[3] = [2]uint64{^uint64(0), ^uint64(0)}
		if err := o.SetRegs(&other); err != nil {
			t.Fatal(err)
		}
		others = append(others, o)
	}
	for _, o := range others {
		o.Release()
	}
	if err := s.v.Unpark(); err != nil {
		t.Fatal(err)
	}
	if err := s.v.GetRegs(&r); err != nil {
		t.Fatal(err)
	}
	check("after Park and Unpark")

	// A new context starts with clean registers.
	r = vm.NewUserRegs(codeBase, 0)
	want = r
	s.run(&r)
	check("new context")
	if r.YMMH != ([16][2]uint64{}) {
		t.Errorf("new context: ymmh=%x", r.YMMH)
	}
}
