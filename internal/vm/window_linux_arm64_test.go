package vm_test

import (
	"os"
	"testing"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

// ldr x0, [x9]; str x0, [x10]; svc
var windowCode = arm64.Words(0xF9400120, 0xF9000140, arm64.SVC(0))

func useSpace(t *testing.T, v *vm.VCPU, as *mm.AddressSpace) {
	t.Helper()
	v.TLB = as
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
}

func backendName(*vm.Machine) string { return "BACON_BACKEND=" + os.Getenv("BACON_BACKEND") }

func setWindowRegs(t *testing.T, v *vm.VCPU, pc, from, to uint64) {
	t.Helper()
	r := vm.NewUserRegs(pc, 0)
	r.X[9], r.X[10] = from, to
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
}
