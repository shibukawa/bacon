package vm_test

import (
	"testing"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

var windowCode = []byte{
	0x49, 0x8B, 0x3C, 0x24, // mov rdi, [r12]
	0x49, 0x89, 0x7D, 0x00, // mov [r13], rdi
	0xB8, 39, 0, 0, 0, // mov eax, 39
	0x0F, 0x05, // syscall
}

func useSpace(t *testing.T, v *vm.VCPU, as *mm.AddressSpace) {
	t.Helper()
	v.TLB, v.Fetch = as, as.CopyIn
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
}

func backendName(m *vm.Machine) string { return m.Backend() }

func setWindowRegs(t *testing.T, v *vm.VCPU, pc, from, to uint64) {
	t.Helper()
	r := vm.NewUserRegs(pc, 0)
	r.GPR[12], r.GPR[13] = from, to
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
}
