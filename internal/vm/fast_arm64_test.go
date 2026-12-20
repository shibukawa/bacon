//go:build arm64 && (darwin || windows)

package vm_test

import (
	"encoding/binary"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

// fastVM is a vCPU about to run code, with two pages of data, or skips if
// there is no fast path.
func fastVM(t *testing.T, code []byte) (v *vm.VCPU, as *mm.AddressSpace, text, data uint64) {
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if as, err = mm.New(m.Mem, 1); err != nil {
		t.Fatal(err)
	}
	text = as.PIEBase()
	data = text + 1<<20
	if _, err := as.MapAnon(text, 16384, mm.PROT_READ|mm.PROT_EXEC, true, "text"); err != nil {
		t.Fatal(err)
	}
	if _, err := as.MapAnon(data, 32768, mm.PROT_READ|mm.PROT_WRITE, true, "data"); err != nil {
		t.Fatal(err)
	}
	if err := as.Poke(text, code); err != nil {
		t.Fatal(err)
	}
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	if v, err = m.AcquireVCPU(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Release)
	if v.Fast() == nil {
		t.Skip("no fast path (not a hypervisor)")
	}
	v.TLB = as
	if err := v.SetRoot(as.TTBR0()); err != nil {
		t.Fatal(err)
	}
	var r vm.Regs
	if err := v.GetRegs(&r); err != nil {
		t.Fatal(err)
	}
	for i := range r.X {
		r.X[i] = 0xAB00 + uint64(i)
	}
	r.X[19], r.X[20] = data, data+16384 // the second page is not touched yet
	r.X[21], r.X[22], r.X[23], r.X[24] = 0, 0, 0, 0
	r.PC, r.SP, r.PSTATE = text, data+16384, 0
	if err := v.SetRegs(&r); err != nil {
		t.Fatal(err)
	}
	return v, as, text, data
}

// TestFastSyscalls: system calls that the fast path answers do not arrive;
// those it leaves to the host do, with the registers of the user.
func TestFastSyscalls(t *testing.T) {
	var code []uint32
	call := func(nr uint16, save int, args ...uint32) {
		code = append(code, args...)
		code = append(code, arm64.MOVZ(8, nr, 0), arm64.SVC(0))
		if save != 0 {
			code = append(code, movReg(save, 0))
		}
	}
	imm := arm64.MOVZ
	addImm := func(d, n int, v uint32) uint32 { return 0x91000000 | v<<10 | uint32(n)<<5 | uint32(d) }
	for i, nr := range []uint16{172, 174, 175, 176, 177, 178} {
		call(nr, 21+i)
	}
	call(96, 27, addImm(0, 19, 0x40)) // set_tid_address
	// Block {1, 3}, the old mask to +8: the host has to map the page first.
	call(135, 28, imm(0, 0, 0), movReg(1, 19), addImm(2, 19, 8), imm(3, 8, 0))
	// Again, now to the page that is not there yet.
	call(135, 0, imm(0, 0, 0), movReg(1, 19), movReg(2, 20), imm(3, 8, 0))
	// Unblock 1; set {2, 5, 9, 19}: KILL and STOP stay out. Then what the
	// host does: unblock the pending 2, and errors.
	call(135, 0, imm(0, 1, 0), addImm(1, 19, 16), imm(2, 0, 0), imm(3, 8, 0))
	call(1000, 0)
	call(135, 0, imm(0, 2, 0), addImm(1, 19, 24), imm(2, 0, 0), imm(3, 8, 0))
	call(1001, 0)
	call(135, 0, imm(0, 1, 0), addImm(1, 19, 24), imm(2, 0, 0), imm(3, 8, 0))
	call(135, 0, imm(0, 7, 0), movReg(1, 19), imm(2, 0, 0), imm(3, 8, 0))      // how
	call(135, 0, imm(0, 0, 0), movReg(1, 19), imm(2, 0, 0), imm(3, 4, 0))      // size
	call(135, 0, imm(0, 0, 0), imm(1, 0xFFFF, 48), imm(2, 0, 0), imm(3, 8, 0)) // a kernel address
	call(173, 0)                                                               // getppid
	call(93, 0)
	v, as, _, data := fastVM(t, arm64.Words(code...))
	f := v.Fast()
	var b [32]byte
	le := binary.LittleEndian
	le.PutUint64(b[0:], 0x5)
	le.PutUint64(b[16:], 0x1)
	le.PutUint64(b[24:], 1<<8|1<<18|1<<4|2)
	if err := as.Poke(data, b[:]); err != nil {
		t.Fatal(err)
	}
	ids := vm.FastIDs{PID: 1234, TID: 1235, UID: 10, EUID: 11, GID: 12, EGID: 13}
	mask := uint64(2)
	word := func(a uint64) uint64 {
		var b [8]byte
		if err := as.CopyIn(a, b[:]); err != nil {
			t.Fatal(err)
		}
		return le.Uint64(b[:])
	}
	var got []uint64
	flush := true
	for i := 0; i < 100; i++ {
		f.Set(true, ids, mask, 0x2)
		var tr vm.Trap
		if err := v.Run(flush, &tr); err != nil {
			t.Fatal(err)
		}
		flush = false
		mask = f.Mask()
		if tr.Kind == vm.TrapPageFault {
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
			continue
		}
		if tr.Kind != vm.TrapSyscall {
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info())
		}
		var g vm.Regs
		if err := v.GetRegs(&g); err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{4, 5, 6, 7, 9, 10, 18, 29, 30} {
			if g.X[n] != 0xAB00+uint64(n) {
				t.Fatalf("x%d = %#x in system call %d", n, g.X[n], tr.Nr)
			}
		}
		ret := uint64(0)
		switch tr.Nr {
		case 135:
			if len(got) == 0 {
				// Only because of a page that was not there: as the host does.
				if tr.Args[0] != 0 || tr.Args[1] != data || tr.Args[3] != 8 {
					t.Fatalf("rt_sigprocmask%x arrived", tr.Args[:4])
				}
				var o [8]byte
				le.PutUint64(o[:], mask)
				if err := as.CopyOut(tr.Args[2], o[:]); err != nil {
					t.Fatal(err)
				}
				mask |= word(tr.Args[1])
				v.ReturnSyscall(&tr, 0)
				continue
			}
		case 1000:
			for i, want := range []uint64{1234, 10, 11, 12, 13, 1235, 1235, 0} {
				if g.X[21+i] != want {
					t.Errorf("x%d = %d, want %d", 21+i, g.X[21+i], want)
				}
			}
			if a, ok := f.TIDAddress(); !ok || a != data+0x40 {
				t.Errorf("set_tid_address: %#x %v", a, ok)
			}
			if _, ok := f.TIDAddress(); ok {
				t.Error("set_tid_address twice")
			}
			if mask != 0x6 || word(data+8) != 0x2 || word(data+16384) != 0x7 {
				t.Errorf("mask %#x, old %#x and %#x", mask, word(data+8), word(data+16384))
			}
		case 1001:
			if mask != 1<<4|2 {
				t.Errorf("mask %#x after SIG_SETMASK", mask)
			}
		}
		got = append(got, tr.Nr)
		if tr.Nr == 93 {
			break
		}
		v.ReturnSyscall(&tr, ret)
	}
	want := []uint64{1000, 1001, 135, 135, 135, 135, 173, 93}
	if len(got) != len(want) {
		t.Fatalf("system calls %d, want %d", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("system calls %d, want %d", got, want)
		}
	}
}

