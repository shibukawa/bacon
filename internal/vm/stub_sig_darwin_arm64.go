package vm

import (
	"encoding/binary"
	"os"
	"sync/atomic"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
	"github.com/shibukawa/bacon/internal/mach"
)

// Faults without Mach exceptions. A stub that has it (mach.Stub.Faults)
// gets its faults as SIGSEGV and SIGBUS, which libSystem hands to a
// handler that bacon writes in the trampoline page (sigHandler), on an
// alternate stack that the trampoline sets up for each thread. The handler
// copies the interrupted thread's state (the mcontext) into the stub's
// block of shared memory, rings bacon like a system call does
// (stub_fast_darwin_arm64.go) and waits. bacon deals with the fault as
// with an exception, writes the state to go on with into the block, and
// wakes the handler, which copies it back for sigreturn. A signal costs
// about 2.5 µs where a Mach exception costs 9 or more.
//
// Each stub has one thread, so its block is at a fixed address: the
// memory of the blocks (sigArea each) is mapped at stubSig in every stub,
// each at its own.
const (
	sigHandler = stubTramp + 0x100 // the stub registers this address
	stubSig    = stubTramp + 0x10000
	sigArea    = 0x10000 // a stub's: its block, then its alternate stack
	sigAltOff  = 0x1000
	sigBellID  = 0x5C6 // the ring of a fault

	// The block.
	sbState = 0  // fastIdle, sigFault, fastDone
	sbHdr   = 8  // the doorbell message
	sbSleep = 40 // the handler sleeps (see sleep)
	sbAlt   = 64 // stack_t for sigaltstack
	sbMC    = 256
	sbES    = sbMC       // the mcontext: exception state (FAR, ESR)...
	sbSS    = sbMC + 16  // ... thread state ...
	sbNS    = sbMC + 288 // ... and vector registers
	sbEnd   = sbMC + 816

	sigFault = 3
)

// sigSpin is how many times the handler looks at its block before it
// sleeps: dealing with a fault often takes the kernel longer than a
// system call, and spinning then takes a CPU from it.
var sigSpin uint16 = 4096

// sigCode is the trampoline (at 0) and the fault handler (at sigHandler).
// The trampoline sets TPIDRRO_EL0 to x0 and the alternate stack, then
// stops; the handler is called by libSystem's _sigtramp with x2 pointing
// to the ucontext, on the alternate stack.
func sigCode() (tramp, handler []uint32) {
	tramp = []uint32{
		0xD2B00010, // movz x16, #0x8000, lsl #16
		0xD2800043, // mov x3, #2
		0xD4001001, // svc #0x80: TPIDRRO_EL0 = x0
	}
	tramp = append(tramp, movConst(0, stubSig+sbAlt)...)
	tramp = append(tramp,
		arm64.MOVZ(1, 0, 0),
		arm64.MOVZ(16, 53, 0), // sigaltstack
		arm64.SVC(0x80),
		brk(brkTLSDone),
	)

	var a asm
	a.emit(stpPre(29, 30, 31, -48))
	a.emit(stp(19, 20, 31, 16))
	a.emit(str(21, 31, 32))
	a.emit(mov(19, 2))
	for _, w := range movConst(20, stubSig) {
		a.emit(w)
	}
	// The mcontext into the block.
	a.emit(ldr(9, 19, 48))
	a.emit(addImm(11, 20, sbMC))
	a.emit(arm64.MOVZ(12, (sbEnd-sbMC)/16, 0))
	a.label("out")
	a.emit(ldpPost(13, 14, 9, 16))
	a.emit(stpPost(13, 14, 11, 16))
	a.emit(subsImm(12, 12, 1))
	a.bcond(condNE, "out")
	a.emit(arm64.MOVZ(0, sigFault, 0))
	a.emit(stlrW(0, 20))
	// Ring, as the system calls do.
	a.emit(addImm(0, 20, sbHdr))
	a.emit(arm64.MOVZ(1, 0x11, 0))
	a.emit(arm64.MOVK(1, 8, 32))
	a.emit(arm64.MOVZ(2, 19, 0))
	a.emit(arm64.MOVK(2, 24, 32))
	a.emit(ldr(3, 20, sbHdr+8))
	a.emit(ldr(4, 20, sbHdr+16))
	for r := 5; r <= 7; r++ {
		a.emit(arm64.MOVZ(r, 0, 0))
	}
	a.emit(movn(16, 46)) // mach_msg2_trap
	a.emit(arm64.SVC(0x80))
	a.emit(arm64.MOVZ(21, sigSpin, 0))
	a.label("wait")
	a.emit(ldarW(0, 20))
	a.emit(cmpWImm(0, fastDone))
	a.bcond(condEQ, "done")
	a.emit(subsImm(21, 21, 1))
	a.bcond(condNE, "wait")
	sleep(&a, 20, sbSleep, sigFault)
	a.emit(arm64.MOVZ(21, 1, 0))
	a.b("wait")
	// The thread and vector state back, for sigreturn.
	a.label("done")
	a.emit(ldr(9, 19, 48))
	a.emit(addImm(9, 9, sbSS-sbMC))
	a.emit(addImm(11, 20, sbSS))
	a.emit(arm64.MOVZ(12, (sbEnd-sbSS)/16, 0))
	a.label("in")
	a.emit(ldpPost(13, 14, 11, 16))
	a.emit(stpPost(13, 14, 9, 16))
	a.emit(subsImm(12, 12, 1))
	a.bcond(condNE, "in")
	a.emit(stlrW(31, 20))
	a.emit(ldr(21, 31, 32))
	a.emit(ldp(19, 20, 31, 16))
	a.emit(ldpPost(29, 30, 31, 48))
	a.emit(ret)
	return tramp, a.done()
}

