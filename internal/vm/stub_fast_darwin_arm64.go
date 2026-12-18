package vm

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/xlate"
)

// System calls without Mach exceptions. A Mach exception costs about 16 µs;
// a guest's svc #0 instead becomes a branch to a slot of its own in a
// window of code that the stub maps near the guest's code. The slot saves
// x16 and x30 on the guest's stack, in a frame some way below SP
// (xlate.SyscallFrame: AArch64 Linux has no red zone, but Go keeps things
// just below SP across a system call) and calls the window's common code,
// which stores the
// registers in the thread's block of shared memory, rings bacon (a Mach
// message, which is cheap next to an exception) and waits: it spins a
// little, then sleeps on the block (ulock). bacon hands the system call to
// the kernel. If the kernel only changes x0 (most calls), bacon writes it
// and wakes the thread, which restores its registers and branches back
// past the svc. Otherwise (a signal to deliver, execve) the thread is
// ended and a new one starts with the whole state.
//
// A branch reaches ±128 MB, so there are two windows in each address
// space: just above its mmap area, where shared libraries are, and just
// below its PIE base, where the program is. Both map the same memory. An
// svc that neither reaches stays a breakpoint.
//
// The thread finds its block by its thread ID (thread_selfid), in a table
// that bacon keeps: TPIDR_EL0 does not survive context switches on macOS,
// and TPIDRRO_EL0 holds the guest's TLS.
const (
	winSize    = 4 << 20
	winData    = 0x4000 // read-write: the table, then the blocks
	winTids    = winData
	winBlocks  = winData + 0x400
	winSlots   = 0xC000 // the slots, 16 bytes each
	fastBlock  = 512
	fastMaxVP  = (winSlots - winBlocks) / fastBlock
	fastReach  = 120 << 20 // how far from a window sites may be
	fastSpin   = 16384     // checks of the block before sleeping
	doorbellID = 0x5C5     // the message of a thread with a system call
	stubBell   = 0x5C50B   // the name of bacon's port in the stub
	brkNoBlock = 0xFA1     // the common code found no block for its thread

	// A block.
	fbState = 0  // fastIdle, fastCall, fastDone
	fbHdr   = 8  // the doorbell message
	fbX     = 32 // x0..x30
	fbSP    = fbX + 31*8
	fbNZCV  = fbSP + 8
	fbRet   = fbNZCV + 8  // the address in the slot to return to
	fbWatch = fbRet + 8   // bacon watches the state: no need to ring
	fbSleep = fbWatch + 4 // the thread sleeps on the state: wake it

	fastIdle = 0
	fastCall = 1
	fastDone = 2
)

// fastWin is the memory of the windows, which every stub of a machine maps
// twice in each address space.
type fastWin struct {
	entry mach.Port
	mem   []byte // ours, writable

	mu    sync.Mutex
	slots map[int64]uint32 // site (from the window) -> slot
	sites []int64          // slot -> site
}

func (fw *fastWin) init() error {
	e, err := mach.NewMemoryEntry(winSize)
	if err != nil {
		return err
	}
	b, err := mach.MapLocal(e, 0, winSize)
	if err != nil {
		mach.Deallocate(e)
		return err
	}
	fw.entry, fw.mem, fw.slots = e, b, map[int64]uint32{}
	code := fastCommon()
	for i, w := range code {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	mach.ICacheInvalidate(unsafe.Pointer(&b[0]), 4*len(code))
	return nil
}

func (fw *fastWin) close() {
	if fw.mem != nil {
		mach.UnmapLocal(fw.mem)
		mach.Deallocate(fw.entry)
	}
}

// slot returns the offset in the window of the slot for the svc at site
// (from the window), made on first use.
func (fw *fastWin) slot(site int64) (int64, bool) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if i, ok := fw.slots[site]; ok {
		return winSlots + int64(i)*16, true
	}
	i := uint32(len(fw.sites))
	off := winSlots + int64(i)*16
	if off+16 > winSize {
		return 0, false
	}
	le := binary.LittleEndian
	b := fw.mem[off : off+16]
	le.PutUint32(b[0:], stpPre(16, 30, 31, -xlate.SyscallFrame))
	le.PutUint32(b[4:], bl(-(off + 4)))
	le.PutUint32(b[8:], ldpPost(16, 30, 31, xlate.SyscallFrame))
	le.PutUint32(b[12:], arm64.B(int32(site+4-(off+12))))
	mach.ICacheInvalidate(unsafe.Pointer(&b[0]), 16)
	fw.slots[site] = i
	fw.sites = append(fw.sites, site)
	return off, true
}

