package winstub

import (
	"encoding/binary"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Probes of what the stub backend relies on (docs/windows-without-whp.md).

var probeRanges = []Range{{0x10000, 0x7FFE0000}, {4 << 40, 0x7EE0_0000_0000}}

const (
	insnBrk   = 0xD43E0000 // brk #0xF000
	codeVA    = 0x400000
	dataVA    = 0x401000
	unmapped  = 0x500000
	highCode  = 0x2AAA_AAAA_0000
	sectSize  = 64 << 10
	bneOp     = 0x54000001
	cmpX18X3  = 0xEB03025F
	cmpX6X3   = 0xEB0300DF
	mrsX6TP   = 0xD53BD046
	msrTPX3   = 0xD51BD043
	movX18X3  = 0xAA0303F2
	subsX4    = 0xF1000484
	movX0Zero = 0xAA1F03E0
	movX1X9   = 0xAA0903E1
)

func bne(off int32) uint32 { return bneOp | uint32(off/4)&0x7FFFF<<5 }

// svcOf returns the system call number of an ntdll function (svc #n; ret).
func svcOf(t *testing.T, name string) uint32 {
	p := ntdll.NewProc(name)
	if err := p.Find(); err != nil {
		t.Fatal(err)
	}
	a := p.Addr()
	w := **(**uint32)(unsafe.Pointer(&a))
	if w&0xFFE0001F != 0xD4000001 {
		t.Fatalf("%s starts with %#x, not svc", name, w)
	}
	return w >> 5 & 0xFFFF
}

type probe struct {
	t    *testing.T
	s    *Stub
	sec  windows.Handle
	mem  []byte
	ctx  *Context
	exec time.Duration
}

func newProbe(t *testing.T) *probe {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	s, err := StartStub(exe, probeRanges)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stub started in %v", time.Since(t0))
	t.Cleanup(s.Kill)
	sec, err := NewSection(sectSize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.CloseHandle(sec) })
	a, err := windows.MapViewOfFile(sec, windows.FILE_MAP_WRITE|windows.FILE_MAP_READ, 0, 0, sectSize)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { windows.UnmapViewOfFile(a) })
	p := &probe{t: t, s: s, sec: sec, mem: unsafe.Slice(*(**byte)(unsafe.Pointer(&a)), sectSize), ctx: NewContext()}
	p.mapPage(codeVA, 0, windows.PAGE_EXECUTE_READ)
	p.mapPage(dataVA, 4096, windows.PAGE_READWRITE)
	if err := GetContext(s.Thread, p.ctx, CtxAll); err != nil {
		t.Fatal(err)
	}
	t.Logf("at the loader's breakpoint: pc %#x sp %#x x18 %#x", p.ctx.Pc, p.ctx.Sp, p.ctx.X[18])
	return p
}

func (p *probe) mapPage(va, off uint64, prot uint32) {
	if err := Split(p.s.Proc, va, 4096); err != nil {
		p.t.Fatal(err)
	}
	if err := MapView(p.sec, p.s.Proc, va, 4096, off, prot); err != nil {
		p.t.Fatal(err)
	}
}

func (p *probe) code(off int, ws ...uint32) {
	for i, w := range ws {
		binary.LittleEndian.PutUint32(p.mem[off+4*i:], w)
	}
	FlushICache(p.s.Proc, codeVA, 4096)
}

// run runs the thread from pc with regs (x0.. as given) and waits for its
// exception.
func (p *probe) run(pc uint64, regs map[int]uint64) *Event {
	p.ctx.Pc = pc
	for r, v := range regs {
		p.ctx.X[r] = v
	}
	if err := SetContext(p.s.Thread, p.ctx, CtxControl|CtxInteger|CtxX18); err != nil {
		p.t.Fatal(err)
	}
	t0 := time.Now()
	if err := p.s.Go(); err != nil {
		p.t.Fatal(err)
	}
	ev, ok, err := p.s.Next(60 * time.Second)
	p.exec = time.Since(t0)
	if err != nil || !ok {
		p.t.Fatalf("no exception: %v", err)
	}
	if err := GetContext(p.s.Thread, p.ctx, CtxAll); err != nil {
		p.t.Fatal(err)
	}
	return ev
}

