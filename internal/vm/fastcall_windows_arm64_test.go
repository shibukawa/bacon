package vm_test

import (
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// A program at low addresses (static C at 0x400000; Go is at 0x10000): its
// system calls take the fast path too, through a window after it.
func TestStubFastSyscallsLow(t *testing.T) {
	fastSyscalls(t, 0x400000, 64<<10)
}

// MSR TPIDR_EL0 traps (bacon must know the value) and goes on in a slot:
// the value is there afterwards, natively and for bacon.
func TestStubTLSSlot(t *testing.T) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if !vm.IsStub(m) {
		t.Skip("for the stub backend")
	}
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	base := as.PIEBase()
	code := arm64.Words(
		arm64.MOVZ(9, 3, 0),
		// loop:
		arm64.MOVZ(1, 0x1234, 0),
		0xD51BD041,            // msr tpidr_el0, x1
		0xD53BD040,            // mrs x0, tpidr_el0
		arm64.MOVZ(8, 172, 0), // getpid: the TLS survives the call
		arm64.SVC(0),
		0xD53BD040, // mrs x0, tpidr_el0
		0xF1000529, // subs x9, x9, #1
		0x54FFFF21, // b.ne loop (-28)
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(base, 16384, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base, code); err != nil {
		t.Fatal(err)
	}
	stack := base + 1<<20
	if _, err := as.MapAnon(stack, 64<<10, mm.PROT_READ|mm.PROT_WRITE, true, "stack"); err != nil {
		t.Fatal(err)
	}
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	v.TLB = as
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	var r vm.Regs
	if err := v.GetRegs(&r); err != nil {
		t.Fatal(err)
	}
	r.PC, r.SP, r.PSTATE = base, stack+64<<10, 0
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			panic("hung")
		}
	}()
	defer close(done)
	for i := 0; i < 1000; i++ {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 172:
			v.ReturnSyscall(&tr, 7)
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			if tr.Args[0] != 0x1234 {
				t.Fatalf("TPIDR_EL0 is %#x, want 0x1234", tr.Args[0])
			}
			if err := v.GetRegs(&r); err != nil {
				t.Fatal(err)
			}
			if r.TPIDR != 0x1234 {
				t.Errorf("bacon has TPIDR_EL0 %#x, want 0x1234", r.TPIDR)
			}
			return
		case tr.Kind == vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info)
		}
	}
	t.Fatal("no exit")
}