// TestFastDisabled: a disabled fast path shows every system call.
func TestFastDisabled(t *testing.T) {
	v, as, _, _ := fastVM(t, arm64.Words(arm64.MOVZ(8, 172, 0), arm64.SVC(0), arm64.MOVZ(8, 93, 0), arm64.SVC(0)))
	var got []uint64
	for i := 0; i < 10; i++ {
		v.Fast().Set(false, vm.FastIDs{PID: 3}, 0, 0)
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		if tr.Kind == vm.TrapPageFault {
			as.HandleFault(tr.Addr, tr.Write, tr.Exec)
			continue
		}
		got = append(got, tr.Nr)
		if tr.Nr == 93 {
			break
		}
		v.ReturnSyscall(&tr, 0)
	}
	if len(got) != 2 || got[0] != 172 {
		t.Fatalf("system calls %d", got)
	}
}

// TestFastSyscallsCanceled cancels a guest that makes nothing but fast
// system calls: each cancel must end its Run, wherever the vCPU is, and the
// guest goes on as if nothing had happened.
func TestFastSyscallsCanceled(t *testing.T) {
	code := arm64.Words(
		arm64.MOVZ(21, 0, 0), // rounds
		arm64.MOVZ(22, 0, 0), // sum of getpid
		arm64.MOVZ(23, 0, 0), // errors of rt_sigprocmask
		arm64.MOVZ(24, 0, 0), // wrong masks
		// loop:
		arm64.MOVZ(8, 172, 0),
		arm64.SVC(0),
		0x8B0002D6, // add x22, x22, x0
		arm64.MOVZ(0, 2, 0),
		movReg(1, 19),
		0x91002262, // add x2, x19, #8
		arm64.MOVZ(3, 8, 0),
		arm64.MOVZ(8, 135, 0),
		arm64.SVC(0),
		0x8B0002F7, // add x23, x23, x0
		0xCB130021, // sub x1, x1, x19
		0x8B010318, // add x24, x24, x1: the arguments are kept
		0xD1002042, // sub x2, x2, #8
		0xCB130042, // sub x2, x2, x19
		0x8B020318, // add x24, x24, x2
		0x910006B5, // add x21, x21, #1
		arm64.B(-16*4),
	)
	v, as, text, data := fastVM(t, code)
	if err := as.Poke(data, make([]byte, 16)); err != nil {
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
				time.Sleep(50 * time.Microsecond)
			}
		}
	}()
	const cancels = 3000
	canceled, faults := 0, 0
	var last uint64
	start := time.Now()
	for canceled < cancels {
		v.Fast().Set(true, vm.FastIDs{PID: 7}, 0, 0)
		var tr vm.Trap
		err := v.Run(faults == 0 && canceled == 0, &tr)
		switch {
		case errors.Is(err, vm.ErrCanceled):
			canceled++
			var g vm.Regs
			if err := v.GetRegs(&g); err != nil {
				t.Fatal(err)
			}
			n := g.X[21]
			if g.PC < text || g.PC >= text+uint64(len(code)) || g.PSTATE&0xF != 0 || n < last {
				t.Fatalf("pc=%#x pstate=%#x rounds=%d after %d", g.PC, g.PSTATE, n, last)
			}
			if g.X[22] != 7*n && g.X[22] != 7*(n+1) || g.X[23] != 0 || g.X[24] > data+8 {
				t.Fatalf("rounds=%d sum=%d errors=%#x args=%#x", n, g.X[22], g.X[23], g.X[24])
			}
			last = n
		case err != nil:
			t.Fatal(err)
		case tr.Kind == vm.TrapPageFault:
			faults++
			if r := as.HandleFault(tr.Addr, tr.Write, tr.Exec); r != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, r)
			}
		case tr.Kind == vm.TrapSyscall && tr.Nr == 135 && last == 0:
			// The page was not there yet.
			if err := as.CopyOut(data+8, make([]byte, 8)); err != nil {
				t.Fatal(err)
			}
			v.ReturnSyscall(&tr, 0)
		default:
			t.Fatalf("trap %d nr %d (%s): left the guest", tr.Kind, tr.Nr, tr.Info())
		}
	}
	if last == 0 {
		t.Fatal("the guest made no system calls")
	}
	t.Logf("%d rounds between %d cancels, %v each", last, canceled, time.Since(start)/time.Duration(last))
}

