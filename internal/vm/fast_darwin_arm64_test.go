package vm_test

import (
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mm"
	"github.com/shibukawa/bacon/internal/vm"
	"github.com/shibukawa/bacon/internal/whptest"
)

const (
	fastCode  = 0x40_0000
	fastData  = 0x50_0000 // mapped and touched
	fastLazy  = 0x60_0000 // mapped, not touched: not in the page tables yet
	fastRO    = 0x70_0000 // read-only
	fastBad   = 0x1000_0000
	fastPID   = 1234
	fastTID   = 1235
	fastUID   = 1000
	fastEUID  = 1001
	fastGID   = 2000
	fastEGID  = 2001
	sigInt    = 1 << 1
	sigKillSt = 1<<8 | 1<<18
)

func fastMachine(t *testing.T) (*vm.Machine, *mm.AddressSpace) {
	t.Helper()
	whptest.Need(t)
	m, err := vm.NewMachine(vm.Config{RAM: 64 << 20, VCPU: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	as, err := mm.New(m.Mem, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		addr uint64
		prot int
	}{
		{fastCode, mm.PROT_READ | mm.PROT_EXEC},
		{fastData, mm.PROT_READ | mm.PROT_WRITE},
		{fastLazy, mm.PROT_READ | mm.PROT_WRITE},
		{fastRO, mm.PROT_READ},
	} {
		if _, err := as.MapAnon(r.addr, 4096, r.prot, true, "test"); err != nil {
			t.Fatal(err)
		}
	}
	return m, as
}

// movImm loads a 32-bit value.
func movImm(rd int, v uint32) []uint32 {
	return []uint32{arm64.MOVZ(rd, uint16(v), 0), arm64.MOVK(rd, uint16(v>>16), 16)}
}

func movImm64(rd int, v uint64) []uint32 {
	return []uint32{arm64.MOVZ(rd, uint16(v), 0), arm64.MOVK(rd, uint16(v>>16), 16),
		arm64.MOVK(rd, uint16(v>>32), 32), arm64.MOVK(rd, uint16(v>>48), 48)}
}

func movReg(rd, rm int) uint32 { return 0xAA0003E0 | uint32(rm)<<16 | uint32(rd) }

// sysc is "x0..x3 = args; x8 = nr; svc; x<save> = x0".
func sysc(nr uint32, save int, args ...uint32) []uint32 {
	var w []uint32
	for i, a := range args {
		w = append(w, movImm(i, a)...)
	}
	w = append(w, arm64.MOVZ(8, uint16(nr), 0), arm64.SVC(0))
	if save >= 0 {
		w = append(w, movReg(save, 0))
	}
	return w
}

// TestHVFFastSyscalls: getpid and its kin, set_tid_address and
// rt_sigprocmask are answered in the guest, keeping the other registers; an
// rt_sigprocmask that unblocks a pending signal, that has a bad pointer, or
// one to a page that is not mapped yet or is read-only arrives as the system
// call with the user's registers, and changes nothing.
func TestHVFFastSyscalls(t *testing.T) {
	m, as := fastMachine(t)
	var code []uint32
	code = append(code, movImm(9, 0x9999)...)
	code = append(code, movImm(4, 0x4444)...)
	code = append(code, movImm(5, 0x5555)...)
	code = append(code, sysc(172, 19)...) // getpid
	code = append(code, sysc(178, 20)...) // gettid
	code = append(code, sysc(174, 21)...) // getuid
	code = append(code, sysc(175, 22)...)
	code = append(code, sysc(176, 23)...)
	code = append(code, sysc(177, 24)...)
	code = append(code, sysc(135, 25, 0, fastData, fastData+8, 8)...) // SIG_BLOCK set, old
	code = append(code, sysc(96, 26, 0xABCD)...)                      // set_tid_address
	code = append(code, sysc(135, 27, 2, fastData+16, 0, 8)...)       // SIG_SETMASK ~0
	code = append(code, sysc(135, -1, 1, fastData+24, 0, 8)...)       // 1: SIG_UNBLOCK of the pending one
	code = append(code, sysc(135, -1, 0, fastBad, 0, 8)...)           // 2: a bad set
	code = append(code, sysc(135, -1, 0, 0, fastLazy+8, 8)...)        // 3: oldset not mapped yet
	code = append(code, sysc(135, -1, 0, fastData, fastRO, 8)...)     // 4: oldset read-only
	code = append(code, movImm64(1, 0xFFFF_FFFF_FFE0_1100)...)        // 5: the area itself, as the set
	code = append(code, arm64.MOVZ(0, 0, 0), arm64.MOVZ(2, 0, 0), arm64.MOVZ(8, 135, 0), arm64.SVC(0))
	code = append(code, sysc(93, -1, 0)...) // 6: exit
	if err := as.Poke(fastCode, arm64.Words(code...)); err != nil {
		t.Fatal(err)
	}
	var d [32]byte
	le := binary.LittleEndian
	le.PutUint64(d[0:], 0x5)         // set: SIGHUP, SIGQUIT
	le.PutUint64(d[8:], 0xDEAD)      // old
	le.PutUint64(d[16:], ^uint64(0)) // all
	le.PutUint64(d[24:], sigInt)
	if err := as.Poke(fastData, d[:]); err != nil {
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
		t.Skip("no fast path")
	}
	v.SetRoot(as.TTBR0())
	if err := v.ResumeAt(fastCode, 0); err != nil {
		t.Fatal(err)
	}
	ids := vm.FastIDs{PID: fastPID, TID: fastTID, UID: fastUID, EUID: fastEUID, GID: fastGID, EGID: fastEGID}
	f.Set(true, ids, sigInt, sigInt) // SIGINT blocked and pending
	var calls int
	for i := 0; i < 40; i++ {
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		mask := f.Mask()
		switch tr.Kind {
		case vm.TrapPageFault:
			if tr.Addr>>12 == fastLazy>>12 || tr.Addr>>12 == fastRO>>12 {
				t.Fatalf("fault at %#x: the fast path's accesses must not fault as the user's", tr.Addr)
			}
			if res := as.HandleFault(tr.Addr, tr.Write, tr.Exec); res != mm.FaultHandled {
				t.Fatalf("fault at %#x: %v", tr.Addr, res)
			}
			v.Resume(&tr)
			f.Set(true, ids, mask, sigInt)
			continue
		case vm.TrapSyscall:
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info)
		}
		calls++
		var g vm.Regs
		if err := v.GetRegs(&g); err != nil {
			t.Fatal(err)
		}
		if g.X[9] != 0x9999 || g.X[4] != 0x4444 || g.X[5] != 0x5555 {
			t.Fatalf("call %d: x4 %#x x5 %#x x9 %#x changed", calls, g.X[4], g.X[5], g.X[9])
		}
		if g.PC != tr.PC+4 {
			t.Fatalf("call %d: pc %#x, the svc at %#x", calls, g.PC, tr.PC)
		}
		for i, a := range tr.Args[:4] {
			if g.X[i] != a {
				t.Fatalf("call %d: x%d %#x, args %#x", calls, i, g.X[i], tr.Args)
			}
		}
		ok := tr.Nr == 135
		switch calls {
		case 1:
			ok = ok && tr.Args[0] == 1
			want := [9]uint64{fastPID, fastTID, fastUID, fastEUID, fastGID, fastEGID, 0, fastTID, 0}
			got := [9]uint64{g.X[19], g.X[20], g.X[21], g.X[22], g.X[23], g.X[24], g.X[25], g.X[26], g.X[27]}
			if got != want {
				t.Fatalf("x19-x27 %v, want %v", got, want)
			}
			if want := ^uint64(0) &^ sigKillSt; mask != want {
				t.Fatalf("mask %#x after SIG_SETMASK ~0, want %#x", mask, want)
			}
			if a, ok := f.TIDAddress(); !ok || a != 0xABCD {
				t.Fatalf("set_tid_address %#x %v", a, ok)
			}
			var o [8]byte
			as.CopyIn(fastData+8, o[:])
			if le.Uint64(o[:]) != sigInt {
				t.Fatalf("old mask %#x, want SIGINT", le.Uint64(o[:]))
			}
		case 2:
			ok = ok && tr.Args[1] == fastBad
		case 3:
			ok = ok && tr.Args[2] == fastLazy+8
		case 4:
			ok = ok && tr.Args[2] == fastRO
		case 5:
			ok = ok && tr.Args[1] == 0xFFFF_FFFF_FFE0_1100
		case 6:
			if tr.Nr != 93 {
				t.Fatalf("system call %d %#x, want exit", tr.Nr, tr.Args)
			}
			return
		}
		if !ok {
			t.Fatalf("call %d: system call %d %#x", calls, tr.Nr, tr.Args)
		}
		if calls > 1 && mask != ^uint64(0)&^sigKillSt {
			t.Fatalf("call %d: mask %#x changed", calls, mask)
		}
		if _, ok := f.TIDAddress(); ok {
			t.Fatalf("call %d: set_tid_address again", calls)
		}
		v.ReturnSyscall(&tr, 0)
		f.Set(true, ids, mask, sigInt)
	}
	t.Fatal("too many exits")
}

// TestHVFFastSyscallsOff: with the fast path off (strace), every system call
// reaches the host.
func TestHVFFastSyscallsOff(t *testing.T) {
	m, as := fastMachine(t)
	var code []uint32
	code = append(code, sysc(172, -1)...)
	code = append(code, sysc(135, -1, 0, fastData, 0, 8)...)
	code = append(code, sysc(93, -1, 0)...)
	if err := as.Poke(fastCode, arm64.Words(code...)); err != nil {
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
		t.Skip("no fast path")
	}
	v.SetRoot(as.TTBR0())
	v.ResumeAt(fastCode, 0)
	var nrs []uint64
	for i := 0; i < 20 && len(nrs) < 3; i++ {
		f.Set(false, vm.FastIDs{PID: 1}, 0, 0)
		var tr vm.Trap
		if err := v.Run(i == 0, &tr); err != nil {
			t.Fatal(err)
		}
		switch tr.Kind {
		case vm.TrapPageFault:
			as.HandleFault(tr.Addr, tr.Write, tr.Exec)
			v.Resume(&tr)
		case vm.TrapSyscall:
			nrs = append(nrs, tr.Nr)
			v.ReturnSyscall(&tr, 7)
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info)
		}
	}
	if len(nrs) != 3 || nrs[0] != 172 || nrs[1] != 135 || nrs[2] != 93 {
		t.Fatalf("system calls %v", nrs)
	}
}

