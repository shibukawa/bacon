package vm_test

import (
	"testing"

	"github.com/shibukawa/bacon/internal/amd64"
	"github.com/shibukawa/bacon/internal/pcache"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// TestSharedExec runs a program in a page of the shared page cache. The CPU
// must accept the guest physical address the page got: on some AMD machines
// under another hypervisor it takes fewer bits than KVM says.
func TestSharedExec(t *testing.T) {
	whptest.Need(t)
	c, err := pcache.Open(t.TempDir(), 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1, Shared: c})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.Backend() == "ptrace" {
		t.Skip("the shared page cache is not used without KVM yet")
	}
	pa, ok := m.Mem.SharedGet(pcache.Key{Layer: 1, N: pcache.PageSize}, func(b []byte) {
		copy(b, []byte{0xB8, 39, 0, 0, 0, 0x0F, 0x05}) // mov eax, 39; syscall
	})
	if !ok {
		t.Fatal("no page from the shared cache")
	}
	tables, err := amd64.New(m.Mem, false)
	if err != nil {
		t.Fatal(err)
	}
	const va = 0x400000
	if err := tables.Map(va, pa, amd64.ProtRead|amd64.ProtExec, 0); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	v.Fetch = func(a uint64, b []byte) error { copy(b, m.Mem.Page(pa)[a-va:]); return nil }
	r := vm.NewUserRegs(va, va)
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	if err := v.SetRoot(tables.Root); err != nil {
		t.Fatal(err)
	}
	var trap vm.Trap
	if err := v.Run(true, &trap); err != nil {
		t.Fatal(err)
	}
	if trap.Kind != vm.TrapSyscall || trap.Nr != 39 {
		t.Fatalf("page at guest physical %#x: trap kind %d nr %d (%s)", pa, trap.Kind, trap.Nr, trap.Info)
	}
}