// TestFastStop stops the fast path at each of its instructions.
func TestFastStop(t *testing.T) {
	page := arm64.VCPUVectors()
	if err := arm64.AddFast(page); err != nil {
		t.Fatal(err)
	}
	scratch := make([]byte, 4096)
	user := arm64.FastState{X: [4]uint64{1, 2, 3, 4}, ELR: 0x1000, SPSR: 0x2000_0000}
	le := binary.LittleEndian
	for i, at := range []int{32, 24, 48, 40} {
		le.PutUint64(scratch[4096-at:], user.X[i])
	}
	before, after := 0, 0
	for _, esr := range []uint64{arm64.ECSVC64 << 26, 0x24 << 26} {
		le.PutUint64(scratch[0x160:], user.ELR)
		le.PutUint64(scratch[0x168:], user.SPSR)
		le.PutUint64(scratch[0x170:], esr)
		for pc := uint64(0x400); pc < 4096; pc += 4 {
			s := arm64.FastState{X: [4]uint64{91, 92, 93, 94}, ELR: user.ELR, SPSR: user.SPSR, ESR: esr}
			start := pc == 0x400 || pc >= 0xA00 && pc < 0xA0C
			if !arm64.FastStop(pc, &s, scratch) {
				continue
			}
			want := user.X
			if start {
				want = [4]uint64{91, 92, 93, 94}
			}
			switch {
			case s.X == want && s.ELR == user.ELR-4 && esr>>26 == arm64.ECSVC64, s.X == want && s.ELR == user.ELR && esr>>26 != arm64.ECSVC64:
				before++
			case s.X == [4]uint64{0, 2, 3, 4} && s.ELR == user.ELR:
				after++
			default:
				t.Errorf("at %#x: %+v", pc, s)
			}
		}
	}
	// After the mark of the commit and the four instructions that follow.
	if after != 2*5 || before < 2*70 {
		t.Errorf("%d places before the system call, %d after it", before, after)
	}
}
