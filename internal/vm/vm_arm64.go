package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/shibukawa/bacon/internal/arm64"
)

// This file is the hypervisor-independent part of an arm64 machine. Each
// hypervisor provides the rest in hv_<GOOS>_arm64.go (WHP: windows,
// Hypervisor.framework: darwin):
//
//	type machState struct   // embedded in Machine
//	type vpState struct     // embedded in VCPU
//	func NewMachine(Config) (*Machine, error)
//	func (*Machine) Close()
//	func (*Machine) bindVP(v *VCPU, idx uint32) error // v's thread takes VP idx (pool)
//	func (*Machine) unbindVP(v *VCPU)                 // before the VP goes back to the pool
//	func (*Machine) cancelVP(idx uint32) error        // from any thread
//	func (*VCPU) hvInit() error                       // before initMode loads the EL1 registers
//	func (*VCPU) getRegs(names []reg, vals []uint64) error
//	func (*VCPU) setRegs(names []reg, vals []uint64) error
//	func (*VCPU) getQ(*[32][2]uint64) error
//	func (*VCPU) setQ(*[32][2]uint64) error
//	func (*VCPU) GuestCounter() (uint64, error)
//	func (*VCPU) hvPastHvc()                          // resume after the stub's hvc (resumeStub)
//	func (*VCPU) hvKick() bool                        // make the run leave once it is back at EL0 (Run)
//	func (*VCPU) hvRun(*vpExit) error
//
// The guest physical memory of PhysMem is the host memory of hostmem_*.go.

const (
	// Kernel stub, mapped through TTBR1 (EL1 only).
	KernelVA    = 0xFFFF_FFFF_FFFF_0000
	VectorsVA   = KernelVA
	FlushVA     = KernelVA + 0x800 // tlbi + eret
	El1StackTop = KernelVA + 0x2000

	// Per-vCPU pages, two each: the vector page (arm64.VCPUVectors), then
	// the scratch page with the scratch area at the bottom (read by the
	// host after a trap) and the EL1 stack growing down from the top.
	perVCPUBase = 0xFFFF_FFFF_FFE0_0000
	perVCPUSize = 0x2000
	scratchOff  = 0x1000 // the scratch page within the vCPU's pages
)

func perVCPUVA(i uint32) uint64 { return perVCPUBase + uint64(i)*perVCPUSize }

// reg names a vCPU register independently of the hypervisor.
type reg uint8

const (
	rX0  reg = iota // rX0+n is Xn, n < 31
	rSP0 reg = iota + 30
	rSP1
	rPC
	rPSTATE
	rELR1
	rSPSR1
	rESR1
	rFAR1
	rTPIDR0
	rTPIDR1
	rFPCR
	rFPSR
	rSCTLR1
	rTCR1
	rMAIR1
	rCPACR1
	rTTBR0
	rTTBR1
	rVBAR1
	rCNTKCTL1
	numRegs
)

func rX(n int) reg { return rX0 + reg(n) }

// Machine is one VM: RAM, kernel stub, and a pool of vCPUs.
type Machine struct {
	machState
	Mem   *PhysMem
	ktabs *arm64.Tables
	tcr   uint64

	vpPool
	scratchPA []uint64 // per-vCPU scratch page physical address
	vecPA     []uint64 // per-vCPU vector page physical address

	// fastPath puts the fast path of system calls into the vector pages
	// (arm64.VCPUVectors); the hypervisor's part sets it before
	// buildKernel.
	fastPath bool
	sctlr    uint64 // SCTLR_EL1, if not arm64.SCTLR
}

