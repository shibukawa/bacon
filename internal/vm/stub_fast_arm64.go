//go:build darwin || windows

package vm

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/xlate"
)

// System calls without exceptions, the part that does not depend on the
// host (see stub_fast_darwin_arm64.go and stub_fast_windows_arm64.go). A
// guest's svc becomes a branch to a slot of its own in a window of code
// that the stub maps near the guest's code. The slot saves x16 and x30 on
// the guest's stack, in a frame some way below SP (xlate.SyscallFrame:
// AArch64 Linux has no red zone, but Go keeps things just below SP across a
// system call), and calls the window's common code, which stores the
// registers in the thread's block, tells bacon, and waits. bacon hands the
// system call to the kernel. If the kernel only changes x0 (most calls),
// bacon writes it and lets the thread go on: it restores its registers and
// branches back past the svc. Otherwise the thread is stopped and given the
// whole state.
//
// A branch reaches ±128 MB, so there are two windows in each address
// space: just above its mmap area, where shared libraries are, and just
// below its PIE base, where the program is. Both map the same code. An svc
// that neither reaches stays a breakpoint.
const (
	winSize   = 4 << 20
	winData   = 0x4000 // read-write: the blocks (macOS), or the stub's block (Windows)
	winSlots  = 0xC000 // the slots, 16 bytes each
	fastBlock = 512
	fastSpin  = 16384 // checks of the block before sleeping

	// A block.
	fbState = 0  // fastIdle, fastCall, fastDone (and fastStop on Windows)
	fbHdr   = 8  // the doorbell message (macOS), handles and TLS (Windows)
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

// inWindows reports whether va is in one of the windows wins.
func inWindows(wins [2]uint64, va uint64) bool {
	for _, w := range wins {
		if w != 0 && va >= w && va < w+winSize {
			return true
		}
	}
	return false
}

// fastWin is the code of the windows, which every stub of a machine maps
// twice in each address space.
type fastWin struct {
	entry sharedMem
	mem   []byte // ours, writable

	mu       sync.Mutex
	slots    map[int64]uint32 // site (from the window) -> slot
	tlsSlots map[int64]uint32 // likewise, for MSR TPIDR_EL0 (tlsSlot)
	sites    []int64          // slot -> site (below the window: < 0); noSite for one of tlsSlots

	// Slots for loads and stores of code that runs as it is, at
	// addresses below 4 GB (stub_xlate_darwin_arm64.go): two slots each.
	accesses map[[2]int64]uint32   // site and instruction -> slot
	accessAt map[uint32]accessSlot // slot -> what it is for
}

// accessSlot is a slot of fastWin.accesses.
type accessSlot struct {
	site    int64
	spilled int // the register kept below SP in it, or -1
}

func (fw *fastWin) init(code []uint32) error {
	e, b, err := newSharedMem(winSize)
	if err != nil {
		return err
	}
	fw.entry, fw.mem, fw.slots, fw.tlsSlots = e, b, map[int64]uint32{}, map[int64]uint32{}
	for i, w := range code {
		binary.LittleEndian.PutUint32(b[4*i:], w)
	}
	localICache(b[:4*len(code)])
	return nil
}

func (fw *fastWin) close() {
	if fw.mem != nil {
		freeSharedMem(fw.entry, fw.mem)
		fw.mem = nil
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
	localICache(b)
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
	if i < 0 || i >= int64(len(fw.sites)) || fw.sites[i] == noSite {
		return 0, false
	}
	return fw.sites[i], true
}

// tlsSlot returns the offset in the window of a slot that runs msr (MSR
// TPIDR_EL0, xN) and branches back past the one at site (from the window),
// made on first use. Where bacon must know the value (Windows), that MSR
// traps; the thread then goes on in the slot, rather than in a trampoline
// that costs another round trip.
func (fw *fastWin) tlsSlot(site int64, msr uint32) (int64, bool) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if i, ok := fw.tlsSlots[site]; ok {
		return winSlots + int64(i)*16, true
	}
	i := uint32(len(fw.sites))
	off := winSlots + int64(i)*16
	if off+16 > winSize {
		return 0, false
	}
	le := binary.LittleEndian
	b := fw.mem[off : off+16]
	le.PutUint32(b[0:], msr)
	le.PutUint32(b[4:], arm64.B(int32(site+4-(off+4))))
	le.PutUint32(b[8:], brk(0))
	le.PutUint32(b[12:], brk(0))
	localICache(b)
	fw.tlsSlots[site] = i
	fw.sites = append(fw.sites, noSite)
	return off, true
}

// noSite marks a slot of tlsSlots in sites.
const noSite = math.MinInt64

// blockState is the state word of a block.
func blockState(b []byte) *atomic.Uint32 {
	return (*atomic.Uint32)(unsafe.Pointer(&b[fbState]))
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
	b := s.block()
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
	blockState(b).Store(fastIdle)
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
	b := s.block()
	if blockState(b).Load() != fastCall {
		return false
	}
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
	p.xStale = false
	if stubTrace {
		fmt.Fprintf(os.Stderr, "stub %d: call %d at %#x sp %#x x30 %#x\n", s.pid, c.X[8], site, c.SP, c.X[30])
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

func (s *stubProc) sites(va uint64) *fastSites {
	if !s.winsMapped {
		return nil
	}
	return &fastSites{fw: &s.sm.fast, wins: s.wins, va: va, thunks: s.wantThunks()}
}

// stubSlowCalls turns the fast path off (BACON_STUB_SLOWCALLS=1), for
// diagnosis: every system call is then a breakpoint.
var stubSlowCalls = os.Getenv("BACON_STUB_SLOWCALLS") != ""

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

// windowFault deals with a fault of the thread in a window at addr, but for
// one in the window itself: the guest's stack, where the slot saves
// registers, still to be mapped, or not writable on the way back. It
// returns what to report, or nil to go on; false if it is not that.
func (s *stubProc) windowFault(v *VCPU, p *ipVP, addr uint64) (*a64.Exception, bool) {
	c := &p.cpu
	// The frame on the guest's stack, unmapped (after a fork, say) or never
	// mapped.
	if _, perm, ok := walkPA(p.bus.mem, p.bus.root, addr); ok && perm&a64.PermWrite != 0 {
		if ok, _ := s.mapBlock(v, p, addr, false); ok {
			return nil, true
		}
	}
	if s.returning(c.PC) && s.leaveCall(c) {
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: leave call: pc %#x sp %#x x30 %#x x16 %#x\n", s.pid, c.PC, c.SP, c.X[30], c.X[16])
		}
		// On the way back, the frame cannot be written (a copy on write
		// after a fork): the thread goes on from the block's state, past
		// the svc, without the slot.
		return nil, true
	}
	if s.guestStackFault(p) && s.backToSVC(p) {
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: back to svc: pc %#x sp %#x x30 %#x x16 %#x\n", s.pid, c.PC, c.SP, c.X[30], c.X[16])
		}
		_, perm, ok := walkPA(p.bus.mem, p.bus.root, addr)
		_, fault := s.mapBlock(v, p, addr, false)
		if ok && perm&a64.PermWrite != 0 && fault == 0 {
			// The stack is there, but its block cannot be mapped (its pages
			// are not one block of RAM): the call goes the slow way,
			// without the frame.
			return &a64.Exception{Kind: a64.ExcSVC}, true
		}
		// For the kernel (to fill a page in, to copy one on write, or for a
		// signal), as a fault of the svc, which is made again afterwards.
		if fault != 0 {
			addr = fault
		}
		return &a64.Exception{Kind: a64.ExcDataAbort, Addr: addr, Write: true, FSC: a64.FSCTranslation}, true
	}
	return nil, false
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

// asm assembles the common code, with labels.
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
	dmbISH = 0xD5033BBF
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

// The windows' common code is at their start: a translated program calls
// it at xlate.SyscallVA.
var _ = [1]int{}[xlate.CodeVA-xlate.SyscallVA-winSize]
