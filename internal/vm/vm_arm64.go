//go:build windows && arm64

package vm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/whp"
)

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

// Machine is one partition: RAM, kernel stub, and a pool of vCPUs.
type Machine struct {
	Part  *whp.Partition
	Mem   *PhysMem
	ktabs *arm64.Tables
	tcr   uint64

	vpPool
	scratchPA []uint64 // per-vCPU scratch page physical address
	vecPA     []uint64 // per-vCPU vector page physical address
}

func NewMachine(cfg Config) (*Machine, error) {
	if !whp.Present() {
		return nil, errors.New("Windows Hypervisor Platform is not available (enable the \"Windows Hypervisor Platform\" optional feature)")
	}
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	ipa := whp.IPABits()
	if RAMBase+cfg.RAM > 1<<uint(ipa) {
		return nil, fmt.Errorf("RAM %d exceeds %d-bit IPA", cfg.RAM, ipa)
	}
	part, err := whp.NewPartition(cfg.VCPU)
	if err != nil {
		return nil, err
	}
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		part.Close()
		return nil, err
	}
	host := mem.HostAddr()
	mem.setRAMHooks(func(off, size uint64) error {
		return part.MapGpa(host+uintptr(off), RAMBase+off, size, whp.MapRead|whp.MapWrite|whp.MapExecute)
	}, func(off, size uint64) error { return part.UnmapGpa(RAMBase+off, size) })
	top := uint64(1) << uint(whp.IPABits())
	if cfg.Shared != nil {
		top = mem.attachShared(cfg.Shared, top, part.MapGpa)
	}
	mem.setWindowHooks(part.MapGpa, part.UnmapGpa, top)
	m := &Machine{Part: part, Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(ipa))}
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func (m *Machine) Close() {
	m.Mem.StopRelease()
	m.Part.Close()
	m.Mem.Close()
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
	vectors := arm64.VCPUVectors()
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
	m       *Machine
	Index   uint32
	root    uint64
	ctx     whp.ExitContext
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
	parked   bool // holds no VP; the context is in saved
	saved    Regs
}

// initMode loads the system registers for EL0 execution. It also (re)binds
// the per-vCPU scratch page, because Unpark may move the vCPU to a new VP
// index with its own scratch page.
func (v *VCPU) initMode() error {
	m := v.m
	v.scratch = m.Mem.Page(m.scratchPA[v.Index])
	v.vec = m.Mem.Page(m.vecPA[v.Index])
	v.leaveStub()
	// Secondary VPs start parked (waiting for PSCI CPU_ON); wake it.
	var act [1]uint64
	if err := m.Part.GetRegs(v.Index, []whp.Reg{whp.InternalActivityState}, act[:]); err == nil && act[0] != 0 {
		if err := m.Part.SetRegs(v.Index, []whp.Reg{whp.InternalActivityState}, []uint64{0}); err != nil {
			return err
		}
	}
	return m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.SctlrEl1, whp.TcrEl1, whp.MairEl1, whp.CpacrEl1, whp.Ttbr1El1, whp.VbarEl1, whp.SpEl1, whp.TpidrEl1, whp.CntkctlEl1},
		[]uint64{arm64.SCTLR, m.tcr, arm64.MAIR, arm64.CPACR, m.ktabs.Root, perVCPUVA(v.Index), perVCPUVA(v.Index) + perVCPUSize, perVCPUVA(v.Index) + scratchOff, 0x3})
}