func stpPost(t1, t2, n, imm int) uint32 { return pair(0xA8800000, t1, t2, n, imm) }

// movConst loads a 48-bit constant.
func movConst(rd int, x uint64) []uint32 {
	return []uint32{
		arm64.MOVZ(rd, uint16(x), 0),
		arm64.MOVK(rd, uint16(x>>16), 16),
		arm64.MOVK(rd, uint16(x>>32), 32),
	}
}

// sigTrampBrk is where the trampoline stops.
var sigTrampBrk = func() uint64 {
	t, _ := sigCode()
	return stubTramp + 4*uint64(len(t)-1)
}()

// sigMem is the memory of the blocks and alternate stacks.
type sigMem struct {
	entry mach.Port
	mem   []byte
}

func (sm *sigMem) init(vps int) error {
	e, err := mach.NewMemoryEntry(uint64(vps) * sigArea)
	if err != nil {
		return err
	}
	b, err := mach.MapLocal(e, 0, uint64(vps)*sigArea)
	if err != nil {
		mach.Deallocate(e)
		return err
	}
	sm.entry, sm.mem = e, b
	return nil
}

func (sm *sigMem) close() {
	if sm.mem != nil {
		mach.UnmapLocal(sm.mem)
		mach.Deallocate(sm.entry)
	}
}

func (sm *sigMem) block(idx uint32) []byte {
	off := int(idx) * sigArea
	return sm.mem[off : off+sbEnd]
}

func (sm *sigMem) state(idx uint32) *atomic.Uint32 {
	return (*atomic.Uint32)(unsafe.Pointer(&sm.block(idx)[sbState]))
}

// startSig sets up a new stub for faults by signal: its block, mapped at
// stubSig, and the doorbell.
func (s *stubProc) startSig() error {
	sg := &s.sm.sig
	if !s.stub.Faults || sg.mem == nil {
		return nil
	}
	if _, err := mach.Map(s.stub.Task, stubSig, sigArea, mach.Fixed|mach.Overwrite, sg.entry, uint64(s.idx)*sigArea,
		mach.ProtRead|mach.ProtWrite, mach.ProtRead|mach.ProtWrite); err != nil {
		return err
	}
	if err := mach.InsertSendRight(s.stub.Task, stubBell, s.port); err != nil && !s.bellSet() {
		return err
	}
	b := sg.block(s.idx)
	clear(b)
	le := binary.LittleEndian
	le.PutUint32(b[sbHdr:], 19) // MACH_MSG_TYPE_COPY_SEND
	le.PutUint32(b[sbHdr+4:], 24)
	le.PutUint32(b[sbHdr+8:], stubBell)
	le.PutUint32(b[sbHdr+20:], sigBellID)
	le.PutUint64(b[sbAlt:], stubSig+sigAltOff)
	le.PutUint64(b[sbAlt+8:], sigArea-sigAltOff)
	s.sigOn = true
	return nil
}

