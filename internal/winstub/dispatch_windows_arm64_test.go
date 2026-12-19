package winstub

import (
	"encoding/binary"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Probes of passing an exception on to the stub (PassOn), which the stub
// backend does not do, and why (docs/windows-without-whp.md): the kernel
// writes the context and the exception record 7 KB below the guest's SP,
// where a Go program (goroutine stacks of 8 KB, signals on their own
// stack) may have something.

// patchDispatcher makes the stub's KiUserExceptionDispatcher run ws.
func (p *probe) patchDispatcher(ws ...uint32) uint64 {
	k := ntdll.NewProc("KiUserExceptionDispatcher")
	if err := k.Find(); err != nil {
		p.t.Fatal(err)
	}
	a := uint64(k.Addr())
	b := make([]byte, 4*len(ws))
	for i, w := range ws {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	var old uint32
	if err := windows.VirtualProtectEx(p.s.Proc, uintptr(a), uintptr(len(b)), windows.PAGE_EXECUTE_READWRITE, &old); err != nil {
		p.t.Fatal(err)
	}
	if err := windows.WriteProcessMemory(p.s.Proc, uintptr(a), &b[0], uintptr(len(b)), nil); err != nil {
		p.t.Fatal(err)
	}
	windows.VirtualProtectEx(p.s.Proc, uintptr(a), uintptr(len(b)), old, &old)
	FlushICache(p.s.Proc, a, uint64(len(b)))
	return a
}

// Where the context goes, and what the thread has, when an exception is
// passed on.
func TestProbeDispatch(t *testing.T) {
	p := newProbe(t)
	disp := p.patchDispatcher(0xD53BD040, 0x910003E1, insnBrk) // mrs x0, tpidr_el0; mov x1, sp; brk
	p.code(0, msrTPX3, 0xF9400020, insnBrk)                    // msr tpidr_el0, x3; ldr x0, [x1]; brk
	// The stack: 16 KB of the section at 0x410000.
	const stackVA, stackOff = 0x410000, 16384
	for i := uint64(0); i < 4; i++ {
		p.mapPage(stackVA+i*4096, stackOff+i*4096, windows.PAGE_READWRITE)
	}
	sp := uint64(stackVA + 16384 - 64)
	p.ctx.Sp = sp
	ev := p.run(codeVA, map[int]uint64{1: unmapped, 3: 0x1234, 5: 0x5555})
	if ev.Code != StatusAccessViol || ev.Addr != codeVA+4 || !ev.FirstChance {
		t.Fatalf("got %#x at %#x (first %v)", ev.Code, ev.Addr, ev.FirstChance)
	}
	if err := p.s.PassOn(); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := p.s.Next(10 * time.Second)
	if err != nil || !ok {
		t.Fatalf("no event: %v", err)
	}
	if ev.Code != StatusBreakpoint || ev.Addr != disp+8 {
		t.Fatalf("got %#x at %#x (first %v)", ev.Code, ev.Addr, ev.FirstChance)
	}
	if err := GetContext(p.s.Thread, p.ctx, CtxAll); err != nil {
		t.Fatal(err)
	}
	dsp := p.ctx.X[1]
	t.Logf("at the dispatcher: TPIDR_EL0 %#x, sp %#x below the guest's", p.ctx.X[0], sp-dsp)
	if p.ctx.X[0] != 0x1234 {
		t.Errorf("TPIDR_EL0 %#x, want 0x1234 (kept)", p.ctx.X[0])
	}
	// The context at sp (CONTEXT: x0 at 8, pc at 0x108), the exception
	// record after it.
	le := binary.LittleEndian
	at := func(o uint64) uint64 { return le.Uint64(p.mem[stackOff+dsp-stackVA+o:]) }
	if at(8+5*8) != 0x5555 || at(0x108) != codeVA+4 || uint32(at(0x3B0)) != StatusAccessViol {
		t.Errorf("x5 %#x pc %#x status %#x", at(8+5*8), at(0x108), uint32(at(0x3B0)))
	}
}

// An exception passed on where the stack cannot take the context comes
// back to the debugger, a second time, as it was.
func TestProbeDispatchNoStack(t *testing.T) {
	p := newProbe(t)
	p.patchDispatcher(insnBrk)
	p.code(0, 0xF9400020, insnBrk) // ldr x0, [x1]
	p.ctx.Sp = unmapped + 0x8000
	p.run(codeVA, map[int]uint64{1: unmapped})
	if err := p.s.PassOn(); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := p.s.Next(10 * time.Second)
	if err != nil || !ok {
		t.Fatalf("no event: %v", err)
	}
	if err := GetContext(p.s.Thread, p.ctx, CtxAll); err != nil {
		t.Fatal(err)
	}
	if ev.Code != StatusAccessViol || ev.FirstChance || p.ctx.Pc != codeVA || p.ctx.Sp != unmapped+0x8000 {
		t.Errorf("got %#x at %#x (first %v), pc %#x sp %#x", ev.Code, ev.Addr, ev.FirstChance, p.ctx.Pc, p.ctx.Sp)
	}
}