// site returns the svc (from the window) of the slot whose return address
// (from the window) is ret.
func (fw *fastWin) site(ret uint64) (int64, bool) {
	i := (int64(ret) - 8 - winSlots) / 16
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if i < 0 || i >= int64(len(fw.sites)) {
		return 0, false
	}
	return fw.sites[i], true
}

func (fw *fastWin) block(idx uint32) []byte {
	off := winBlocks + int(idx)*fastBlock
	return fw.mem[off : off+fastBlock]
}

func (fw *fastWin) state(idx uint32) *atomic.Uint32 {
	return (*atomic.Uint32)(unsafe.Pointer(&fw.block(idx)[fbState]))
}

// setThread records the thread of VP index idx (0: none).
func (fw *fastWin) setThread(idx uint32, tid uint64) {
	p := (*atomic.Uint64)(unsafe.Pointer(&fw.mem[winTids+8*int(idx)]))
	p.Store(tid)
}

// windows returns where the windows of an address space go: above its mmap
// area and below its PIE base; for a translated program, just below its
// translation (stub_xlate_darwin_arm64.go), where its svc call.
func windows(as any) ([2]uint64, bool) {
	l, ok := as.(interface {
		PIEBase() uint64
		MmapTop() uint64
	})
	if !ok {
		return [2]uint64{}, false
	}
	top := (l.MmapTop() + blockMask) &^ blockMask
	pie := l.PIEBase()&^blockMask - winSize
	if xlateOf(as) != nil {
		pie = xlate.SyscallVA
	}
	if pie < stubLow || top+winSize > stubHigh {
		return [2]uint64{}, false
	}
	return [2]uint64{top, pie}, true
}

// window returns the window that code at va reaches.
func window(wins [2]uint64, va uint64) (uint64, bool) {
	for _, w := range wins {
		if w != 0 && va+fastReach > w && va < w+fastReach {
			return w, true
		}
	}
	return 0, false
}

func inWindows(wins [2]uint64, va uint64) bool {
	for _, w := range wins {
		if w != 0 && va >= w && va < w+winSize {
			return true
		}
	}
	return false
}

