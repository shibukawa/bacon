//go:build windows && arm64

package vm

import (
	"errors"
	"fmt"
	"sync"

	"github.com/shibukawa/tct/internal/arm64"
	"github.com/shibukawa/tct/internal/whp"
)

const (
	RAMBase = 0x4000_0000

	// Kernel stub, mapped through TTBR1 (EL1 only).
	KernelVA    = 0xFFFF_FFFF_FFFF_0000
	VectorsVA   = KernelVA
	FlushVA     = KernelVA + 0x800 // tlbi + eret
	El1StackTop = KernelVA + 0x2000
)

// Machine is one partition: RAM, kernel stub, and a pool of vCPUs.
type Machine struct {
	Part  *whp.Partition
	Mem   *PhysMem
	ktabs *arm64.Tables
	tcr   uint64

	mu     sync.Mutex
	freeVP []uint32
	cond   *sync.Cond
}

type Config struct {
	RAM  uint64 // bytes
	VCPU uint32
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
	if err := part.MapGpa(mem.HostAddr(), RAMBase, cfg.RAM, whp.MapRead|whp.MapWrite|whp.MapExecute); err != nil {
		part.Close()
		mem.Close()
		return nil, err
	}
	m := &Machine{Part: part, Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(ipa))}
	m.cond = sync.NewCond(&m.mu)
	if err := m.buildKernel(); err != nil {
		m.Close()
		return nil, err
	}
	for i := int(cfg.VCPU) - 1; i >= 0; i-- {
		m.freeVP = append(m.freeVP, uint32(i))
	}
	return m, nil
}

func (m *Machine) Close() {
	m.Part.Close()
	m.Mem.Close()
}

// buildKernel creates the TTBR1 tables with the vector/flush page and an
// EL1 stack page.
func (m *Machine) buildKernel() error {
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
	return t.Map(KernelVA+0x1000, stack, arm64.ProtKernel|arm64.ProtRead|arm64.ProtWrite, 0)
}

// VCPU is one virtual processor bound to a guest thread.
type VCPU struct {
	m     *Machine
	Index uint32
	ttbr0 uint64
	ctx   whp.ExitContext
	// FlushGen is the address space TLB generation this vCPU has seen.
	FlushGen uint64
}

// AcquireVCPU takes a VP from the pool (blocking) and initializes its
// system registers for EL0 execution under ttbr0.
func (m *Machine) AcquireVCPU() (*VCPU, error) {
	m.mu.Lock()
	for len(m.freeVP) == 0 {
		m.cond.Wait()
	}
	idx := m.freeVP[len(m.freeVP)-1]
	m.freeVP = m.freeVP[:len(m.freeVP)-1]
	m.mu.Unlock()
	v := &VCPU{m: m, Index: idx}
	// Secondary VPs start parked (waiting for PSCI CPU_ON); wake it.
	var act [1]uint64
	if err := m.Part.GetRegs(idx, []whp.Reg{whp.InternalActivityState}, act[:]); err == nil && act[0] != 0 {
		if err := m.Part.SetRegs(idx, []whp.Reg{whp.InternalActivityState}, []uint64{0}); err != nil {
			v.Release()
			return nil, err
		}
	}
	err := m.Part.SetRegs(idx,
		[]whp.Reg{whp.SctlrEl1, whp.TcrEl1, whp.MairEl1, whp.CpacrEl1, whp.Ttbr1El1, whp.VbarEl1, whp.SpEl1, whp.CntkctlEl1},
		[]uint64{arm64.SCTLR, m.tcr, arm64.MAIR, arm64.CPACR, m.ktabs.Root, VectorsVA, El1StackTop, 0x3})
	if err != nil {
		v.Release()
		return nil, err
	}
	return v, nil
}

func (m *Machine) ReleaseIndex(idx uint32) {
	m.mu.Lock()
	m.freeVP = append(m.freeVP, idx)
	m.mu.Unlock()
	m.cond.Signal()
}

// Release returns the VP to the pool.
func (v *VCPU) Release() {
	v.m.ReleaseIndex(v.Index)
}

// SetTTBR0 switches the address space.
func (v *VCPU) SetTTBR0(ttbr0 uint64) error {
	if v.ttbr0 == ttbr0 {
		return nil
	}
	v.ttbr0 = ttbr0
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Ttbr0El1}, []uint64{ttbr0})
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
	return v.m.Part.GetRegs128(v.Index, fpNames, r.V[:])
}

// SetRegs loads a full EL0 context; the next Resume enters EL0 at r.PC.
func (v *VCPU) SetRegs(r *Regs) error {
	vals := make([]uint64, 0, len(gpNames)+2)
	vals = append(vals, r.X[:]...)
	vals = append(vals, r.SP, r.PC, r.PSTATE, r.TPIDR, r.FPCR, r.FPSR)
	// Also point the live PC/PSTATE at EL0, otherwise the guest would
	// re-execute the vector's hvc and report the old exception again.
	vals = append(vals, r.PC, r.PSTATE)
	if err := v.m.Part.SetRegs(v.Index, setNames, vals); err != nil {
		return err
	}
	return v.m.Part.SetRegs128(v.Index, fpNames, r.V[:])
}

func (v *VCPU) Set(names []whp.Reg, vals []uint64) error {
	return v.m.Part.SetRegs(v.Index, names, vals)
}

func (v *VCPU) Get(names []whp.Reg, vals []uint64) error {
	return v.m.Part.GetRegs(v.Index, names, vals)
}

// Exception is an EL0 exception delivered to the host.
type Exception struct {
	ESR, FAR, ELR, SPSR uint64
	X                   [18]uint64 // X0..X17 at the time of the trap
	Vector              uint16
}

// ErrCanceled is returned when the run was canceled (signal delivery etc).
var ErrCanceled = errors.New("vcpu canceled")

var excNames = []whp.Reg{whp.EsrEl1, whp.FarEl1, whp.ElrEl1, whp.SpsrEl1}

// Run enters the guest. flush requests a TLB/I-cache invalidation first.
// It returns the next exception taken from EL0.
func (v *VCPU) Run(flush bool, e *Exception) error {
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
			e.Vector = v.ctx.HvcImm()
			for i := range e.X {
				e.X[i] = v.ctx.HvcX(i)
			}
			var vals [4]uint64
			if err := v.m.Part.GetRegs(v.Index, excNames, vals[:]); err != nil {
				return err
			}
			e.ESR, e.FAR, e.ELR, e.SPSR = vals[0], vals[1], vals[2], vals[3]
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

// ReturnToUser sets the state so the next Run resumes EL0 at pc with x0.
func (v *VCPU) ReturnToUser(pc, pstate, x0 uint64) error {
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Pc, whp.Pstate, whp.X0, whp.ElrEl1, whp.SpsrEl1},
		[]uint64{pc, pstate, x0, pc, pstate})
}

// ResumeUser resumes EL0 at pc without touching general registers.
func (v *VCPU) ResumeUser(pc, pstate uint64) error {
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Pc, whp.Pstate, whp.ElrEl1, whp.SpsrEl1},
		[]uint64{pc, pstate, pc, pstate})
}

func (v *VCPU) Cancel() error { return v.m.Part.Cancel(v.Index) }