// TestHVFFastSyscallCancel: a guest that only calls getpid is in the fast
// path most of the time; a cancel there must still make Run return, and the
// guest go on where it was.
func TestHVFFastSyscallCancel(t *testing.T) {
	m, as := fastMachine(t)
	var code []uint32
	code = append(code, movImm(24, fastPID)...)
	code = append(code, arm64.MOVZ(19, 0, 0))
	loop := len(code)
	code = append(code,
		arm64.MOVZ(8, 172, 0), arm64.SVC(0),
		0xEB18001F,        // cmp x0, x24
		0x54000001|(3<<5), // b.ne +12
		0x91000673,        // add x19, x19, #1
		arm64.B(int32(4*(loop-(len(code)+5)))), // b loop
	)
	code = append(code, sysc(93, -1)...) // x0: what getpid said
	if err := as.Poke(fastCode, arm64.Words(code...)); err != nil {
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
		t.Skip("no fast path")
	}
	v.SetRoot(as.TTBR0())
	v.ResumeAt(fastCode, 0)
	// One cancel per Run, some time into it. Half of them stop the vCPU
	// at EL1, in the vector or the fast path. One that is lost leaves the
	// guest running getpid: the watchdog notices, and cancels until the
	// Run returns.
	kick := make(chan struct{}, 1)
	var lost atomic.Int32
	done := make(chan struct{})
	defer func() { close(kick); <-done }()
	go func() {
		defer close(done)
		for range kick {
			time.Sleep(time.Duration(rand.IntN(100)) * time.Microsecond)
			v.Cancel()
		}
	}()
	var running atomic.Int64 // when the Run began, while it runs
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			if r := running.Load(); r != 0 && time.Since(time.Unix(0, r)) > time.Second {
				lost.Add(1)
				v.Cancel()
			}
		}
	}()
	var last uint64
	canceled := 0
	deadline := time.Now().Add(20 * time.Second)
	for canceled < 500 {
		if time.Now().After(deadline) {
			t.Fatalf("%d cancels in 20 s", canceled)
		}
		if lost.Load() != 0 {
			t.Fatalf("a cancel was lost after %d", canceled)
		}
		select {
		case kick <- struct{}{}:
		default:
		}
		f.Set(true, vm.FastIDs{PID: fastPID}, 0, 0)
		var tr vm.Trap
		running.Store(time.Now().UnixNano())
		err := v.Run(canceled == 0 && last == 0, &tr)
		running.Store(0)
		if errors.Is(err, vm.ErrCanceled) {
			canceled++
			var g vm.Regs
			if err := v.GetRegs(&g); err != nil {
				t.Fatal(err)
			}
			if g.PC < fastCode || g.PC >= fastCode+uint64(4*len(code)) || g.PSTATE&0xF != 0 {
				t.Fatalf("canceled at pc %#x pstate %#x", g.PC, g.PSTATE)
			}
			if g.X[19] < last {
				t.Fatalf("x19 went back from %d to %d", last, g.X[19])
			}
			last = g.X[19]
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		switch tr.Kind {
		case vm.TrapPageFault:
			as.HandleFault(tr.Addr, tr.Write, tr.Exec)
			v.Resume(&tr)
		case vm.TrapSyscall:
			t.Fatalf("system call %d %#x after %d getpids", tr.Nr, tr.Args, last)
		default:
			t.Fatalf("trap %d (%s)", tr.Kind, tr.Info)
		}
	}
	if lost.Load() != 0 {
		t.Fatal("a cancel was lost")
	}
	if last < 1000 {
		t.Fatalf("%d getpids", last)
	}
	t.Logf("%d cancels, %d getpids", canceled, last)
}