// buildKernel creates the TTBR1 tables with the vector/flush page and an
// EL1 stack page.
func (m *Machine) buildKernel(nvp uint32) error {
	t, err := arm64.New(m.Mem, true)
	if err != nil {
		return err
	}
	m.ktabs = t
	code, err := m.Mem.AllocPage()
	if err != nil {
		return err
	}
	page := m.Mem.Page(code)
	copy(page, arm64.VectorTable())
	// Local (non-broadcast) maintenance only: an inner-shareable TLBI makes
	// the hypervisor wait for every VP, including ones whose host thread is
	// blocked outside WHvRunVirtualProcessor. Other vCPUs are kicked by the
	// kernel and flush themselves on re-entry instead.
	copy(page[FlushVA-KernelVA:], arm64.Words(
		0xD503379F, // dsb nsh
		0xD508871F, // tlbi vmalle1
		0xD508751F, // ic iallu
		0xD503379F, // dsb nsh
		arm64.ISB,
		arm64.ERET,
	))
	if err := t.Map(KernelVA, code, arm64.ProtKernel|arm64.ProtRead|arm64.ProtExec, 0); err != nil {
		return err
	}
	stack, err := m.Mem.AllocPage()
	if err != nil {
		return err
	}
	if err := t.Map(KernelVA+0x1000, stack, arm64.ProtKernel|arm64.ProtRead|arm64.ProtWrite, 0); err != nil {
		return err
	}
	// Per-vCPU vector page and scratch + EL1 stack page.
	if uint64(nvp)*perVCPUSize > KernelVA-perVCPUBase {
		return fmt.Errorf("vm: too many vCPUs (%d)", nvp)
	}
	m.scratchPA = make([]uint64, nvp)
	m.vecPA = make([]uint64, nvp)
	vectors := arm64.VCPUVectors(m.fastPath)
	for i := uint32(0); i < nvp; i++ {
		vec, err := m.Mem.AllocPage()
		if err != nil {
			return err
		}
		copy(m.Mem.Page(vec), vectors)
		if err := t.Map(perVCPUVA(i), vec, arm64.ProtKernel|arm64.ProtRead|arm64.ProtWrite|arm64.ProtExec, 0); err != nil {
			return err
		}
		pa, err := m.Mem.AllocPage()
		if err != nil {
			return err
		}
		if err := t.Map(perVCPUVA(i)+scratchOff, pa, arm64.ProtKernel|arm64.ProtRead|arm64.ProtWrite, 0); err != nil {
			return err
		}
		m.scratchPA[i], m.vecPA[i] = pa, vec
	}
	return nil
}

// VCPU is one virtual processor bound to a guest thread.
type VCPU struct {
	vpState
	bound   time.Time // when it took its VP (ShouldYield)
	m       *Machine
	Index   uint32
	root    uint64
	scratch []byte // host view of this vCPU's scratch page
	vec     []byte // host view of this vCPU's vector page

	// Fast resume (see arm64.VCPUVectors). stubbed means the vCPU is
	// stopped at its stub's hvc after the trap Run returned, with its
	// context unchanged since, so that Run can let the stub continue
	// instead of writing registers. Requests collect until then.
	stubbed  bool
	wantRoot uint64 // TTBR0 for the next Run (SetRoot)
	ret      uint64 // X0 for the next Run, if hasRet
	hasRet   bool
	// FlushGen is the address space TLB generation this vCPU has seen.
	FlushGen uint64
	// TLB describes the changes behind FlushGen, if set; with SetRoot.
	TLB    TLBLog
	parked bool // holds no VP; the context is in saved
	saved  Regs
	// kicked: the run was canceled in the EL1 code, which may go back to
	// EL0 rather than leave, and an IRQ makes it leave there (hvKick).
	kicked bool
}

var modeNames = []reg{rSCTLR1, rTCR1, rMAIR1, rCPACR1, rTTBR1, rVBAR1, rSP1, rTPIDR1, rCNTKCTL1}

// initMode loads the system registers for EL0 execution. It also (re)binds
// the per-vCPU scratch page, because Unpark may move the vCPU to a new VP
// index with its own scratch page.
func (v *VCPU) initMode() error {
	m := v.m
	v.scratch = m.Mem.Page(m.scratchPA[v.Index])
	v.vec = m.Mem.Page(m.vecPA[v.Index])
	v.leaveStub()
	if err := v.hvInit(); err != nil {
		return err
	}
	sctlr := m.sctlr
	if sctlr == 0 {
		sctlr = arm64.SCTLR
	}
	return v.setRegs(modeNames,
		[]uint64{sctlr, m.tcr, arm64.MAIR, arm64.CPACR, m.ktabs.Root, perVCPUVA(v.Index), perVCPUVA(v.Index) + perVCPUSize, perVCPUVA(v.Index) + scratchOff, 0x3})
}

// SetRoot switches the address space (TTBR0_EL1 value from mm).
// It takes effect at the next Run.
func (v *VCPU) SetRoot(ttbr0 uint64) error {
	v.wantRoot = ttbr0
	return nil
}

// leaveStub records that the vCPU's context was replaced (or is about to
// leave the stub), so that the next Run must not use the fast resume.
func (v *VCPU) leaveStub() {
	v.stubbed, v.hasRet = false, false
}

