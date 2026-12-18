package vm_test

import (
	"os"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// System calls in a loop, natively in the stub: they take the fast path,
// and the registers and flags around them survive.
func TestStubFastSyscalls(t *testing.T) {
	for _, top := range []uint64{64 << 10, 32<<10 + 16} {
		fastSyscalls(t, top)
	}
}

// fastSyscalls runs them with the stack's top that far into its mapping.
func fastSyscalls(t *testing.T, top uint64) {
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
	const n = 50000
	code := arm64.Words(
		arm64.MOVZ(9, n, 0), // fits in 16 bits
		arm64.MOVZ(10, 0, 0),
		arm64.MOVZ(16, 0x1234, 0), // x16 and x30 are what the slot saves
		arm64.MOVZ(30, 0x5678, 0),
		// loop:
		arm64.MOVZ(8, 172, 0), // getpid
		0xF1000529,            // subs x9, x9, #1
		arm64.SVC(0),
		0x8B00014A, // add x10, x10, x0
		0x54FFFF81, // b.ne loop (-16)
		0x8B10014A, // add x10, x10, x16
		0x8B1E014A, // add x10, x10, x30
		0xAA0A03E0, // mov x0, x10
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
	r.PC, r.SP, r.PSTATE = base, stack+top, 0
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	before, start := vm.FastCalls(), time.Now()
	calls := 0
	flush := true
	for i := 0; i < 1<<20; i++ {
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		flush = false
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 172:
			calls++
			v.ReturnSyscall(&tr, 7)
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			if want := uint64(7*n + 0x1234 + 0x5678); calls != n || tr.Args[0] != want {
				t.Fatalf("%d calls, exit with %d; want %d, %d", calls, tr.Args[0], n, want)
			}
			fast := vm.FastCalls() - before
			t.Logf("%d of %d calls the fast way, %v each", fast, n+1, time.Since(start)/n)
			if fast < n && os.Getenv("BACON_STUB_SLOWCALLS") == "" {
				t.Errorf("only %d of %d calls the fast way", fast, n+1)
			}
			return
		case tr.Kind == vm.TrapPageFault:
			t.Logf("fault at %#x write %v", tr.Addr, tr.Write)
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info)
		}
	}
	t.Fatal("no exit")
}
