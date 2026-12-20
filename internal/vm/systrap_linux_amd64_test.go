package vm_test

import (
	"encoding/binary"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

func setupSystrap(t *testing.T) (*vm.Machine, *mm.AddressSpace) {
	m, as := setup(t)
	if m.Backend() != "systrap" {
		t.Skip("not systrap (BACON_BACKEND=systrap)")
	}
	return m, as
}

// TestSystrapStubSyscall jumps to the system call instruction in the
// stub's own code with the registers of an mmap: it must arrive as the
// guest's system call, not run.
func TestSystrapStubSyscall(t *testing.T) {
	m, as := setupSystrap(t)
	ip, _ := vm.SystrapAddrs()
	code := []byte{
		0xB8, 9, 0, 0, 0, // mov eax, 9 (mmap)
		0xBF, 0, 0, 0, 0x10, // mov edi, 0x10000000
		0xBE, 0, 0x10, 0, 0, // mov esi, 0x1000
		0xBA, 3, 0, 0, 0, // mov edx, PROT_READ|PROT_WRITE
		0x41, 0xBA, 0x32, 0, 0, 0, // mov r10d, MAP_PRIVATE|MAP_ANONYMOUS|MAP_FIXED
		0x49, 0xC7, 0xC0, 0xFF, 0xFF, 0xFF, 0xFF, // mov r8, -1
		0x45, 0x31, 0xC9, // xor r9d, r9d
		0x49, 0xBB, 0, 0, 0, 0, 0, 0, 0, 0, // mov r11, ip
		0x41, 0xFF, 0xE3, // jmp r11
	}
	binary.LittleEndian.PutUint64(code[len(code)-11:], ip)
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
	v.TLB = as
	v.SetRoot(as.TTBR0())
	r := vm.NewUserRegs(codeBase, stackBase+stackSize)
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		switch tr.Kind {
		case vm.TrapPageFault:
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			v.Resume(&tr)
		case vm.TrapSyscall:
			if tr.Nr != 9 || tr.PC != ip {
				t.Fatalf("system call %d at %#x, want 9 at %#x", tr.Nr, tr.PC, ip)
			}
			return
		default:
			t.Fatalf("trap %d (%s): the system call ran", tr.Kind, tr.Info())
		}
	}
	t.Fatal("too many exits")
}

// TestSystrapForgedStop has the guest tell bacon that it trapped, and go on
// reading a page. When the page is unmapped, the stub must lose it at once,
// although bacon believes the guest stopped: the guest faults.
func TestSystrapForgedStop(t *testing.T) {
	m, as := setupSystrap(t)
	_, ctl := vm.SystrapAddrs()
	const p = stackBase
	code := []byte{
		0x8B, 0x0C, 0x25, 0, 0, 0, 0x70, // mov ecx, [p]
		0x48, 0xB8, 0, 0, 0, 0, 0, 0, 0, 0, // mov rax, ctl
		0xC7, 0x00, 1, 0, 0, 0, // mov dword [rax], 1 (trapped)
		0x8B, 0x0C, 0x25, 0, 0, 0, 0x70, // loop: mov ecx, [p]
		0xEB, 0xF7, // jmp loop
	}
	binary.LittleEndian.PutUint64(code[9:], ctl)
	if err := as.Poke(codeBase, code); err != nil {
		t.Fatal(err)
	}
	var unmapped atomic.Bool
	done := make(chan vm.Trap, 1)
	errs := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		v, err := m.AcquireVCPU()
		if err != nil {
			errs <- err
			return
		}
		defer v.Release()
		v.Fetch = as.CopyIn
		v.TLB = as
		v.SetRoot(as.TTBR0())
		r := vm.NewUserRegs(codeBase, stackBase+stackSize)
		if err := v.SetRegs(&r); err != nil {
			errs <- err
			return
		}
		for i := 0; ; i++ {
			var tr vm.Trap
			if err := v.Run(i == 0, &tr); err != nil {
				errs <- err
				return
			}
			if unmapped.Load() {
				done <- tr
				return
			}
			if tr.Kind == vm.TrapPageFault && as.HandleFault(tr.Addr, tr.Write, tr.Exec) == mm.FaultHandled {
				v.Resume(&tr)
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	unmapped.Store(true)
	if err := as.Munmap(p, stackSize); err != nil {
		t.Fatal(err)
	}
	as.ReleasePending()
	select {
	case tr := <-done:
		if tr.Kind != vm.TrapPageFault || tr.Addr != p {
			t.Fatalf("trap %d at %#x (%s), want a page fault at %#x", tr.Kind, tr.Addr, tr.Info(), uint64(p))
		}
	case err := <-errs:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("the guest still reads the page it lost")
	}
}