// resumeStub lets a stubbed vCPU continue after its hvc without writing
// registers: the requests go to the scratch page and the stub's post-hvc
// path, where the vCPU continues, applies them.
func (v *VCPU) resumeStub(flush bool) {
	le := binary.LittleEndian
	var flags uint64
	if v.hasRet {
		le.PutUint64(v.scratch[arm64.ScratchRet:], v.ret)
		flags |= arm64.ResumeRet
	}
	if flush {
		flags |= arm64.ResumeFlush
	}
	if v.root != v.wantRoot {
		le.PutUint64(v.scratch[arm64.ScratchRoot:], v.wantRoot)
		flags |= arm64.ResumeRoot
		v.root = v.wantRoot
	}
	le.PutUint64(v.scratch[arm64.ScratchFlags:], flags)
	v.hvPastHvc()
	v.leaveStub()
}

// Regs is the EL0 thread context.
type Regs struct {
	X      [31]uint64
	SP     uint64
	PC     uint64
	PSTATE uint64
	TPIDR  uint64
	V      [32][2]uint64
	FPCR   uint64
	FPSR   uint64
}

// NewUserRegs returns a fresh context starting at pc with stack sp.
func NewUserRegs(pc, sp uint64) Regs { return Regs{PC: pc, SP: sp} }

func (r *Regs) Pc() uint64      { return r.PC }
func (r *Regs) SetPc(v uint64)  { r.PC = v }
func (r *Regs) Sp() uint64      { return r.SP }
func (r *Regs) SetSp(v uint64)  { r.SP = v }
func (r *Regs) SetRet(v uint64) { r.X[0] = v }
func (r *Regs) SetTLS(v uint64) { r.TPIDR = v }
func (r *Regs) TLS() uint64     { return r.TPIDR }

var gpNames = func() []reg {
	n := make([]reg, 0, 36)
	for i := 0; i < 31; i++ {
		n = append(n, rX(i))
	}
	return append(n, rSP0, rELR1, rSPSR1, rTPIDR0, rFPCR, rFPSR)
}()

var setNames = append(append([]reg{}, gpNames...), rPC, rPSTATE)

// GetRegs reads the full EL0 context. Valid while stopped in an exception
// taken from EL0 (PC/PSTATE come from ELR/SPSR).
func (v *VCPU) GetRegs(r *Regs) error {
	vals := make([]uint64, len(gpNames))
	if err := v.getRegs(gpNames, vals); err != nil {
		return err
	}
	copy(r.X[:], vals[:31])
	r.SP, r.PC, r.PSTATE, r.TPIDR, r.FPCR, r.FPSR = vals[31], vals[32], vals[33], vals[34], vals[35], vals[36]
	if v.hasRet {
		r.X[0] = v.ret // returned, but the stub has not loaded it yet
	}
	return v.getQ(&r.V)
}

// SetRegs loads a full EL0 context; the next Run enters EL0 at r.PC.
func (v *VCPU) SetRegs(r *Regs) error {
	vals := make([]uint64, 0, len(gpNames)+2)
	vals = append(vals, r.X[:]...)
	vals = append(vals, r.SP, r.PC, r.PSTATE, r.TPIDR, r.FPCR, r.FPSR)
	// Also point the live PC/PSTATE at EL0, otherwise the guest would
	// re-execute the vector's hvc and report the old exception again.
	vals = append(vals, r.PC, r.PSTATE)
	v.leaveStub()
	if err := v.setRegs(setNames, vals); err != nil {
		return err
	}
	return v.setQ(&r.V)
}

// UserSP returns the EL0 stack pointer.
func (v *VCPU) UserSP() (uint64, error) {
	var sp [1]uint64
	err := v.getRegs([]reg{rSP0}, sp[:])
	return sp[0], err
}

// archTrap holds the raw exception state.
type archTrap struct {
	esr, far, elr, spsr uint64
	x                   [9]uint64 // X0..X8 at the hvc
	vector              uint16
}

var excNames = []reg{rESR1, rFAR1, rELR1, rSPSR1}

// exitKind is what made hvRun return.
type exitKind int

const (
	exitHvc      exitKind = iota // an hvc: imm and x are set
	exitCanceled                 // Cancel, or a spurious stop
	exitOther                    // unexpected; desc says what
)

type vpExit struct {
	kind exitKind
	imm  uint16
	x    [9]uint64
	desc string
}