// fastCommon is the code that the slots call; see the comment at the top.
// The slot made a frame of 48 bytes, xlate.SyscallFrame below the guest's
// SP, with its x16 and x30 at [sp]; x30 is the address in the slot to
// return to. Only the
// slot's store and the first one here may fault on the guest's stack: the
// others are between them (handleInWindow).
func fastCommon() []uint32 {
	var a asm
	a.emit(stp(0, 1, 31, 32))
	a.emit(mrsNZCV(0))
	a.emit(stp(0, 30, 31, 16))
	a.emit(arm64.MOVZ(16, 372, 0)) // thread_selfid
	a.emit(arm64.SVC(0x80))
	a.adr(1, "table")
	a.emit(arm64.MOVZ(16, 0, 0))
	a.label("find")
	a.emit(ldrLsl3(30, 1, 16))
	a.emit(cmpReg(30, 0))
	a.bcond(condEQ, "found")
	a.emit(addImm(16, 16, 1))
	a.emit(cmpImm(16, fastMaxVP))
	a.bcond(condNE, "find")
	a.emit(brk(brkNoBlock))
	a.label("found")
	a.adr(1, "blocks")
	a.emit(addLsl(1, 1, 16, 9))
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
	a.emit(arm64.MOVZ(0, fastCall, 0))
	a.emit(stlrW(0, 19))
	a.emit(addImm(0, 19, fbWatch))
	a.emit(ldarW(0, 0))
	a.cbnz(0, "spin")
	// mach_msg2_trap(hdr, MACH64_SEND_ANY|MACH_SEND_MSG|MACH_SEND_TIMEOUT,
	// bits|size<<32, remote|local<<32, voucher|id<<32, 0, 0, 0), as
	// libSystem's mach_msg makes it (mach_msg_trap kills the process now).
	// Without waiting: if the port's queue is full, a ring is in it (left
	// by a call that bacon took while watching).
	a.emit(addImm(0, 19, fbHdr))
	a.emit(arm64.MOVZ(1, 0x11, 0))
	a.emit(arm64.MOVK(1, 8, 32))
	a.emit(arm64.MOVZ(2, 19, 0)) // MACH_MSG_TYPE_COPY_SEND
	a.emit(arm64.MOVK(2, 24, 32))
	a.emit(ldr(3, 19, fbHdr+8))
	a.emit(ldr(4, 19, fbHdr+16))
	for r := 5; r <= 7; r++ {
		a.emit(arm64.MOVZ(r, 0, 0))
	}
	a.emit(movn(16, 46)) // -47
	a.emit(arm64.SVC(0x80))
	a.label("spin")
	a.emit(arm64.MOVZ(20, fastSpin, 0))
	a.label("wait")
	a.emit(ldarW(0, 19))
	a.emit(cmpWImm(0, fastDone))
	a.bcond(condEQ, "done")
	a.emit(subsImm(20, 20, 1))
	a.bcond(condNE, "wait")
	sleep(&a, 19, fbSleep, fastCall)
	a.emit(arm64.MOVZ(20, 1, 0))
	a.b("wait")
	a.label("done")
	// Everything comes from the block: what is below the guest's SP may
	// have changed in the call (a vfork's child runs on this stack). The
	// slot reloads x16 and x30 from the frame: they are written there
	// again.
	a.emit(ldr(0, 19, fbX+8*16))
	a.emit(ldr(1, 19, fbX+8*30))
	a.label("storeFrame")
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
	a.at("table", winTids)
	a.at("blocks", winBlocks)
	fastDoneAt = uint64(a.labels["done"])
	w := a.done()
	fastEnd = uint64(4 * len(w))
	return w
}

// Where in the window the way back from a call begins and the common code
// ends (handleInWindow).
var fastDoneAt, fastEnd uint64

// returning reports whether pc is on the way back from a call.
func (s *stubProc) returning(pc uint64) bool {
	for _, w := range s.wins {
		if w != 0 && pc >= w+fastDoneAt && pc < w+fastEnd {
			return true
		}
	}
	return false
}

// leaveCall puts in c the guest's state after the call whose way back the
// thread is on: it is all in the block.
func (s *stubProc) leaveCall(c *a64.CPU) bool {
	fw := &s.sm.fast
	b := fw.block(s.idx)
	le := binary.LittleEndian
	ret := le.Uint64(b[fbRet:])
	svc, ok := s.callSite(ret)
	if !ok {
		return false
	}
	for i := range c.X[:31] {
		c.X[i] = le.Uint64(b[fbX+8*i:])
	}
	c.SP = le.Uint64(b[fbSP:])
	c.NZCV = le.Uint64(b[fbNZCV:]) & 0xF000_0000
	c.PC = svc + 4
	fw.state(s.idx).Store(fastIdle)
	return true
}

func readGuest64(p *ipVP, va uint64) (uint64, bool) {
	var b [8]byte
	for i := range b {
		a := va + uint64(i)
		pa, _, ok := walkPA(p.bus.mem, p.bus.root, a)
		if !ok {
			return 0, false
		}
		b[i] = p.bus.mem.Bytes(pa|a&(a64.PageSize-1), 1)[0]
	}
	return binary.LittleEndian.Uint64(b[:]), true
}