func TestProbeBasics(t *testing.T) {
	p := newProbe(t)
	p.code(0, 0xD2800540, 0xF9000020, insnBrk) // mov x0, #42; str x0, [x1]; brk
	ev := p.run(codeVA, map[int]uint64{1: dataVA})
	t.Logf("event %+v pc %#x", *ev, p.ctx.Pc)
	if ev.Code != StatusBreakpoint || ev.Addr != codeVA+8 {
		t.Fatalf("got %#x at %#x", ev.Code, ev.Addr)
	}
	if got := binary.LittleEndian.Uint64(p.mem[4096:]); got != 42 {
		t.Fatalf("stored %d", got)
	}

	// Round trips: the brk again and again.
	const n = 2000
	t0 := time.Now()
	for i := 0; i < n; i++ {
		if err := p.s.Go(); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := p.s.Next(5 * time.Second); err != nil || !ok {
			t.Fatal(err)
		}
	}
	t.Logf("round trip (brk, continue): %v", time.Since(t0)/n)
	t0 = time.Now()
	for i := 0; i < n; i++ {
		if err := SetContext(p.s.Thread, p.ctx, CtxControl|CtxInteger); err != nil {
			t.Fatal(err)
		}
		if err := p.s.Go(); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := p.s.Next(5 * time.Second); err != nil || !ok {
			t.Fatal(err)
		}
		if err := GetContext(p.s.Thread, p.ctx, CtxControl|CtxInteger); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("round trip with set and get context: %v", time.Since(t0)/n)

	// Faults.
	p.code(16, 0xF9400040, insnBrk, 0xF9000040, insnBrk) // ldr x0, [x2]; brk; str x0, [x2]; brk
	for _, c := range []struct {
		pc   uint64
		kind uint64
	}{{codeVA + 16, 0}, {codeVA + 24, 1}, {unmapped, 8}} {
		ev := p.run(c.pc, map[int]uint64{2: unmapped + 8})
		want := uint64(unmapped + 8)
		if c.kind == 8 {
			want = unmapped
		}
		t.Logf("fault: code %#x at %#x info %#x", ev.Code, ev.Addr, ev.Info)
		if ev.Code != StatusAccessViol || ev.Info != [2]uint64{c.kind, want} {
			t.Errorf("fault at %#x: code %#x info %#x", c.pc, ev.Code, ev.Info)
		}
	}
	// Other breakpoints, an undefined instruction, mrs ctr_el0, dc zva.
	p.code(48, 0xD4200000, 0xD4205C00, 0x00000000, 0xD53B0020, 0xD50B7420|2, insnBrk)
	for _, pc := range []uint64{codeVA + 48, codeVA + 52, codeVA + 56, codeVA + 60, codeVA + 64} {
		ev := p.run(pc, map[int]uint64{2: dataVA})
		t.Logf("at %#x: code %#x at %#x (pc %#x)", pc, ev.Code, ev.Addr, p.ctx.Pc)
	}
	// High addresses.
	if err := Split(p.s.Proc, highCode, 4096); err != nil {
		t.Fatal(err)
	}
	if err := MapView(p.sec, p.s.Proc, highCode, 4096, 0, windows.PAGE_EXECUTE_READ); err != nil {
		t.Fatal(err)
	}
	ev = p.run(highCode, map[int]uint64{1: dataVA})
	if ev.Code != StatusBreakpoint || ev.Addr != highCode+8 {
		t.Fatalf("high: got %#x at %#x", ev.Code, ev.Addr)
	}
}

// TestProbeRegisters checks that x18 and TPIDR_EL0 keep the guest's values
// across preemption and system calls.
func TestProbeRegisters(t *testing.T) {
	p := newProbe(t)
	const magic = 0x5A5A_1234_5678_9ABC
	p.code(32,
		msrTPX3, movX18X3,
		cmpX18X3, bne(0x1c), mrsX6TP, cmpX6X3, bne(0x10), subsX4, bne(-0x18),
		insnBrk, insnBrk)
	// The debug object is signaled when an event waits.
	p.ctx.Pc = codeVA + 32
	p.ctx.X[3], p.ctx.X[4] = magic, 3_000_000_000
	if err := SetContext(p.s.Thread, p.ctx, CtxControl|CtxInteger); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if err := p.s.Go(); err != nil {
		t.Fatal(err)
	}
	i, err := WaitAny([]windows.Handle{p.s.Dbg.Handle()}, 60*time.Second)
	t.Logf("WaitAny on the debug object: %d %v after %v", i, err, time.Since(t0))
	ev, ok, err := p.s.Next(60 * time.Second)
	if err != nil || !ok {
		t.Fatal(err)
	}
	GetContext(p.s.Thread, p.ctx, CtxAll)
	t.Logf("loop: %#x at %#x after %v, x4 %d x18 %#x x6 %#x", ev.Code, ev.Addr, time.Since(t0), p.ctx.X[4], p.ctx.X[18], p.ctx.X[6])
	if ev.Addr != codeVA+32+36 {
		t.Errorf("x18 or TPIDR_EL0 changed in the loop")
	}

	for _, name := range []string{"NtYieldExecution", "NtDelayExecution"} {
		n := svcOf(t, name)
		p.code(128,
			msrTPX3, movX18X3,
			movX0Zero, movX1X9, 0xD4000001|n<<5,
			cmpX18X3, bne(0x1c), mrsX6TP, cmpX6X3, bne(0x10), subsX4, bne(-0x24),
			insnBrk, insnBrk)
		binary.LittleEndian.PutUint64(p.mem[4096+64:], uint64(^uint64(10000-1))) // -10000: 1 ms
		count := uint64(20000)
		if name == "NtDelayExecution" {
			count = 200
		}
		ev := p.run(codeVA+128, map[int]uint64{3: magic, 4: count, 9: dataVA + 64})
		t.Logf("%s (svc #%#x) x%d: %#x at %#x after %v, x0 %#x x4 %d x18 %#x x6 %#x", name, n, count, ev.Code, ev.Addr, p.exec, p.ctx.X[0], p.ctx.X[4], p.ctx.X[18], p.ctx.X[6])
		// x18 must survive. TPIDR_EL0 does not on Windows 11 26H1: NT
		// system calls zero it (the fast path restores it after its own).
		if p.ctx.X[18] != magic {
			t.Errorf("%s: x18 changed", name)
		}
		if p.ctx.X[6] != magic {
			t.Logf("%s: TPIDR_EL0 lost", name)
		}
	}
}

// TestProbeTPIDR checks when TPIDR_EL0 is lost: across preemption by other
// busy threads, and across a debug stop.
func TestProbeTPIDR(t *testing.T) {
	p := newProbe(t)
	const magic = 0x5A5A_1234_5678_9ABC
	p.code(32,
		msrTPX3, movX18X3,
		cmpX18X3, bne(0x1c), mrsX6TP, cmpX6X3, bne(0x10), subsX4, bne(-0x18),
		insnBrk, insnBrk)
	// Busy threads on every CPU, twice over, so that the stub's thread is
	// switched out.
	stop := make(chan struct{})
	for i := 0; i < 2*runtimeNumCPU(); i++ {
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for j := 0; j < 1e6; j++ {
				}
			}
		}()
	}
	ev := p.run(codeVA+32, map[int]uint64{3: magic, 4: 6_000_000_000})
	close(stop)
	t.Logf("contended loop: %#x at %#x after %v, x4 %d x6 %#x", ev.Code, ev.Addr, p.exec, p.ctx.X[4], p.ctx.X[6])
	if ev.Addr != codeVA+32+36 {
		t.Errorf("TPIDR_EL0 or x18 lost to preemption")
	}
	// msr; brk; mrs x6; brk.
	p.code(256, msrTPX3, insnBrk, mrsX6TP, insnBrk)
	p.run(codeVA+256, map[int]uint64{3: magic, 6: 0})
	p.ctx.X[6] = 1
	ev = p.run(p.ctx.Pc, nil)
	t.Logf("across a debug stop: x6 %#x", p.ctx.X[6])
	if p.ctx.X[6] != magic {
		t.Errorf("TPIDR_EL0 lost across a debug stop")
	}
	// Waiting on the debug object: after an empty wait, does it block?
	p.code(512, subsX4, bne(-4), insnBrk)
	p.ctx.Pc, p.ctx.X[4] = codeVA+512, 2_000_000_000
	SetContext(p.s.Thread, p.ctx, CtxControl|CtxInteger)
	t0 := time.Now()
	p.s.Go()
	for k := 0; k < 5; k++ {
		i, err := WaitAny([]windows.Handle{p.s.Dbg.Handle()}, 10*time.Second)
		_, ok, _ := p.s.Dbg.Wait(0)
		t.Logf("wait %d: %d %v after %v, event %v", k, i, err, time.Since(t0), ok)
		if ok {
			break
		}
	}
}
func runtimeNumCPU() int { return runtime.NumCPU() }

// TestProbeTPIDRExceptions checks TPIDR_EL0 across an illegal instruction
// and an access violation.
func TestProbeTPIDRExceptions(t *testing.T) {
	p := newProbe(t)
	const magic = 0x5A5A_1234_5678_9ABC
	// msr; udf; mrs x6; brk.  msr; ldr x0, [x2] (unmapped); mrs x6; brk
	p.code(256, msrTPX3, 0, mrsX6TP, insnBrk)
	p.code(272, msrTPX3, 0xF9400040, mrsX6TP, insnBrk)
	for _, pc := range []uint64{codeVA + 256, codeVA + 272} {
		ev := p.run(pc, map[int]uint64{3: magic, 2: unmapped})
		t.Logf("stop %#x at %#x", ev.Code, ev.Addr)
		p.ctx.Pc += 4
		p.ctx.X[6] = 1
		ev = p.run(p.ctx.Pc, nil)
		t.Logf("then %#x at %#x: x6 %#x", ev.Code, ev.Addr, p.ctx.X[6])
	}
}
