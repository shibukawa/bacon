package vm

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/winstub"
	"github.com/shibukawa/bacon/internal/xlate"
)

// System calls without debug events (see stub_fast_arm64.go). A debug
// event costs about 25 µs (much more on a CI runner). The window's common
// code stores the registers in the stub's block, a page of its own that
// its windows map at winData, rings bacon (NtSetEvent on an event that
// bacon waits for with the debug object) and waits: it spins a little,
// then sleeps on another event (NtWaitForSingleObject). NT system calls
// clear TPIDR_EL0 and need not keep the vector registers: the common code
// keeps them in the block too. If the kernel changes more than x0 (a signal
// to deliver, execve), bacon tells the thread to stop (fastStop), at a
// breakpoint, and gives it the whole state.
const (
	fbBell = fbHdr      // the stub's handle of the event that rings bacon
	fbWake = fbHdr + 8  // the stub's handle of the event that wakes it
	fbTLS  = fbHdr + 16 // its TPIDR_EL0
	fbFPCR = 312
	fbFPSR = fbFPCR + 8
	fbV    = 512 // q0..q31

	fastStop = 3 // bacon: stop at the breakpoint, for the whole state
)

var _ = [1]int{}[fbFPCR-(fbSleep+4)] // after the shared fields

// fastCommon is the code that the slots call, with the numbers of
// NtSetEvent and NtWaitForSingleObject. The slot made a frame of 48 bytes,
// xlate.SyscallFrame below the guest's SP, with its x16 and x30 at [sp]; x30
// is the address in the slot to return to. Only the slot's store and the
// first one here may fault on the guest's stack, and the one to the frame
// on the way back (windowFault).
func fastCommon(setEvent, wait uint16) []uint32 {
	var a asm
	a.emit(stp(0, 1, 31, 32))
	a.emit(mrsNZCV(0))
	a.emit(stp(0, 30, 31, 16))
	a.adr(1, "block")
	for r := 2; r < 16; r += 2 {
		a.emit(stp(r, r+1, 1, fbX+8*r))
	}
	a.emit(str(17, 1, fbX+8*17))
	for r := 18; r < 30; r += 2 {
		a.emit(stp(r, r+1, 1, fbX+8*r))
	}
	a.emit(ldp(0, 16, 31, 32)) // the guest's x0, x1
	a.emit(stp(0, 16, 1, fbX))
	a.emit(ldp(0, 16, 31, 0)) // its x16, x30
	a.emit(str(0, 1, fbX+8*16))
	a.emit(str(16, 1, fbX+8*30))
	a.emit(addImm(0, 31, xlate.SyscallFrame))
	a.emit(str(0, 1, fbSP))
	a.emit(ldp(0, 16, 31, 16)) // NZCV, the return address
	a.emit(stp(0, 16, 1, fbNZCV))
	a.emit(mov(19, 1))
	a.emit(mrsTPIDR(0))
	a.emit(str(0, 19, fbTLS))
	a.emit(mrsFPCR(0))
	a.emit(str(0, 19, fbFPCR))
	a.emit(mrsFPSR(0))
	a.emit(str(0, 19, fbFPSR))
	a.emit(addImm(1, 19, fbV))
	for q := 0; q < 32; q += 2 {
		a.emit(stpQ(q, q+1, 1, 16*q))
	}
	a.emit(arm64.MOVZ(0, fastCall, 0))
	a.emit(stlrW(0, 19))
	// NtSetEvent(bell, NULL).
	a.emit(ldr(0, 19, fbBell))
	a.emit(arm64.MOVZ(1, 0, 0))
	a.emit(arm64.SVC(setEvent))
	a.emit(arm64.MOVZ(20, fastSpin, 0))
	a.label("wait")
	a.emit(ldarW(0, 19))
	a.emit(cmpWImm(0, fastDone))
	a.bcond(condEQ, "done")
	a.emit(cmpWImm(0, fastStop))
	a.bcond(condEQ, "stop")
	a.emit(subsImm(20, 20, 1))
	a.bcond(condNE, "wait")
	// Sleep, with the flag set first, so that bacon wakes it (finishCall):
	// either it sees the flag, or the thread sees the state.
	a.emit(addImm(1, 19, fbSleep))
	a.emit(arm64.MOVZ(0, 1, 0))
	a.emit(stlrW(0, 1))
	a.emit(dmbISH)
	a.emit(ldarW(0, 19))
	a.emit(cmpWImm(0, fastCall))
	a.bcond(condNE, "awake")
	// NtWaitForSingleObject(wake, FALSE, NULL). The event may have been
	// set for an earlier call: the state is looked at again.
	a.emit(ldr(0, 19, fbWake))
	a.emit(arm64.MOVZ(1, 0, 0))
	a.emit(arm64.MOVZ(2, 0, 0))
	a.emit(arm64.SVC(wait))
	a.label("awake")
	a.emit(addImm(1, 19, fbSleep))
	a.emit(stlrW(31, 1))
	a.emit(arm64.MOVZ(20, 1, 0))
	a.b("wait")
	a.label("stop")
	a.emit(insnBrkF000)
	a.label("done")
	// Everything comes from the block: what is below the guest's SP may
	// have changed in the call (a vfork's child runs on this stack).
	a.emit(addImm(1, 19, fbV))
	for q := 0; q < 32; q += 2 {
		a.emit(ldpQ(q, q+1, 1, 16*q))
	}
	a.emit(ldr(0, 19, fbFPCR))
	a.emit(msrFPCR(0))
	a.emit(ldr(0, 19, fbFPSR))
	a.emit(msrFPSR(0))
	a.emit(ldr(0, 19, fbTLS))
	a.emit(msrTPIDR(0))
	// The slot reloads x16 and x30 from the frame: they are written there
	// again.
	a.emit(ldr(0, 19, fbX+8*16))
	a.emit(ldr(1, 19, fbX+8*30))
	a.emit(stp(0, 1, 31, 0))
	a.emit(ldr(0, 19, fbNZCV))
	a.emit(msrNZCV(0))
	a.emit(ldr(30, 19, fbRet))
	for r := 0; r < 16; r += 2 {
		a.emit(ldp(r, r+1, 19, fbX+8*r))
	}
	a.emit(ldr(17, 19, fbX+8*17))
	a.emit(ldr(18, 19, fbX+8*18))
	for r := 20; r < 30; r += 2 {
		a.emit(ldp(r, r+1, 19, fbX+8*r))
	}
	a.emit(stlrW(31, 19)) // idle
	a.emit(ldr(19, 19, fbX+8*19))
	a.emit(ret)
	a.at("block", winData)
	fastDoneAt = uint64(a.labels["done"])
	fastStopAt = uint64(a.labels["stop"])
	w := a.done()
	fastEnd = uint64(4 * len(w))
	return w
}

