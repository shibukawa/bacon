package vm_test

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

const ptraceTestBase = 0x40_0000

// ptraceGuest is a vCPU of the ptrace backend about to run code.
func ptraceGuest(t *testing.T, code ...uint32) *vm.VCPU {
	t.Helper()
	t.Setenv("BACON_BACKEND", "ptrace")
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 1})
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(m.Close)
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(ptraceTestBase, 4096, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(ptraceTestBase, arm64.Words(code...)); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Release)
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestPtraceX7 checks that the kernel sees the guest's x7 at a system call
// and can change it: at a PTRACE_SYSEMU stop, it could do neither.
func TestPtraceX7(t *testing.T) {
	v := ptraceGuest(t, arm64.SVC(0), arm64.SVC(0))
	r := vm.NewUserRegs(ptraceTestBase, 0)
	r.X[7] = 0x1234_5678_9ABC
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []uint64{0x1234_5678_9ABC, 77} {
		var tr vm.Trap
		if err := v.Run(true, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Kind != vm.TrapSyscall {
			t.Fatalf("trap %v (%s)", tr.Kind, tr.Info)
		}
		if err := v.GetRegs(&r); err != nil {
			t.Fatal(err)
		}
		if r.X[7] != want {
			t.Fatalf("x7 = %#x, want %#x", r.X[7], want)
		}
		r.X[7] = 77
		if err := v.SetRegs(&r); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPtraceTrampoline has the guest jump to the stub's own system call
// instruction, asking for guest RAM to be mapped. The guest has nothing
// there: it must get a fault, the system call must not run, and the stub
// must go on working.
func TestPtraceTrampoline(t *testing.T) {
	const tramp, target = 1<<48 - 4096, 0x5000_0000
	// br x9; then, from the second run: ldr x0, [x10]
	v := ptraceGuest(t, 0xD61F0120, 0xF9400140)
	for _, off := range []uint64{0, 4, 8} { // svc, brk, udf
		r := vm.NewUserRegs(ptraceTestBase, 0)
		copy(r.X[:], []uint64{target, 4096, unix.PROT_READ, unix.MAP_SHARED | unix.MAP_FIXED, 4, 0})
		r.X[8], r.X[9] = unix.SYS_MMAP, tramp+off
		if err := v.SetRegs(&r); err != nil {
			t.Fatal(err)
		}
		var tr vm.Trap
		if err := v.Run(true, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Kind != vm.TrapPageFault || !tr.Exec || tr.Addr != tramp+off {
			t.Fatalf("at +%d: trap %v exec %v addr %#x (%s)", off, tr.Kind, tr.Exec, tr.Addr, tr.Info)
		}
		r = vm.NewUserRegs(ptraceTestBase+4, 0)
		r.X[10] = target
		if err := v.SetRegs(&r); err != nil {
			t.Fatal(err)
		}
		if err := v.Run(false, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Kind != vm.TrapPageFault || tr.Addr != target {
			t.Fatalf("the mmap ran: trap %v addr %#x (%s)", tr.Kind, tr.Addr, tr.Info)
		}
	}
}