// Run enters the guest. flush requests a TLB/I-cache invalidation first.
// It returns the next trap taken from EL0.
func (v *VCPU) Run(flush bool, t *Trap) error {
	v.kicked = false
	if v.stubbed {
		v.resumeStub(flush)
		flush = false
	} else if v.root != v.wantRoot {
		if err := v.setRegs([]reg{rTTBR0}, []uint64{v.wantRoot}); err != nil {
			return err
		}
		v.root = v.wantRoot
	}
	if flush {
		// Enter at the EL1 flush routine, which erets to ELR/SPSR.
		if err := v.setRegs([]reg{rPC, rPSTATE}, []uint64{FlushVA, 0x3C5}); err != nil {
			return err
		}
	}
	for {
		var e vpExit
		if err := v.hvRun(&e); err != nil {
			return err
		}
		switch e.kind {
		case exitHvc:
			if e.imm == arm64.VecLowerA64IRQ && v.kicked {
				// The IRQ of hvKick, taken on the way back to EL0:
				// ELR and SPSR hold the EL0 state, to which the
				// vector's eret after the hvc returns.
				v.kicked = false
				return ErrCanceled
			}
			if e.imm != arm64.VecLowerA64Sync {
				// An exception from inside the EL1 stub itself: unexpected.
				var vals [4]uint64
				v.getRegs(excNames, vals[:])
				return fmt.Errorf("vcpu %d: exception in EL1 stub (vector %d, esr=%#x elr=%#x far=%#x)", v.Index, e.imm, vals[0], vals[2], vals[1])
			}
			// The fast sync stub wrote the trap cause to the scratch page.
			le := binary.LittleEndian
			a := archTrap{
				esr:    le.Uint64(v.scratch[arm64.ScratchESR:]),
				elr:    le.Uint64(v.scratch[arm64.ScratchELR:]),
				spsr:   le.Uint64(v.scratch[arm64.ScratchSPSR:]),
				far:    le.Uint64(v.scratch[arm64.ScratchFAR:]),
				x:      e.x,
				vector: e.imm,
			}
			if v.emulate(&a) {
				// Handled transparently: resume after the instruction.
				if err := v.ResumeAt(a.elr+4, a.spsr); err != nil {
					return err
				}
				continue
			}
			*t = Trap{arch: a}
			v.decode(t)
			v.stubbed = true
			return nil
		case exitCanceled:
			// Stopped asynchronously. If it was running user code, make
			// ELR/SPSR describe the interrupted EL0 state so that GetRegs,
			// signal delivery and the flush routine (which erets) resume there.
			var st [2]uint64
			if err := v.getRegs([]reg{rPC, rPSTATE}, st[:]); err != nil {
				return err
			}
			if st[1]&0xF != 0 {
				// Stopped inside our EL1 stub (vector entry before its hvc,
				// or the TLB flush routine). Let it finish: interrupting
				// here would lose a pending syscall or a TLB flush. The
				// fast path of system calls goes back to EL0 instead of
				// leaving: an IRQ makes the vCPU leave once it has.
				if v.hvKick() {
					v.kicked = true
				}
				continue
			}
			if err := v.setRegs([]reg{rELR1, rSPSR1}, st[:]); err != nil {
				return err
			}
			return ErrCanceled
		default:
			return fmt.Errorf("vcpu %d: %s", v.Index, e.desc)
		}
	}
}

// decode classifies the exception.
func (v *VCPU) decode(t *Trap) {
	a := &t.arch
	ec := arm64.ESRClass(a.esr)
	t.PC = a.elr
	t.Info = fmt.Sprintf("ec=%#x esr=%#x elr=%#x far=%#x", ec, a.esr, a.elr, a.far)
	switch ec {
	case arm64.ECSVC64:
		t.Kind = TrapSyscall
		t.PC = a.elr - 4
		t.Nr = a.x[8]
		copy(t.Args[:], a.x[:])
	case arm64.ECDAbortLower, arm64.ECIAbortLower:
		fsc := arm64.AbortFSC(a.esr)
		t.Addr = a.far
		t.Exec = ec == arm64.ECIAbortLower
		t.Write = ec == arm64.ECDAbortLower && arm64.AbortWnR(a.esr)
		// Cache maintenance ops report WnR=1 (CM bit 8); treat as read.
		if a.esr&(1<<8) != 0 {
			t.Write = false
		}
		switch {
		case arm64.FSCIsTranslation(fsc), arm64.FSCIsPermission(fsc), arm64.FSCIsAccessFlag(fsc):
			t.Kind = TrapPageFault
		case fsc == 0x21:
			t.Kind = TrapAlignment
		default:
			t.Kind = TrapSegv
		}
	case arm64.ECBRK64:
		t.Kind = TrapBreakpoint
		t.Addr = a.elr
	case arm64.ECPCAlign, arm64.ECSPAlign:
		t.Kind = TrapAlignment
		t.Addr = a.far
	case arm64.ECFP64:
		t.Kind = TrapFPE
		t.Addr = a.elr
	case arm64.ECSysReg, arm64.ECUnknown, arm64.ECIllegal:
		t.Kind = TrapIllegal
		t.Addr = a.elr
	default:
		t.Kind = TrapUnknown
		t.Addr = a.elr
	}
}