// Where in the window the thread stops for bacon (fastStop).
var fastStopAt uint64

func stpQ(t1, t2, n, imm int) uint32 {
	return 0xAD000000 | uint32(imm/16)&0x7F<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t1)
}
func ldpQ(t1, t2, n, imm int) uint32 {
	return 0xAD400000 | uint32(imm/16)&0x7F<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t1)
}
func mrsTPIDR(t int) uint32 { return 0xD53BD040 | uint32(t) }
func msrTPIDR(t int) uint32 { return 0xD51BD040 | uint32(t) }
func mrsFPCR(t int) uint32  { return 0xD53B4400 | uint32(t) }
func msrFPCR(t int) uint32  { return 0xD51B4400 | uint32(t) }
func mrsFPSR(t int) uint32  { return 0xD53B4420 | uint32(t) }
func msrFPSR(t int) uint32  { return 0xD51B4420 | uint32(t) }

func localICache(b []byte) {
	winstub.FlushICache(windows.CurrentProcess(), uint64(uintptr(unsafe.Pointer(&b[0]))), uint64(len(b)))
}

// initFast makes the windows' code, if the system calls it needs are found.
func (sm *stubMachine) initFast() {
	if stubSlowCalls {
		return
	}
	set, err1 := winstub.SyscallNumber("NtSetEvent")
	wait, err2 := winstub.SyscallNumber("NtWaitForSingleObject")
	if err1 != nil || err2 != nil {
		return
	}
	if sm.fast.init(fastCommon(set, wait)) != nil {
		sm.fast.mem = nil
	}
}

// initBlock makes the stub's block and its events.
func (s *stubProc) initBlock() error {
	if s.sm.fast.mem == nil {
		return nil
	}
	var err error
	if s.blkMem, s.blk, err = newSharedMem(blockSize); err != nil {
		return err
	}
	for _, e := range []*windows.Handle{&s.bellEv, &s.wakeEv} {
		if *e, err = windows.CreateEvent(nil, 0, 0, nil); err != nil {
			return err
		}
	}
	le := binary.LittleEndian
	for i, e := range []windows.Handle{s.bellEv, s.wakeEv} {
		h, err := s.stub.Duplicate(e)
		if err != nil {
			return err
		}
		le.PutUint64(s.blk[fbBell+8*i:], uint64(h))
	}
	return nil
}

func (s *stubProc) closeBlock() {
	if s.blk != nil {
		freeSharedMem(s.blkMem, s.blk)
		s.blk = nil
	}
	for _, e := range []windows.Handle{s.bellEv, s.wakeEv} {
		if e != 0 {
			windows.CloseHandle(e)
		}
	}
}

// block is the stub's block.
func (s *stubProc) block() []byte { return s.blk }

// lowWindow is where the window of an executable at low addresses goes,
// which no other window reaches: just after it, where the heap would begin
// (mm.windower). Programs that are not PIE (static C, Go) are there.
func lowWindow(end uint64) (addr, size uint64) {
	w := (end + blockMask) &^ blockMask
	if end < lowLo || w+winSize > lowHi {
		return 0, 0
	}
	return w, winSize
}

