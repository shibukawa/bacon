package vm_test

import (
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
)

// TestX64FastSyscalls: getpid, gettid and an rt_sigprocmask that blocks are
// answered in the guest; one that would unblock a pending signal, and one
// whose pointer faults, arrive as system calls with the user's registers.
func TestX64FastSyscalls(t *testing.T) {
	m, as := setup(t)
	const (
		set  = stackBase + 0x100
		old  = stackBase + 0x108
		set2 = stackBase + 0x110
		bad  = 0x1000_0000
	)
	imm := func(v uint32) []byte { return binary.LittleEndian.AppendUint32(nil, v) }
	cat := func(parts ...[]byte) []byte {
		var b []byte
		for _, p := range parts {
			b = append(b, p...)
		}
		return b
	}
	sys := []byte{0x0F, 0x05}
	r10 := []byte{0x41, 0xBA, 8, 0, 0, 0} // mov r10d, 8
	code := cat(
		[]byte{0xB8}, imm(39), sys, []byte{0x49, 0x89, 0xC4}, // getpid -> r12
		[]byte{0xB8}, imm(186), sys, []byte{0x49, 0x89, 0xC5}, // gettid -> r13
		[]byte{0x31, 0xFF}, []byte{0x48, 0xC7, 0xC6}, imm(set), []byte{0x48, 0xC7, 0xC2}, imm(old), r10,
		[]byte{0xB8}, imm(14), sys, []byte{0x49, 0x89, 0xC6}, // SIG_BLOCK -> r14
		[]byte{0xBF}, imm(1), []byte{0x48, 0xC7, 0xC6}, imm(set2), []byte{0x31, 0xD2}, r10,
		[]byte{0xB8}, imm(14), sys, // SIG_UNBLOCK of a pending one
		[]byte{0x31, 0xFF}, []byte{0x48, 0xC7, 0xC6}, imm(bad), []byte{0x31, 0xD2}, r10,
		[]byte{0xB8}, imm(14), sys, // a pointer that faults
		[]byte{0xB8}, imm(60), sys,
	)
	if err := as.Poke(codeBase, code); err != nil {
		t.Fatal(err)
	}
	var b [24]byte
	binary.LittleEndian.PutUint64(b[0:], 0x5)  // set: SIGHUP, SIGQUIT
	binary.LittleEndian.PutUint64(b[16:], 0x2) // set2: SIGINT
	if err := as.Poke(set, b[:]); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	v, err := m.AcquireVCPU()
	if err != nil {
		t.Fatal(err)
	}
	defer v.Release()
	f := v.Fast()
	if f == nil {
		t.Skip("no fast path (not KVM)")
	}
	v.Fetch = as.CopyIn
	v.SetRoot(as.TTBR0())
	r := vm.NewUserRegs(codeBase, stackBase+stackSize)
	r.GPR[vm.R8], r.GPR[vm.R9] = 0x8888, 0x9999
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	const pid, tid = 1234, 1235
	var calls []uint64
	for i := 0; i < 20; i++ {
		f.Set(true, vm.FastIDs{PID: pid, TID: tid}, f.Mask()|0, 0x2)
		if i == 0 {
			f.Set(true, vm.FastIDs{PID: pid, TID: tid}, 0x2, 0x2) // SIGINT blocked and pending
		}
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
			continue
		case vm.TrapSyscall:
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
		calls = append(calls, tr.Nr)
		var g vm.Regs
		if err := v.GetRegs(&g); err != nil {
			t.Fatal(err)
		}
		switch len(calls) {
		case 1: // the unblock
			if tr.Nr != 14 || tr.Args[0] != 1 {
				t.Fatalf("system call %d %v, want the unblock", tr.Nr, tr.Args)
			}
			if g.GPR[vm.R12] != pid || g.GPR[vm.R13] != tid || g.GPR[vm.R14] != 0 {
				t.Fatalf("r12=%d r13=%d r14=%#x: getpid, gettid, block", g.GPR[vm.R12], g.GPR[vm.R13], g.GPR[vm.R14])
			}
			if f.Mask() != 0x7 {
				t.Fatalf("mask %#x after the block, want 0x7", f.Mask())
			}
			var o [8]byte
			as.CopyIn(old, o[:])
			if binary.LittleEndian.Uint64(o[:]) != 0x2 {
				t.Fatalf("old mask %#x, want 0x2", binary.LittleEndian.Uint64(o[:]))
			}
			v.ReturnSyscall(&tr, 0)
		case 2: // the fault
			if tr.Nr != 14 || tr.Args[1] != bad {
				t.Fatalf("system call %d %v, want the one that faulted", tr.Nr, tr.Args)
			}
			if g.GPR[vm.R8] != 0x8888 || g.GPR[vm.R9] != 0x9999 || g.GPR[vm.RSP] != stackBase+stackSize {
				t.Fatalf("r8=%#x r9=%#x rsp=%#x: not the user's", g.GPR[vm.R8], g.GPR[vm.R9], g.GPR[vm.RSP])
			}
			v.ReturnSyscall(&tr, ^uint64(13)) // -EFAULT
		case 3:
			if tr.Nr != 60 {
				t.Fatalf("system call %d, want exit", tr.Nr)
			}
			return
		}
	}
	t.Fatalf("calls %v", calls)
}

// TestX64FastCancel cancels a guest that makes nothing but fast system
// calls: each cancel must end its Run, also when it comes while the vCPU is
// in the fast path, and the guest goes on.
func TestX64FastCancel(t *testing.T) {
	m, as := setup(t)
	code := []byte{
		0xB8, 39, 0, 0, 0, // loop: mov eax, 39
		0x0F, 0x05, // syscall
		0x49, 0xFF, 0xC4, // inc r12
		0xEB, 0xF4, // jmp loop
	}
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
	f := v.Fast()
	if f == nil {
		t.Skip("no fast path (not KVM)")
	}
	v.Fetch = as.CopyIn
	v.SetRoot(as.TTBR0())
	r := vm.NewUserRegs(codeBase, stackBase+stackSize)
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				v.Cancel()
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()
	canceled := 0
	var last uint64
	for canceled < 300 {
		f.Set(true, vm.FastIDs{PID: 7}, 0, 0)
		var tr vm.Trap
		err := v.Run(false, &tr)
		switch {
		case errors.Is(err, vm.ErrCanceled):
			canceled++
			var g vm.Regs
			if err := v.GetRegs(&g); err != nil {
				t.Fatal(err)
			}
			if g.RIP < codeBase || g.RIP >= codeBase+uint64(len(code)) || g.GPR[vm.R12] < last {
				t.Fatalf("rip=%#x r12=%d after %d", g.RIP, g.GPR[vm.R12], last)
			}
			last = g.GPR[vm.R12]
		case err != nil:
			t.Fatal(err)
		case tr.Kind == vm.TrapPageFault:
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			v.Resume(&tr)
		default:
			t.Fatalf("trap %d nr %d (%s): getpid left the guest", tr.Kind, tr.Nr, tr.Info())
		}
	}
	if last == 0 {
		t.Fatal("the guest made no system calls")
	}
	t.Logf("%d fast system calls between %d cancels", last, canceled)
}