// sleep sleeps on the state of the block at base while it is still
// expect: __ulock_wait(UL_COMPARE_AND_WAIT_SHARED, block, expect, 0), with
// the flag at flag set meanwhile, so that bacon wakes it (wakeIfAsleep).
func sleep(a *asm, base, flag, expect int) {
	a.emit(addImm(1, base, flag))
	a.emit(arm64.MOVZ(0, 1, 0))
	a.emit(stlrW(0, 1))
	a.emit(dmbISH)
	a.emit(arm64.MOVZ(0, mach.ULockShared, 0))
	a.emit(mov(1, base))
	a.emit(arm64.MOVZ(2, uint16(expect), 0))
	a.emit(arm64.MOVZ(3, 0, 0))
	a.emit(arm64.MOVZ(16, 515, 0))
	a.emit(arm64.SVC(0x80))
	a.emit(addImm(1, base, flag))
	a.emit(stlrW(31, 1))
}

const dmbISH = 0xD5033BBF

// wakeIfAsleep wakes the thread that sleeps on state (see sleep).
func wakeIfAsleep(state, flag *atomic.Uint32) {
	if flag.Load() != 0 {
		mach.ULockWake(unsafe.Pointer(state))
	}
}

// asm assembles fastCommon, with labels.
type asm struct {
	w      []uint32
	labels map[string]int64
	fix    []func()
}

func (a *asm) emit(w uint32) { a.w = append(a.w, w) }

func (a *asm) label(name string) { a.at(name, int64(4*len(a.w))) }

func (a *asm) at(name string, off int64) {
	if a.labels == nil {
		a.labels = map[string]int64{}
	}
	a.labels[name] = off
}

func (a *asm) ref(name string, enc func(off int64) uint32) {
	i := len(a.w)
	a.w = append(a.w, 0)
	a.fix = append(a.fix, func() { a.w[i] = enc(a.labels[name] - int64(4*i)) })
}

func (a *asm) adr(rd int, name string) {
	a.ref(name, func(off int64) uint32 { return arm64.ADR(rd, int32(off)) })
}
func (a *asm) cbnz(rt int, name string) {
	a.ref(name, func(off int64) uint32 { return 0x35000000 | uint32(off>>2)&0x7FFFF<<5 | uint32(rt) })
}
func (a *asm) b(name string) { a.ref(name, func(off int64) uint32 { return arm64.B(int32(off)) }) }
func (a *asm) bcond(cond uint32, name string) {
	a.ref(name, func(off int64) uint32 { return 0x54000000 | uint32(off>>2)&0x7FFFF<<5 | cond })
}

func (a *asm) done() []uint32 {
	for _, f := range a.fix {
		f()
	}
	return a.w
}

// Encodings (64-bit registers; 31 is SP or XZR as the instruction has it).
const (
	condEQ = 0
	condNE = 1
	ret    = 0xD65F03C0
)

