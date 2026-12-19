package container

import (
	"testing"

	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestGuestCPUID runs testdata/cpuid: no AVX-512 for the guest, also
// without KVM where the CPU lets CPUID fault.
func TestGuestCPUID(t *testing.T) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1})
	if err != nil {
		whptest.Skip(t, err)
	}
	host := m.HostCPUID()
	m.Close()
	if host {
		t.Skip("CPUID runs on the host here (no CPUID faulting, or ptrace)")
	}
	runGuestGo(t, "cpuid")
}
