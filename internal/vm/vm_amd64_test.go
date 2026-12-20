//go:build amd64 && (windows || linux)

package vm_test

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

const (
	codeBase  = 0x40_0000
	stackBase = 0x7000_0000
	stackSize = 64 << 10
)

func setup(t testing.TB) (*vm.Machine, *mm.AddressSpace) {
	t.Helper()
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 4})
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
	if _, err := as.MapAnon(stackBase, stackSize, mm.PROT_READ|mm.PROT_WRITE, true, "stack"); err != nil {
		t.Fatal(err)
	}
	return m, as
}

// TestX64Syscalls runs
//
//	mov eax,1; mov edi,1; lea rsi,[msg]; mov edx,len; push rax; syscall
//	mov eax,60; mov edi,42; syscall
//
// at CPL 3: SYSCALL must arrive as a system call trap, and the push must
// demand-fault the stack page.
func TestX64Syscalls(t *testing.T) {
	m, as := setup(t)
	msg := "hello from x86-64 user mode\n"
	code := []byte{
		0xB8, 0x01, 0, 0, 0, // mov eax, 1 (write)
		0xBF, 0x01, 0, 0, 0, // mov edi, 1
		0x48, 0x8D, 0x35, 20, 0, 0, 0, // lea rsi, [rip+20]
		0xBA, byte(len(msg)), 0, 0, 0, // mov edx, len
		0x50,       // push rax (stack page fault)
		0x0F, 0x05, // syscall
		0xB8, 0x3C, 0, 0, 0, // mov eax, 60 (exit)
		0xBF, 0x2A, 0, 0, 0, // mov edi, 42
		0x0F, 0x05, // syscall
	}
	if len(code) != 37 {
		t.Fatalf("code layout changed: %d", len(code))
	}
	code = append(code, msg...)
	if err := as.Poke(codeBase, code); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	v.Fetch = as.CopyIn
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	r := vm.NewUserRegs(codeBase, stackBase+stackSize)
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	var out string
	faults := 0
	for i := 0; i < 20; i++ {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		t.Logf("kind=%d nr=%d addr=%#x %s", tr.Kind, tr.Nr, tr.Addr, tr.Info())
		switch tr.Kind {
		case vm.TrapSyscall:
			switch tr.Nr {
			case 1:
				b := make([]byte, tr.Args[2])
				if err := as.CopyIn(tr.Args[1], b); err != nil {
					t.Fatal(err)
				}
				out += string(b)
				// A clone child starts from this context: it must continue
				// behind the SYSCALL, not execute it again.
				var child vm.Regs
				if err := v.GetRegs(&child); err != nil {
					t.Fatal(err)
				}
				child.FinishSyscall(&tr)
				if child.RIP != tr.PC+2 || child.GPR[vm.RCX] != child.RIP {
					t.Fatalf("child rip=%#x rcx=%#x, want %#x", child.RIP, child.GPR[vm.RCX], tr.PC+2)
				}
				if err := v.ReturnSyscall(&tr, uint64(len(b))); err != nil {
					t.Fatal(err)
				}
			case 60:
				if tr.Args[0] != 42 || out != msg {
					t.Fatalf("exit %d out %q", tr.Args[0], out)
				}
				if faults == 0 {
					t.Fatal("expected a stack page fault")
				}
				return
			default:
				t.Fatalf("unexpected syscall %d", tr.Nr)
			}
		case vm.TrapPageFault:
			faults++
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			if err := v.Resume(&tr); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("unexpected trap %d (%s)", tr.Kind, tr.Info())
		}
	}
	t.Fatal("too many exits")
}

// TestX64Cancel checks that a spinning vCPU can be stopped.
func TestX64Cancel(t *testing.T) {
	m, as := setup(t)
	if err := as.Poke(codeBase, []byte{0xEB, 0xFE}); err != nil { // jmp $
		t.Fatal(err)
	}
	done := make(chan error, 1)
	vc := make(chan *vm.VCPU, 1)
	go func() {
		runtime.LockOSThread()
		v, err := m.AcquireVCPU()
		if err != nil {
			done <- err
			return
		}
		defer v.Release()
		v.SetRoot(as.TTBR0())
		r := vm.NewUserRegs(codeBase, stackBase+stackSize)
		v.SetRegs(&r)
		vc <- v
		var tr vm.Trap
		done <- v.Run(true, &tr)
	}()
	var v *vm.VCPU
	select {
	case v = <-vc:
	case err := <-done:
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := v.Cancel(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, vm.ErrCanceled) {
			t.Fatalf("Run returned %v, want ErrCanceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("vCPU did not stop")
	}
}

// BenchmarkX64Syscall measures a system call round trip: the guest loops
// over SYSCALL, the host returns at once.
func BenchmarkX64Syscall(b *testing.B) {
	m, as := setup(b)
	code := []byte{
		0xB8, 39, 0, 0, 0, // mov eax, 39 (getpid)
		0x0F, 0x05, // syscall
		0xEB, 0xF7, // jmp back
	}
	if err := as.Poke(codeBase, code); err != nil {
		b.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	v, err := m.AcquireVCPU()
	if err != nil {
		b.Fatal(err)
	}
	defer v.Release()
	v.Fetch = as.CopyIn
	v.SetRoot(as.TTBR0())
	r := vm.NewUserRegs(codeBase, stackBase+stackSize)
	if err := v.SetRegs(&r); err != nil {
		b.Fatal(err)
	}
	flush := true
	for i := 0; i < b.N; {
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			b.Fatal(err)
		}
		flush = false
		switch tr.Kind {
		case vm.TrapSyscall:
			v.ReturnSyscall(&tr, 1)
			i++
		case vm.TrapPageFault:
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				b.Fatalf("fault %v", res)
			}
			v.Resume(&tr)
		default:
			b.Fatalf("trap %d %s", tr.Kind, tr.Info())
		}
	}
}