// fastWindows returns where the windows of an address space go: above its
// mmap area, and below its PIE base or after an executable at low addresses
// (lowWindow), where the stub can map them (0: none).
func fastWindows(as any) [2]uint64 {
	l, ok := as.(interface {
		PIEBase() uint64
		MmapTop() uint64
		Window() uint64
	})
	if !ok {
		return [2]uint64{}
	}
	wins := [2]uint64{(l.MmapTop() + blockMask) &^ blockMask, l.PIEBase()&^blockMask - winSize}
	if w := l.Window(); w != 0 {
		wins[1] = w
	}
	for i, w := range wins {
		in := func(lo, hi uint64) bool { return w >= lo && w <= hi-winSize }
		if !in(lowLo, lowHi) && !in(highLo, engineLo) {
			wins[i] = 0
		}
	}
	return wins
}

// mapWindows maps the windows of p's address space into the stub, once
// per address space: the code, the stub's block, the slots.
func (s *stubProc) mapWindows(v *VCPU) {
	if s.blk == nil {
		return
	}
	wins := fastWindows(v.TLB)
	if wins == s.wins && s.winsMapped || wins == [2]uint64{} {
		return
	}
	s.unmapWindows()
	fw, proc := &s.sm.fast, s.stub.Proc
	for _, w := range wins {
		if w == 0 {
			continue
		}
		for _, r := range [...]struct {
			off, size uint64
			sec       windows.Handle
			secOff    uint64
			prot      uint32
		}{
			{0, winData, fw.entry, 0, pageRX},
			{winData, blockSize, s.blkMem, 0, pageRW},
			{winSlots, winSize - winSlots, fw.entry, winSlots, pageRX},
		} {
			winstub.Split(proc, w+r.off, r.size)
			if err := winstub.MapView(r.sec, proc, w+r.off, r.size, r.secOff, r.prot); err != nil {
				if stubTrace {
					fmt.Fprintf(os.Stderr, "stub %d: window at %#x: %v (%s)\n", s.pid, w+r.off, err, winstub.Query(proc, w+r.off))
				}
				s.unmapWindows()
				return
			}
			s.winViews = append(s.winViews, w+r.off)
		}
	}
	s.wins, s.winsMapped = wins, true
}

func (s *stubProc) unmapWindows() {
	for _, v := range s.winViews {
		winstub.UnmapView(s.stub.Proc, v)
	}
	s.winViews = s.winViews[:0]
	s.wins, s.winsMapped = [2]uint64{}, false
}

// callSite returns the svc of a call of the common code that returns to
// ret, in a slot.
func (s *stubProc) callSite(ret uint64) (uint64, bool) {
	if site, ok := s.slotSite(ret - 8); ok {
		return site.svc, true
	}
	return 0, false
}

// vFromBlock puts the vector registers that the thread keeps in the block
// during a call in c.
func (s *stubProc) vFromBlock(p *ipVP) {
	b, c := s.blk, &p.cpu
	le := binary.LittleEndian
	for i := range c.V {
		c.V[i] = [2]uint64{le.Uint64(b[fbV+16*i:]), le.Uint64(b[fbV+16*i+8:])}
	}
	c.FPCR, c.FPSR = le.Uint64(b[fbFPCR:]), le.Uint64(b[fbFPSR:])
	p.vStale = false
}

// finishCall lets the parked thread return from its system call with x0.
func (s *stubProc) finishCall(x0 uint64) error {
	b := s.blk
	binary.LittleEndian.PutUint64(b[fbX:], x0)
	blockState(b).Store(fastDone)
	s.parked = nil
	if (*atomic.Uint32)(unsafe.Pointer(&b[fbSleep])).Load() != 0 {
		return windows.SetEvent(s.wakeEv)
	}
	return nil
}

// stopCall makes the parked thread stop at the breakpoint in the window, to
// be given the whole state.
func (s *stubProc) stopCall() error {
	b := s.blk
	blockState(b).Store(fastStop)
	s.parked = nil
	if err := windows.SetEvent(s.wakeEv); err != nil {
		return err
	}
	ev, _, err := s.stub.Await(-1)
	for err == nil && ev.Code == winstub.StatusSingleStep && inWindows(s.wins, ev.Addr) {
		// A step armed for a cancel, which came late.
		if err = s.unstep(); err == nil {
			ev, _, err = s.stub.Await(-1)
		}
	}
	if err != nil {
		return err
	}
	if ev.Code != winstub.StatusBreakpoint || !s.atStop(ev.Addr) {
		return fmt.Errorf("%w: exception %#x at %#x while it stopped in a system call", errStubBroken, ev.Code, ev.Addr)
	}
	blockState(b).Store(fastIdle)
	s.tlsSet = false // cleared by the system call it slept in
	return nil
}

func (s *stubProc) atStop(pc uint64) bool {
	for _, w := range s.wins {
		if w != 0 && pc == w+fastStopAt {
			return true
		}
	}
	return false
}

// handleInWindow deals with an exception of the thread in a window.
func (s *stubProc) handleInWindow(v *VCPU, p *ipVP, e stubExc) (*a64.Exception, error) {
	if e.kind == excFault && !inWindows(s.wins, e.addr) {
		if x, ok := s.windowFault(v, p, e.addr); ok {
			return x, nil
		}
	}
	return nil, fmt.Errorf("%w: exception %d at %#x in the system call path at %#x", errStubBroken, e.kind, e.addr, p.cpu.PC)
}