// bellSet reports whether the stub has the doorbell already (for system
// calls).
func (s *stubProc) bellSet() bool { return s.sm.fast.mem != nil && s.idx < fastMaxVP }

// takeFault reads the fault that the thread rang for into c and s.exc,
// and reports whether there was one.
func (s *stubProc) takeFault(c *a64.CPU, p *ipVP) bool {
	sg := &s.sm.sig
	if !s.sigOn || sg.state(s.idx).Load() != sigFault {
		return false
	}
	b := sg.block(s.idx)
	le := binary.LittleEndian
	var st mach.ThreadState
	for i := range st.X {
		st.X[i] = le.Uint64(b[sbSS+8*i:])
	}
	st.FP = le.Uint64(b[sbSS+29*8:])
	st.LR = le.Uint64(b[sbSS+30*8:])
	st.SP = le.Uint64(b[sbSS+31*8:])
	st.PC = le.Uint64(b[sbSS+32*8:])
	st.CPSR = le.Uint32(b[sbSS+33*8:])
	fromThreadState(&st, c)
	far := le.Uint64(b[sbES:])
	s.exc.Type = mach.ExcBadAccess
	s.exc.Code = [2]uint64{1, far}
	s.inSig, s.sigFor = true, p
	return true
}

// resumeSig lets the thread go on from its fault with st.
func (s *stubProc) resumeSig(st *mach.ThreadState) error {
	sg := &s.sm.sig
	b := sg.block(s.idx)
	le := binary.LittleEndian
	for i, x := range st.X {
		le.PutUint64(b[sbSS+8*i:], x)
	}
	le.PutUint64(b[sbSS+29*8:], st.FP)
	le.PutUint64(b[sbSS+30*8:], st.LR)
	le.PutUint64(b[sbSS+31*8:], st.SP)
	le.PutUint64(b[sbSS+32*8:], st.PC)
	cpsr := le.Uint32(b[sbSS+33*8:])&^0xF000_0000 | st.CPSR&0xF000_0000
	le.PutUint32(b[sbSS+33*8:], cpsr) // the flags after it stay
	s.inSig = false
	state := sg.state(s.idx)
	state.Store(fastDone)
	wakeIfAsleep(state, (*atomic.Uint32)(unsafe.Pointer(&b[sbSleep])))
	if s.suspended {
		s.suspended = false
		return mach.ResumeThread(s.thread)
	}
	return nil
}

// The vector registers of a thread in its fault handler are in the block.
func (s *stubProc) getSigV(c *a64.CPU) {
	b := s.sm.sig.block(s.idx)
	le := binary.LittleEndian
	for i := range c.V {
		c.V[i][0] = le.Uint64(b[sbNS+16*i:])
		c.V[i][1] = le.Uint64(b[sbNS+16*i+8:])
	}
	c.FPSR = uint64(le.Uint32(b[sbNS+512:]))
	c.FPCR = uint64(le.Uint32(b[sbNS+516:]))
}

func (s *stubProc) setSigV(c *a64.CPU) {
	b := s.sm.sig.block(s.idx)
	le := binary.LittleEndian
	for i := range c.V {
		le.PutUint64(b[sbNS+16*i:], c.V[i][0])
		le.PutUint64(b[sbNS+16*i+8:], c.V[i][1])
	}
	le.PutUint32(b[sbNS+512:], uint32(c.FPSR))
	le.PutUint32(b[sbNS+516:], uint32(c.FPCR))
}

// outsideGuest reports whether pc cannot be guest code that runs natively:
// it is the stub's (the fault handler, libSystem's _sigtramp).
func outsideGuest(pc uint64) bool { return pc < stubLow || pc >= stubHigh }

// stubSlowFaults leaves faults to Mach exceptions unless
// BACON_STUB_SIGFAULTS=1: faults by signal cost less each, but made no
// difference to whole programs (postgres starting) when measured.
var stubSlowFaults = os.Getenv("BACON_STUB_SIGFAULTS") == ""
