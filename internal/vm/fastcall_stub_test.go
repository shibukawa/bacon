//go:build arm64 && (darwin || windows)

package vm_test

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// System calls in a loop, natively in the stub: they take the fast path,
// and the registers (vector ones too) and flags around them survive.
func TestStubFastSyscalls(t *testing.T) {
	for _, top := range []uint64{64 << 10, 32<<10 + 16} {
		fastSyscalls(t, 0, top)
	}
}

// fastSyscalls runs them with the stack's top that far into its mapping,
// with the code at base (0: the PIE base).
func fastSyscalls(t *testing.T, base, top uint64) {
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
	stack := as.PIEBase() + 1<<20
	if base == 0 {
		base = as.PIEBase()
	} else {
		as.SetBrk(base + 16384) // an executable there, as the loader sets it
	}
	const n = 50000
	code := arm64.Words(
		arm64.MOVZ(9, n, 0), // fits in 16 bits
		arm64.MOVZ(10, 0, 0),
		arm64.MOVZ(16, 0x1234, 0), // x16 and x30 are what the slot saves
		arm64.MOVZ(30, 0x5678, 0),
		arm64.MOVZ(11, 0x4242, 0),
		0x9E670160, // fmov d0, x11: vector registers survive too
		0x9E67017F, // fmov d31, x11
		// loop:
		arm64.MOVZ(8, 172, 0), // getpid
		0xF1000529,            // subs x9, x9, #1
		arm64.SVC(0),
		0x8B00014A, // add x10, x10, x0
		0x54FFFF81, // b.ne loop (-16)
		0x8B10014A, // add x10, x10, x16
		0x8B1E014A, // add x10, x10, x30
		0x9E66000C, // fmov x12, d0
		0x8B0C014A, // add x10, x10, x12
		0x9E6603EC, // fmov x12, d31
		0x8B0C014A, // add x10, x10, x12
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
			if want := uint64(7*n + 0x1234 + 0x5678 + 2*0x4242); calls != n || tr.Args[0] != want {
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
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("no exit")
}

// Faults that bacon deals with alone, in a loop: loads from a block whose
// pages differ in permission, which is not mapped and so interpreted one
// load at a time.
func TestStubFaultCost(t *testing.T) {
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
	data := base + 1<<20 // a block: one page writable, one not
	const n = 20000
	code := arm64.Words(
		arm64.MOVZ(9, n, 0),
		arm64.MOVZ(2, uint16(data), 0),
		arm64.MOVK(2, uint16(data>>16), 16),
		arm64.MOVK(2, uint16(data>>32), 32),
		// loop:
		0xF9400043, // ldr x3, [x2]
		0xF1000529, // subs x9, x9, #1
		0x54FFFFC1, // b.ne loop (-8)
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	if _, err := as.MapAnon(base, 16384, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base, code); err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(data, 4096, mm.PROT_READ, true, "ro"); err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(data+4096, 4096, mm.PROT_READ|mm.PROT_WRITE, true, "rw"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(data+4096, []byte{1}); err != nil {
		t.Fatal(err)
	}
	stack := base + 2<<20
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
	start := time.Now()
	for i := 0; i < 1<<20; i++ {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			t.Logf("%v a fault", time.Since(start)/n)
			return
		case tr.Kind == vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("no exit")
}

// System calls while another goroutine cancels the vCPU again and again,
// as the kernel does for TLB shootdowns: cancels must not crowd out the
// thread's ring (the stub's port takes few messages), nor hang a thread
// stopped on its way into or out of a call.
func TestStubFastSyscallsCanceled(t *testing.T) {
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
	const n = 2000
	code := arm64.Words(
		arm64.MOVZ(9, n, 0),
		arm64.MOVZ(8, 172, 0), // loop: getpid
		0xF1000529,            // subs x9, x9, #1
		arm64.SVC(0),
		0x54FFFFA1, // b.ne loop (-12)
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
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			default:
				v.Cancel()
			}
		}
	}()
	calls, cancels := 0, 0
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var tr vm.Trap
		if err := v.Run(false, &tr); errors.Is(err, vm.ErrCanceled) {
			cancels++
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 172:
			calls++
			v.ReturnSyscall(&tr, 7)
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			if calls != n {
				t.Fatalf("%d calls, want %d", calls, n)
			}
			t.Logf("%d calls, %d cancels", calls, cancels)
			return
		case tr.Kind == vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatalf("stuck after %d calls, %d cancels", calls, cancels)
}

// svc #0x80 is a Linux system call too, never one of macOS's: a guest must
// not make those (it would run them with bacon's user's rights).
func TestStubNoHostSyscalls(t *testing.T) {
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
		arm64.MOVZ(16, 20, 0), // macOS's getpid
		arm64.MOVZ(8, 172, 0), // Linux's getpid
		arm64.SVC(0x80),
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
	for range 100 {
		var tr vm.Trap
		if err := v.Run(false, &tr); err != nil {
			t.Fatal(err)
		}
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 172:
			return // to the kernel, as on Linux
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			t.Fatalf("svc #0x80 ran on the host: it returned %d", tr.Args[0])
		case tr.Kind == vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("no system call")
}

// Read-only data in an executable segment that looks like an svc is read as
// it is, and an svc in it still goes to the kernel once the guest runs it.
func TestStubDataLikeCode(t *testing.T) {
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
	const block = 16384
	code := arm64.Words(
		0x58000000|(2*block/4)<<5|9,  // ldr x9, base+2*block
		0x18000000|(2*block/4)<<5|10, // ldr w10, base+2*block+4
		0x94000000|(2*block-8+8)/4,   // bl base+2*block+8
		movReg(1, 9), movReg(2, 10), movReg(3, 11),
		arm64.MOVZ(8, 93, 0),
		arm64.SVC(0),
	)
	data := arm64.Words(
		arm64.SVC(0x1234), 0xD51BD045,
		arm64.MOVZ(8, 172, 0), // getpid, and where it was
		arm64.SVC(0),
		movReg(11, 0),
		0xD65F03C0, // ret
	)
	if _, err := as.MapAnon(base, 3*block, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base, code); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(base+2*block, data); err != nil {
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
	pid := false
	for range 100 {
		var tr vm.Trap
		if err := v.Run(false, &tr); err != nil {
			t.Fatal(err)
		}
		switch {
		case tr.Kind == vm.TrapSyscall && tr.Nr == 172:
			pid = true
			v.ReturnSyscall(&tr, 77)
		case tr.Kind == vm.TrapSyscall && tr.Nr == 93:
			if want := uint64(0xD51BD045)<<32 | uint64(arm64.SVC(0x1234)); !pid || tr.Args[1] != want || tr.Args[2] != 0xD51BD045 || tr.Args[3] != 77 {
				t.Fatalf("getpid %v; read %#x, %#x, want %#x; called %d", pid, tr.Args[1], tr.Args[2], want, tr.Args[3])
			}
			return
		case tr.Kind == vm.TrapPageFault:
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("no exit")
}

func movReg(d, n int) uint32 { return 0xAA0003E0 | uint32(n)<<16 | uint32(d) }