// emulate handles EL0 accesses to ID registers (MRS) that trap.
func (v *VCPU) emulate(a *archTrap) bool {
	if arm64.ESRClass(a.esr) != arm64.ECSysReg {
		return false
	}
	iss := a.esr & 0x1FFFFFF
	if iss&1 == 0 {
		return false // only reads
	}
	rt := int(iss>>5) & 0x1F
	op0 := (iss >> 20) & 3
	op2 := (iss >> 17) & 7
	op1 := (iss >> 14) & 7
	crn := (iss >> 10) & 0xF
	crm := (iss >> 1) & 0xF
	if !(op0 == 3 && op1 == 0 && crn == 0) {
		return false
	}
	var val uint64
	if crm == 0 && op2 == 0 {
		val = 0x410FD4F0 // MIDR: generic
	}
	if rt != 31 {
		v.setRegs([]reg{rX(rt)}, []uint64{val})
	}
	return true
}

// ResumeAt resumes EL0 at pc with pstate.
func (v *VCPU) ResumeAt(pc, pstate uint64) error {
	v.leaveStub()
	return v.setRegs([]reg{rPC, rPSTATE, rELR1, rSPSR1}, []uint64{pc, pstate, pc, pstate})
}

// FinishSyscall moves a context read during system call t past the SVC
// instruction. ELR already points behind it, so there is nothing to do.
func (r *Regs) FinishSyscall(t *Trap) {}

// ReturnSyscall completes a system call trap with result ret.
func (v *VCPU) ReturnSyscall(t *Trap, ret uint64) error {
	if v.stubbed {
		v.ret, v.hasRet = ret, true
		return nil
	}
	a := &t.arch
	return v.setRegs([]reg{rPC, rPSTATE, rX0, rELR1, rSPSR1}, []uint64{a.elr, a.spsr, ret, a.elr, a.spsr})
}

// Resume re-executes the trapping instruction (after a fixed fault).
func (v *VCPU) Resume(t *Trap) error {
	if v.stubbed {
		return nil // the stub erets to ELR, the faulting instruction
	}
	return v.ResumeAt(t.arch.elr, t.arch.spsr)
}

// RestartSyscall makes the next Run execute the system call again with its
// original arguments (after ReturnSyscall).
func (v *VCPU) RestartSyscall(t *Trap) error {
	pc := t.arch.elr - 4
	// Also PSTATE: after a fast ReturnSyscall the vCPU is still in the stub.
	v.leaveStub()
	return v.setRegs([]reg{rX0, rPC, rPSTATE, rELR1, rSPSR1}, []uint64{t.Args[0], pc, t.arch.spsr, pc, t.arch.spsr})
}

// SetSyscallRet overrides the result register.
func (v *VCPU) SetSyscallRet(ret uint64) error {
	if v.stubbed {
		v.ret, v.hasRet = ret, true
		return nil
	}
	return v.setRegs([]reg{rX0}, []uint64{ret})
}

// DebugState describes where the vCPU is (for diagnostics).
func (v *VCPU) DebugState() string {
	vals := make([]uint64, 5)
	v.getRegs([]reg{rPC, rPSTATE, rELR1, rESR1, rSP0}, vals)
	return fmt.Sprintf("pc=%#x pstate=%#x elr=%#x esr=%#x sp0=%#x", vals[0], vals[1], vals[2], vals[3], vals[4])
}

// RewindSyscall turns a context read while system call t was in progress
// (before ReturnSyscall) into one that executes the call again.
func (r *Regs) RewindSyscall(t *Trap) {
	r.PC = t.arch.elr - 4
	r.X[0] = t.Args[0]
}

// Load fills a new machine's RAM from a checkpoint (see PhysMem.Load). m
// must have the configuration of the saved machine: building the kernel stub
// allocates the same pages in the same order, so the saved RAM holds an
// identical stub.
func (m *Machine) Load(r io.Reader, img *MemImage) (map[uint64]uint64, error) {
	if uint32(len(m.scratchPA)) != m.n {
		return nil, errors.New("vm: machine layout does not match the checkpoint")
	}
	return m.Mem.Load(r, img)
}