func r3(t, n, m int) uint32 { return uint32(m)<<16 | uint32(n)<<5 | uint32(t) }
func pair(op uint32, t1, t2, n, imm int) uint32 {
	return op | uint32(imm/8)&0x7F<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t1)
}
func stp(t1, t2, n, imm int) uint32     { return pair(0xA9000000, t1, t2, n, imm) }
func ldp(t1, t2, n, imm int) uint32     { return pair(0xA9400000, t1, t2, n, imm) }
func stpPre(t1, t2, n, imm int) uint32  { return pair(0xA9800000, t1, t2, n, imm) }
func ldpPost(t1, t2, n, imm int) uint32 { return pair(0xA8C00000, t1, t2, n, imm) }
func str(t, n, imm int) uint32          { return 0xF9000000 | uint32(imm/8)<<10 | r3(t, n, 0) }
func ldr(t, n, imm int) uint32          { return 0xF9400000 | uint32(imm/8)<<10 | r3(t, n, 0) }
func ldrLsl3(t, n, m int) uint32        { return 0xF8607800 | r3(t, n, m) }
func addImm(d, n, imm int) uint32       { return 0x91000000 | uint32(imm)<<10 | r3(d, n, 0) }
func subImm(d, n, imm int) uint32       { return 0xD1000000 | uint32(imm)<<10 | r3(d, n, 0) }
func subsImm(d, n, imm int) uint32      { return 0xF1000000 | uint32(imm)<<10 | r3(d, n, 0) }
func addLsl(d, n, m, sh int) uint32     { return 0x8B000000 | uint32(sh)<<10 | r3(d, n, m) }
func cmpReg(n, m int) uint32            { return 0xEB00001F | r3(0, n, m) }
func cmpImm(n, imm int) uint32          { return 0xF100001F | uint32(imm)<<10 | r3(0, n, 0) }
func cmpWImm(n, imm int) uint32         { return 0x7100001F | uint32(imm)<<10 | r3(0, n, 0) }
func mov(d, m int) uint32               { return 0xAA0003E0 | r3(d, 0, m) }
func movn(d int, imm uint16) uint32     { return 0x92800000 | uint32(imm)<<5 | uint32(d) }
func mrsNZCV(t int) uint32              { return 0xD53B4200 | uint32(t) }
func msrNZCV(t int) uint32              { return 0xD51B4200 | uint32(t) }
func ldarW(t, n int) uint32             { return 0x88DFFC00 | r3(t, n, 0) }
func stlrW(t, n int) uint32             { return 0x889FFC00 | r3(t, n, 0) }
func bl(off int64) uint32               { return 0x94000000 | uint32(off>>2)&0x03FFFFFF }
func brk(imm uint16) uint32             { return 0xD4200000 | uint32(imm)<<5 }

// park is a guest thread stopped in a system call on the fast path.
type park struct {
	p    *ipVP
	root uint64
	x    [31]uint64
	sp   uint64
	nzcv uint64
	site uint64
}

// takeCall reads the system call that the thread rang for into c, and
// reports whether there was one.
func (s *stubProc) takeCall(c *a64.CPU, p *ipVP) bool {
	fw := &s.sm.fast
	if fw.state(s.idx).Load() != fastCall {
		return false
	}
	b := fw.block(s.idx)
	le := binary.LittleEndian
	ret := le.Uint64(b[fbRet:])
	site, ok := s.callSite(ret)
	if !ok {
		return false
	}
	for i := range c.X[:31] {
		c.X[i] = le.Uint64(b[fbX+8*i:])
	}
	c.SP = le.Uint64(b[fbSP:])
	c.NZCV = le.Uint64(b[fbNZCV:]) & 0xF000_0000
	c.PC = site
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: call %d at %#x sp %#x x30 %#x\n", s.stub.PID, c.X[8], site, c.SP, c.X[30])
	}
	fastCalls.Add(1)
	s.parked = &park{p: p, root: p.bus.root, sp: c.SP, nzcv: c.NZCV, site: site}
	copy(s.parked.x[:], c.X[:31])
	return true
}

// simpleReturn reports whether the kernel left the parked call with only
// x0 changed, so that the thread may go on by itself.
func (s *stubProc) simpleReturn(p *ipVP) bool {
	k, c := s.parked, &p.cpu
	if k.p != p || k.root != p.bus.root || p.vDirty || !s.tlsSet || s.tls != c.TPIDR ||
		c.PC != k.site+4 || c.SP != k.sp || c.NZCV&0xF000_0000 != k.nzcv {
		return false
	}
	for i := 1; i < 31; i++ {
		if c.X[i] != k.x[i] {
			return false
		}
	}
	return true
}

// watchFor is how long bacon watches a block for the next system call of
// its thread after one, before it waits for messages: the thread then does
// not ring, which costs a few microseconds on both sides.
const watchFor = 0