// GuestCounter returns the partition's virtual counter (CNTVCT_EL0) as of
// the vCPU's last exit. The vCPU must be stopped.
func (v *VCPU) GuestCounter() (uint64, error) {
	var c [1]uint64
	err := v.m.Part.GetRegs(v.Index, []whp.Reg{whp.CntvctEl0}, c[:])
	return c[0], err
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

var procFlushInstructionCache = syscall.NewLazyDLL("kernel32.dll").NewProc("FlushInstructionCache")

// resumeStub lets a stubbed vCPU continue after its hvc without writing
// registers: the requests go to the scratch page and the hvc is replaced
// by a branch to the stub's post-hvc path, which restores it.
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
	site := unsafe.Pointer(&v.vec[arm64.VCPUSiteOff])
	atomic.StoreUint32((*uint32)(site), arm64.VCPUSiteJmp)
	// Clean and invalidate to the point of unification for all cores (the
	// VP may run anywhere); entering the guest synchronizes the context.
	procFlushInstructionCache.Call(^uintptr(0), uintptr(site), 4)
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

var gpNames = func() []whp.Reg {
	n := make([]whp.Reg, 0, 36)
	for i := 0; i < 31; i++ {
		n = append(n, whp.Xn(i))
	}
	return append(n, whp.SpEl0, whp.ElrEl1, whp.SpsrEl1, whp.TpidrEl0, whp.Fpcr, whp.Fpsr)
}()

var setNames = append(append([]whp.Reg{}, gpNames...), whp.Pc, whp.Pstate)

var fpNames = func() []whp.Reg {
	n := make([]whp.Reg, 32)
	for i := range n {
		n[i] = whp.Qn(i)
	}
	return n
}()

// GetRegs reads the full EL0 context. Valid while stopped in an exception
// taken from EL0 (PC/PSTATE come from ELR/SPSR).
func (v *VCPU) GetRegs(r *Regs) error {
	vals := make([]uint64, len(gpNames))
	if err := v.m.Part.GetRegs(v.Index, gpNames, vals); err != nil {
		return err
	}
	copy(r.X[:], vals[:31])
	r.SP, r.PC, r.PSTATE, r.TPIDR, r.FPCR, r.FPSR = vals[31], vals[32], vals[33], vals[34], vals[35], vals[36]
	if v.hasRet {
		r.X[0] = v.ret // returned, but the stub has not loaded it yet
	}
	return v.m.Part.GetRegs128(v.Index, fpNames, r.V[:])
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
	if err := v.m.Part.SetRegs(v.Index, setNames, vals); err != nil {
		return err
	}
	return v.m.Part.SetRegs128(v.Index, fpNames, r.V[:])
}

// UserSP returns the EL0 stack pointer.
func (v *VCPU) UserSP() (uint64, error) {
	var sp [1]uint64
	err := v.m.Part.GetRegs(v.Index, []whp.Reg{whp.SpEl0}, sp[:])
	return sp[0], err
}

// archTrap holds the raw exception state.
type archTrap struct {
	esr, far, elr, spsr uint64
	x0                  uint64
	vector              uint16
}

var excNames = []whp.Reg{whp.EsrEl1, whp.FarEl1, whp.ElrEl1, whp.SpsrEl1}

// Run enters the guest. flush requests a TLB/I-cache invalidation first.
// It returns the next trap taken from EL0.
func (v *VCPU) Run(flush bool, t *Trap) error {
	if v.stubbed {
		v.resumeStub(flush)
		flush = false
	} else if v.root != v.wantRoot {
		if err := v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Ttbr0El1}, []uint64{v.wantRoot}); err != nil {
			return err
		}
		v.root = v.wantRoot
	}
	if flush {
		// Enter at the EL1 flush routine, which erets to ELR/SPSR.
		if err := v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Pc, whp.Pstate}, []uint64{FlushVA, 0x3C5}); err != nil {
			return err
		}
	}
	for {
		if err := v.m.Part.Run(v.Index, &v.ctx); err != nil {
			return err
		}
		switch v.ctx.Reason() {
		case whp.ExitHypercall:
			vector := v.ctx.HvcImm()
			if vector != arm64.VecLowerA64Sync {
				// An exception from inside the EL1 stub itself: unexpected.
				var vals [4]uint64
				v.m.Part.GetRegs(v.Index, excNames, vals[:])
				return fmt.Errorf("vcpu %d: exception in EL1 stub (vector %d, esr=%#x elr=%#x far=%#x)", v.Index, vector, vals[0], vals[2], vals[1])
			}
			// The fast sync stub wrote the trap cause to the scratch page.
			le := binary.LittleEndian
			a := archTrap{
				esr:    le.Uint64(v.scratch[arm64.ScratchESR:]),
				elr:    le.Uint64(v.scratch[arm64.ScratchELR:]),
				spsr:   le.Uint64(v.scratch[arm64.ScratchSPSR:]),
				far:    le.Uint64(v.scratch[arm64.ScratchFAR:]),
				x0:     v.ctx.HvcX(0),
				vector: vector,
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
		case whp.ExitCanceled:
			// Stopped asynchronously. If it was running user code, make
			// ELR/SPSR describe the interrupted EL0 state so that GetRegs,
			// signal delivery and the flush routine (which erets) resume there.
			var st [2]uint64
			if err := v.m.Part.GetRegs(v.Index, []whp.Reg{whp.Pc, whp.Pstate}, st[:]); err != nil {
				return err
			}
			if st[1]&0xF != 0 {
				// Stopped inside our EL1 stub (vector entry before its hvc,
				// or the TLB flush routine). Let it finish: interrupting
				// here would lose a pending syscall or a TLB flush.
				continue
			}
			if err := v.m.Part.SetRegs(v.Index, []whp.Reg{whp.ElrEl1, whp.SpsrEl1}, st[:]); err != nil {
				return err
			}
			return ErrCanceled
		default:
			return fmt.Errorf("vcpu %d: unexpected exit %#x at pc=%#x cpsr=%#x (gpa=%#x syndrome=%#x)",
				v.Index, v.ctx.Reason(), v.ctx.Pc(), v.ctx.Cpsr(), v.ctx.Gpa(), v.ctx.Syndrome())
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
		x := v.ctx
		t.Nr = x.HvcX(8)
		for i := range t.Args {
			t.Args[i] = x.HvcX(i)
		}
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
		v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Xn(rt)}, []uint64{val})
	}
	return true
}

// ResumeAt resumes EL0 at pc with pstate.
func (v *VCPU) ResumeAt(pc, pstate uint64) error {
	v.leaveStub()
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Pc, whp.Pstate, whp.ElrEl1, whp.SpsrEl1},
		[]uint64{pc, pstate, pc, pstate})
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
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Pc, whp.Pstate, whp.X0, whp.ElrEl1, whp.SpsrEl1},
		[]uint64{a.elr, a.spsr, ret, a.elr, a.spsr})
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
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.X0, whp.Pc, whp.Pstate, whp.ElrEl1, whp.SpsrEl1}, []uint64{t.Args[0], pc, t.arch.spsr, pc, t.arch.spsr})
}

// SetSyscallRet overrides the result register.
func (v *VCPU) SetSyscallRet(ret uint64) error {
	if v.stubbed {
		v.ret, v.hasRet = ret, true
		return nil
	}
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.X0}, []uint64{ret})
}

// DebugState describes where the vCPU is (for diagnostics).
func (v *VCPU) DebugState() string {
	vals := make([]uint64, 5)
	v.m.Part.GetRegs(v.Index, []whp.Reg{whp.Pc, whp.Pstate, whp.ElrEl1, whp.EsrEl1, whp.SpEl0}, vals)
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
