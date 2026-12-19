package vm

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/xlate"
)

// System calls without Mach exceptions (see stub_fast_arm64.go). A Mach
// exception costs about 16 µs. The window's common code stores the
// registers in the thread's block of shared memory, rings bacon (a Mach
// message, which is cheap next to an exception) and waits: it spins a
// little, then sleeps on the block (ulock). If the kernel changes more than
// x0 (a signal to deliver, execve), the thread is ended and a new one
// starts with the whole state.
//
// The thread finds its block by its thread ID (thread_selfid), in a table
// that bacon keeps: TPIDR_EL0 does not survive context switches on macOS,
// and TPIDRRO_EL0 holds the guest's TLS.
const (
	winTids    = winData
	winBlocks  = winData + 0x400
	fastMaxVP  = (winSlots - winBlocks) / fastBlock
	doorbellID = 0x5C5   // the message of a thread with a system call
	stubBell   = 0x5C50B // the name of bacon's port in the stub
	brkNoBlock = 0xFA1   // the common code found no block for its thread
)

func localICache(b []byte) { mach.ICacheInvalidate(unsafe.Pointer(&b[0]), len(b)) }

func (fw *fastWin) block(idx uint32) []byte {
	off := winBlocks + int(idx)*fastBlock
	return fw.mem[off : off+fastBlock]
}

func (fw *fastWin) state(idx uint32) *atomic.Uint32 { return blockState(fw.block(idx)) }

// block is the thread's block.
func (s *stubProc) block() []byte { return s.sm.fast.block(s.idx) }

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
	if fastEnd > winThunks {
		panic("vm: the common code runs into the thunks")
	}
	for len(w) < winThunks/4 {
		w = append(w, brk(brkNoBlock))
	}
	return append(w, thunks()...)
}

// Thunks for the indirect branches of code that runs as it is, in an
// address space with a translated program (stub_xlate_darwin_arm64.go):
// shared libraries return to the program, and call it back (qsort's
// comparison, a thread's start, a signal handler), at addresses below 4
// GB, where nothing can be mapped. rewriteCode makes RET xN a branch to
// the thunk for it, BR xN a branch to the other, and BLR xN a call of the
// other, which sets x30 as BLR would. A thunk branches to xN as it is if it
// has xlate.NativeBit set (all code that runs as it is in such an address
// space: xlateBrk, xlateHintMin), else to its translation, through the
// table. That is a return, a call or a tail call, which keeps nothing in
// x16 and x17 (AAPCS64): the thunk takes x17 (x16 for the target x17). An
// address outside the program's code faults at the table, or has itself in
// it: then the thread goes on at xN (handleThunk).
const (
	winThunks  = 0x3000 // the thunks for RET, then those for BR and BLR
	thunkWords = 8
	thunkSize  = 4 * thunkWords
	thunkSet   = 32 * thunkSize
)

func thunks() []uint32 {
	w := make([]uint32, 0, 2*thunkSet/4)
	for _, ret := range []bool{true, false} {
		for n := range 32 {
			t := []uint32{brk(brkNoBlock)}
			if n < 31 {
				s := 17
				if n == 17 {
					s = 16
				}
				jump := uint32(0xD61F0000) | uint32(n)<<5 // br xn
				if ret {
					jump = 0xD65F0000 | uint32(n)<<5 // ret xn
				}
				t = []uint32{
					tbz(n, xlate.NativeBit, 2),
					jump,
					addLsl(s, n, n, 0),
					orrTable(s),
					ldr(s, s, 0),
					0xD61F0000 | uint32(s)<<5, // br xs
				}
			}
			for len(t) < thunkWords {
				t = append(t, brk(brkNoBlock))
			}
			w = append(w, t...)
		}
	}
	return w
}

// tbz tests bit (32 or more) of xt, and branches words ahead if it is clear.
func tbz(t, bit, words int) uint32 {
	return 0xB6000000 | uint32(bit-32)<<19 | uint32(words)&0x3FFF<<5 | uint32(t)
}

// orrTable is orr xd, xd, #xlate.TableBase (bits 44 and 45).
func orrTable(d int) uint32 {
	if xlate.TableBase != 3<<44 {
		panic("vm: TableBase")
	}
	return 0xB2400000 | 20<<16 | 1<<10 | uint32(d)<<5 | uint32(d)
}

// thunkFor returns where the thunk for the indirect branch w is in a
// window, and whether w must call it.
func thunkFor(w uint32) (off int64, call, ok bool) {
	n := int64(w >> 5 & 31)
	if n == 31 {
		return 0, false, false
	}
	switch w & 0xFFFFFC1F {
	case 0xD65F0000: // RET
		return winThunks + n*thunkSize, false, true
	case 0xD61F0000: // BR
		return winThunks + thunkSet + n*thunkSize, false, true
	case 0xD63F0000: // BLR
		return winThunks + thunkSet + n*thunkSize, true, n != 30
	}
	return 0, false, false
}

// handleThunk deals with a fault in a thunk at pc: an address outside the
// program's code, which the thread goes to as it is (interpreted).
func (s *stubProc) handleThunk(c *a64.CPU) bool {
	for _, w := range s.wins {
		if w != 0 && c.PC >= w+winThunks && c.PC < w+winThunks+2*thunkSet {
			n := (c.PC - w - winThunks) % thunkSet / thunkSize
			if n == 31 {
				return false
			}
			c.PC = c.X[n]
			return true
		}
	}
	return false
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

// wakeIfAsleep wakes the thread that sleeps on state (see sleep).
func wakeIfAsleep(state, flag *atomic.Uint32) {
	if flag.Load() != 0 {
		mach.ULockWake(unsafe.Pointer(state))
	}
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

// handleInWindow deals with an exception of the thread in a window: a
// window unmapped under it (by unmapAll, while it waited), or the guest's
// stack (windowFault).
func (s *stubProc) handleInWindow(v *VCPU, p *ipVP) (*a64.Exception, error) {
	c := &p.cpu
	if x, ok, err := s.handleAccess(v, p); ok {
		return x, err
	}
	if s.exc.Type == mach.ExcBadAccess && s.handleThunk(c) {
		if stubTrace {
			fmt.Fprintf(os.Stderr, "stub %d: thunk to %#x\n", s.stub.PID, c.PC)
		}
		return nil, nil
	}
	if s.exc.Type == mach.ExcBadAccess {
		addr := s.exc.Code[1]
		if inWindows(s.wins, addr) {
			s.winsMapped = false
			s.mapWindows(v)
			if s.winsMapped {
				return nil, nil
			}
		} else if x, ok := s.windowFault(v, p, addr); ok {
			return x, nil
		}
	}
	return nil, fmt.Errorf("%w: exception %d in the system call path at %#x (codes %#x %#x)", errStubBroken, s.exc.Type, c.PC, s.exc.Code[0], s.exc.Code[1])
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