// watch watches for the thread's next system call for a while (after
// finishCall), and reports whether one came. The port is looked at too,
// now and then, for exceptions.
func (s *stubProc) watch(c *a64.CPU, p *ipVP) (int, bool) {
	fw := &s.sm.fast
	st := fw.state(s.idx)
	w := (*atomic.Uint32)(unsafe.Pointer(&fw.block(s.idx)[fbWatch]))
	w.Store(1)
	start := time.Now()
	for i := 1; ; i++ {
		if st.Load() == fastCall {
			break
		}
		if i%256 == 0 {
			if time.Since(start) > watchFor {
				break
			}
			if c.CancelPending() {
				break
			}
		}
	}
	w.Store(0)
	// A call that came as the watch ended may not have rung.
	if s.takeCall(c, p) {
		return evCall, true
	}
	return 0, false
}

// finishCall lets the parked thread return from its system call with x0.
func (s *stubProc) finishCall(x0 uint64) error {
	fw := &s.sm.fast
	b := fw.block(s.idx)
	binary.LittleEndian.PutUint64(b[fbX:], x0)
	st := fw.state(s.idx)
	st.Store(fastDone)
	wakeIfAsleep(st, (*atomic.Uint32)(unsafe.Pointer(&b[fbSleep])))
	s.parked = nil
	if s.suspended {
		s.suspended = false
		return mach.ResumeThread(s.thread)
	}
	return nil
}

// mapWindows maps the windows of p's address space into the stub, once
// per address space.
func (s *stubProc) mapWindows(v *VCPU) {
	if s.idx >= fastMaxVP || s.sm.fast.mem == nil {
		return
	}
	wins, ok := windows(v.TLB)
	if !ok || wins == s.wins && s.winsMapped {
		return
	}
	s.unmapWindows()
	fw := &s.sm.fast
	for _, w := range wins {
		for _, r := range [...]struct {
			off, size uint64
			prot      int32
		}{
			{0, winData, mach.ProtRead | mach.ProtExec},
			{winData, winSlots - winData, mach.ProtRead | mach.ProtWrite},
			{winSlots, winSize - winSlots, mach.ProtRead | mach.ProtExec},
		} {
			if _, err := mach.Map(s.stub.Task, w+r.off, r.size, mach.Fixed|mach.Overwrite, fw.entry, r.off, r.prot, r.prot); err != nil {
				s.unmapWindows()
				return
			}
		}
	}
	s.wins, s.winsMapped = wins, true
}

func (s *stubProc) unmapWindows() {
	if s.winsMapped {
		for _, w := range s.wins {
			mach.Unmap(s.stub.Task, w, winSize)
		}
	}
	s.wins, s.winsMapped = [2]uint64{}, false
}

// fastSites is where code being mapped is, for its svc to become branches
// to slots (nil: they stay breakpoints).
type fastSites struct {
	fw   *fastWin
	wins [2]uint64
	va   uint64 // of the block
}

func (s *stubProc) sites(va uint64) *fastSites {
	if !s.winsMapped {
		return nil
	}
	return &fastSites{fw: &s.sm.fast, wins: s.wins, va: va}
}

// stubSlowCalls turns the fast path off (BACON_STUB_SLOWCALLS=1), for
// diagnosis: every system call is then a breakpoint.
var stubSlowCalls = os.Getenv("BACON_STUB_SLOWCALLS") != ""

// handleInWindow deals with an exception of the thread in a window: a
// window unmapped under it (by unmapAll, while it waited), or the guest's
// stack, where the slot saves registers, still to be mapped.
func (s *stubProc) handleInWindow(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	if s.exc.Type == mach.ExcBadAccess {
		addr := s.exc.Code[1]
		if inWindows(s.wins, addr) {
			s.winsMapped = false
			s.mapWindows(v)
			if s.winsMapped {
				return nil, nil
			}
		} else {
			// The frame on the guest's stack, unmapped (after a fork,
			// say) or never mapped.
			if _, perm, ok := walkPA(p.bus.mem, p.bus.root, addr); ok && perm&a64.PermWrite != 0 {
				if ok, _ := s.mapBlock(v, p, addr); ok {
					return nil, nil
				}
			}
			if s.returning(c.PC) && s.leaveCall(c) {
				if stubTrace {
					fmt.Fprintf(os.Stderr, "stub %d: leave call: pc %#x sp %#x x30 %#x x16 %#x\n", s.stub.PID, c.PC, c.SP, c.X[30], c.X[16])
				}
				// On the way back, the frame cannot be written (a copy on
				// write after a fork): the thread goes on from the
				// block's state, past the svc, without the slot.
				return nil, nil
			}
		}
		if s.guestStackFault(p) && s.backToSVC(p) {
			if stubTrace {
				fmt.Fprintf(os.Stderr, "stub %d: back to svc: pc %#x sp %#x x30 %#x x16 %#x\n", s.stub.PID, c.PC, c.SP, c.X[30], c.X[16])
			}
			_, perm, ok := walkPA(p.bus.mem, p.bus.root, addr)
			_, fault := s.mapBlock(v, p, addr)
			if ok && perm&a64.PermWrite != 0 && fault == 0 {
				// The stack is there, but its block cannot be mapped (its
				// pages are not one block of RAM): the call goes the slow
				// way, without the frame.
				return &a64.Exception{Kind: a64.ExcSVC}, nil
			}
			// For the kernel (to fill a page in, to copy one on write, or
			// for a signal), as a fault of the svc, which is made again
			// afterwards.
			if fault != 0 {
				addr = fault
			}
			return &a64.Exception{Kind: a64.ExcDataAbort, Addr: addr, Write: true, FSC: a64.FSCTranslation}, nil
		}
	}
	return nil, fmt.Errorf("%w: exception %d in the system call path at %#x (codes %#x %#x)", errStubBroken, s.exc.Type, c.PC, s.exc.Code[0], s.exc.Code[1])
}

// guestStackFault reports whether the thread stopped at one of the two
// stores to the guest's stack: the slot's, or the common code's first.
func (s *stubProc) guestStackFault(p *ipVP) bool {
	pc := p.cpu.PC
	if _, ok := s.slotSite(pc); ok && pc&15 == 0 {
		return true
	}
	for _, w := range s.wins {
		if w != 0 && pc == w {
			return true
		}
	}
	return false
}

// backToSVC turns the state of a thread stopped at guestStackFault back
// into the guest's at its svc.
func (s *stubProc) backToSVC(p *ipVP) bool {
	c := &p.cpu
	if site, ok := s.slotSite(c.PC); ok && c.PC == site.slot {
		c.PC = site.svc
		return true
	}
	// In the common code, with the frame made: x16 and x30 are in it.
	svc, ok := s.callSite(c.X[30])
	if !ok {
		return false
	}
	x16, ok1 := readGuest64(p, c.SP)
	x30, ok2 := readGuest64(p, c.SP+8)
	if !ok1 || !ok2 {
		return false
	}
	c.X[16], c.X[30] = x16, x30
	c.SP += xlate.SyscallFrame
	c.PC = svc
	return true
}

// callSite returns the svc of a call of the common code that returns to
// ret: in a slot, or in a translated program (stub_xlate_darwin_arm64.go).
func (s *stubProc) callSite(ret uint64) (uint64, bool) {
	if s.xl != nil {
		if svc, ok := s.xl.im.SyscallReturn(ret); ok {
			return svc, true
		}
	}
	if site, ok := s.slotSite(ret - 8); ok {
		return site.svc, true
	}
	return 0, false
}

type slotAt struct{ slot, svc uint64 }

// slotSite returns the slot that pc is in and its svc.
func (s *stubProc) slotSite(pc uint64) (slotAt, bool) {
	for _, w := range s.wins {
		if w != 0 && pc >= w+winSlots && pc < w+winSize {
			slot := pc &^ 15
			if site, ok := s.sm.fast.site(slot + 8 - w); ok {
				return slotAt{slot, w + uint64(site)}, true
			}
		}
	}
	return slotAt{}, false
}

// fastCalls counts the system calls that came the fast way (for tests).
var fastCalls atomic.Int64

// The windows' common code is at their start: a translated program calls
// it at xlate.SyscallVA.
var _ = [1]int{}[xlate.CodeVA-xlate.SyscallVA-winSize]
