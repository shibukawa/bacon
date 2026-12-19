//go:build darwin || windows || linux

package vm

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync/atomic"
	"unsafe"

	"github.com/shibukawa/bacon/internal/a64"
	"github.com/shibukawa/bacon/internal/arm64"
)

// The interpreter backend: guest code runs in internal/a64 instead of a
// virtual processor. It is slow, but needs nothing from the host: for Macs
// where Hypervisor.framework cannot be used (CI runners that are virtual
// machines themselves) and, later, for programs that the backend without a
// hypervisor cannot run natively (see docs/macos-without-hvf.md).
//
// Only EL0 is interpreted. The EL1 stub of vm_arm64.go is not run: where
// the hardware would enter it, the backend does what it does. An exception
// from EL0 stores ESR, ELR, SPSR and FAR in the scratch page and exits as
// the stub's hvc would; resuming after that hvc applies the requests of the
// scratch page and returns to ELR; entering at FlushVA flushes and returns.

// UseInterpreter reports whether BACON_BACKEND asks for the interpreter.
func UseInterpreter() bool { return os.Getenv("BACON_BACKEND") == "interp" }

// ipMachine is the interpreter's part of a Machine.
type ipMachine struct {
	slots []atomic.Pointer[ipVP] // per VP index, the bound vCPU
}

// ipVP is a vCPU of the interpreter.
type ipVP struct {
	cpu a64.CPU
	bus ipBus

	// The EL1 registers the stub protocol uses.
	el1        bool // stopped "in the stub"
	pc1        uint64
	elr, spsr  uint64
	esr, far   uint64
	tpidr1     uint64
	ttbr0      uint64
	sp1        uint64
	other      [numRegs]uint64 // registers the interpreter ignores
	pendPC     uint64
	pendPState uint64

	// native, if set, runs guest code in a stub process; the CPU is then
	// the register file, and interprets what cannot run natively
	// (stub_darwin_arm64.go).
	native    nativeRunner
	needFlush bool // the TLB was flushed since the last native run
	vStale    bool // V, FPCR and FPSR are in the stub's thread, not in cpu
	vDirty    bool // V, FPCR and FPSR in cpu must go to the stub's thread
	// xStale: X, SP and NZCV are in the stub's thread, not in cpu (PC is):
	// it stopped at a fault that may need nobody to look at them. What
	// reads or writes them gets them first (syncX).
	xStale  bool
	scratch []byte // the vCPU's, for the SPSR it reported (syncX)
}

// nativeRunner runs guest code natively for an interpreted vCPU.
type nativeRunner interface {
	// run runs the guest from the CPU's state until an exception that
	// the kernel handles.
	run(v *VCPU, p *ipVP) (*a64.Exception, error)
	// getV loads V, FPCR and FPSR from the native thread into c.
	getV(c *a64.CPU) error
	// getX loads X, SP and NZCV from the native thread into c.
	getX(c *a64.CPU) error
}

// flush forgets cached translations: the interpreter's TLB, and the
// mappings of the stub.
func (p *ipVP) flush() {
	p.cpu.Flush()
	p.needFlush = true
}

// syncV makes cpu hold the vector registers, FPCR and FPSR.
func (p *ipVP) syncV() {
	if p.vStale && p.native != nil {
		if err := p.native.getV(&p.cpu); err != nil {
			// The registers are lost; better to say so than go on with
			// wrong ones.
			panic(err)
		}
	}
	p.vStale = false
}

// syncX makes cpu hold X, SP and NZCV; at EL1 (the kernel deals with an
// exception), SPSR too, which had cpu's NZCV.
func (p *ipVP) syncX() {
	if !p.xStale {
		return
	}
	p.xStale = false
	if p.native == nil {
		return
	}
	if err := p.native.getX(&p.cpu); err != nil {
		panic(err) // as syncV
	}
	if p.el1 {
		p.spsr = p.spsr&^0xF000_0000 | p.cpu.NZCV
		if p.scratch != nil {
			binary.LittleEndian.PutUint64(p.scratch[arm64.ScratchSPSR:], p.spsr)
		}
	}
}

func (p *ipVP) getQ(q *[32][2]uint64) {
	p.syncV()
	*q = p.cpu.V
}

func (p *ipVP) setQ(q *[32][2]uint64) {
	p.syncV()
	p.cpu.V = *q
	p.vDirty = true
}

// ipBus walks the guest's stage 1 tables (4 KB granule, 48-bit VA) in guest
// physical memory.
type ipBus struct {
	mem  *PhysMem
	root uint64
}

const (
	descValid = 1 << 0
	descTable = 1 << 1
	descAPEL0 = 1 << 6
	descAPRO  = 1 << 7
	descAF    = 1 << 10
	descUXN   = 1 << 54
	descOA    = 0x0000_FFFF_FFFF_F000
)

func (b *ipBus) Walk(va uint64) (unsafe.Pointer, a64.Perm, uint32) {
	table := b.root
	if table == 0 {
		return nil, 0, a64.FSCTranslation
	}
	for level := 0; level < 4; level++ {
		idx := va >> (39 - 9*uint(level)) & 0x1FF
		d := binary.LittleEndian.Uint64(b.mem.Bytes(table+idx*8, 8))
		if d&descValid == 0 || d&descTable == 0 {
			// Not valid, or a block (which bacon never makes).
			return nil, 0, 0x04 | uint32(level)
		}
		if level < 3 {
			table = d & descOA
			continue
		}
		if d&descAF == 0 {
			return nil, 0, a64.FSCAccessFlag
		}
		if d&descAPEL0 == 0 {
			return nil, 0, a64.FSCPermission
		}
		perm := a64.PermRead
		if d&descAPRO == 0 {
			perm |= a64.PermWrite
		}
		if d&descUXN == 0 {
			perm |= a64.PermExec
		}
		page := b.mem.Page(d & descOA)
		return unsafe.Pointer(&page[0]), perm, 0
	}
	panic("unreachable")
}

// interpFeatures are the optional instructions the interpreter executes;
// the kernel's HWCAP must not claim more.
var interpFeatures = a64.Features{LSE: true, CRC32: true, RCPC: true,
	Crypto: true, RDM: true, DotProd: true, FP16: true}

// newInterpMachine makes a machine whose vCPUs are interpreted.
func newInterpMachine(cfg Config) (*Machine, error) {
	if cfg.RAM == 0 {
		cfg.RAM = 1 << 30
	}
	if cfg.VCPU == 0 {
		cfg.VCPU = 32
	}
	hostPage := uint64(os.Getpagesize())
	cfg.RAM = (cfg.RAM + hostPage - 1) &^ (hostPage - 1)
	mem, err := NewPhysMem(RAMBase, cfg.RAM)
	if err != nil {
		return nil, err
	}
	interpLayout(mem)
	const top = 1 << 40
	noMap := func(uintptr, uint64, uint64, uint32) error { return nil }
	if cfg.Shared != nil {
		mem.attachShared(cfg.Shared, top, noMap)
	}
	mem.setWindowHooks(noMap, func(uint64, uint64) error { return nil }, top)
	m := &Machine{Mem: mem, tcr: arm64.TCR(arm64.IPSForBits(40))}
	m.ip = &ipMachine{slots: make([]atomic.Pointer[ipVP], cfg.VCPU)}
	m.vpPool.init(cfg.VCPU)
	if err := m.buildKernel(cfg.VCPU); err != nil {
		mem.Close()
		return nil, err
	}
	return m, nil
}

// Interpreted reports whether guest code is interpreted, or at least the
// part of it that a stub process cannot run.
func (m *Machine) Interpreted() bool { return m.ip != nil }

func (m *Machine) ipBind(v *VCPU, idx uint32) {
	p := &ipVP{}
	m.initCPU(&p.cpu, &p.bus)
	v.ip = p
	m.ip.slots[idx].Store(p)
}

func (m *Machine) initCPU(c *a64.CPU, b *ipBus) {
	b.mem = m.Mem
	c.Bus = b
	c.Feat = interpFeatures
	c.Counter = HostCounter
	c.Freq = arm64.CounterFreq()
	c.MIDR = 0x410FD4F0
}

// StepFault is an access that an instruction cannot make yet.
type StepFault struct {
	Addr        uint64
	Write, Exec bool
}

// Step executes the instruction at r.PC in the address space with the given
// root (mm.AddressSpace.TTBR0), whatever the backend: for debuggers. If it
// cannot, r stays as it is, and f says which page was missing. Without f the
// instruction is one that the processor must take: a system call, a
// breakpoint, or an error.
func (m *Machine) Step(root uint64, r *Regs) (f *StepFault, done bool) {
	var c a64.CPU
	b := ipBus{root: root & descOA}
	m.initCPU(&c, &b)
	copy(c.X[:], r.X[:])
	c.SP, c.PC, c.NZCV, c.TPIDR = r.SP, r.PC, r.PSTATE&0xF000_0000, r.TPIDR
	c.V, c.FPCR, c.FPSR = r.V, r.FPCR, r.FPSR
	if x := c.Step(); x != nil {
		switch x.Kind {
		case a64.ExcDataAbort:
			return &StepFault{Addr: x.Addr, Write: x.Write && !x.CM}, false
		case a64.ExcInstAbort:
			return &StepFault{Addr: x.Addr, Exec: true}, false
		}
		return nil, false
	}
	copy(r.X[:], c.X[:31])
	r.SP, r.PC, r.TPIDR = c.SP, c.PC, c.TPIDR
	r.PSTATE = r.PSTATE&^0xF000_0000 | c.NZCV
	r.V, r.FPCR, r.FPSR = c.V, c.FPCR, c.FPSR
	return nil, true
}

func (m *Machine) ipUnbind(v *VCPU) {
	m.ip.slots[v.Index].Store(nil)
	v.ip = nil
}

func (m *Machine) ipCancel(i uint32) {
	if p := m.ip.slots[i].Load(); p != nil {
		p.cpu.Cancel()
	}
}

func (p *ipVP) reg(r reg) uint64 {
	c := &p.cpu
	if p.xStale && (r < rSP0 || r == rSP0 || r == rSPSR1 || r == rPSTATE && !p.el1) {
		p.syncX()
	}
	switch {
	case r < rSP0:
		return c.X[r-rX0]
	}
	switch r {
	case rSP0:
		return c.SP
	case rSP1:
		return p.sp1
	case rPC:
		if p.el1 {
			return p.pc1
		}
		return c.PC
	case rPSTATE:
		if p.el1 {
			return 0x3C5
		}
		return c.NZCV
	case rELR1:
		return p.elr
	case rSPSR1:
		return p.spsr
	case rESR1:
		return p.esr
	case rFAR1:
		return p.far
	case rTPIDR0:
		return c.TPIDR
	case rTPIDR1:
		return p.tpidr1
	case rFPCR:
		p.syncV()
		return c.FPCR
	case rFPSR:
		p.syncV()
		return c.FPSR
	case rTTBR0:
		return p.ttbr0
	}
	return p.other[r]
}

func (p *ipVP) setReg(r reg, v uint64) {
	c := &p.cpu
	if p.xStale && (r < rSP0 || r == rSP0 || r == rSPSR1 || r == rELR1 || r == rPC || r == rPSTATE) {
		p.syncX()
	}
	if r < rSP0 {
		c.X[r-rX0] = v
		return
	}
	switch r {
	case rSP0:
		c.SP = v
	case rSP1:
		p.sp1 = v
	case rPC:
		p.pendPC = v
	case rPSTATE:
		p.pendPState = v
	case rELR1:
		p.elr = v
	case rSPSR1:
		p.spsr = v
	case rESR1:
		p.esr = v
	case rFAR1:
		p.far = v
	case rTPIDR0:
		c.TPIDR = v
	case rTPIDR1:
		p.tpidr1 = v
	case rFPCR:
		p.syncV()
		c.FPCR = v
		p.vDirty = true
	case rFPSR:
		p.syncV()
		c.FPSR = v
		p.vDirty = true
	case rTTBR0:
		p.ttbr0 = v &^ 1
		p.bus.root = p.ttbr0 & descOA
		p.flush()
	default:
		p.other[r] = v
	}
}

func (p *ipVP) getRegs(names []reg, vals []uint64) {
	for i, r := range names {
		vals[i] = p.reg(r)
	}
}

// setRegs writes registers. PC and PSTATE take effect together: a PSTATE
// at EL1 puts the vCPU "in the stub" at PC, one at EL0 resumes there.
func (p *ipVP) setRegs(names []reg, vals []uint64) {
	p.pendPC, p.pendPState = p.reg(rPC), p.reg(rPSTATE)
	setPC := false
	for i, r := range names {
		p.setReg(r, vals[i])
		if r == rPC || r == rPSTATE {
			setPC = true
		}
	}
	if setPC {
		p.enter(p.pendPC, p.pendPState)
	}
}

func (p *ipVP) enter(pc, pstate uint64) {
	if pstate&0xF != 0 {
		p.el1, p.pc1 = true, pc
		return
	}
	if p.xStale && (pc != p.cpu.PC || pstate&0xF000_0000 != p.cpu.NZCV) {
		// Not where it stopped (but what changes it gets them first).
		p.syncX()
	}
	p.el1 = false
	p.cpu.PC = pc
	p.cpu.NZCV = pstate & 0xF000_0000
}

// eret returns from the stub to EL0 at ELR with SPSR.
func (p *ipVP) eret() {
	p.cpu.ClearExclusive()
	p.enter(p.elr, p.spsr)
}

// pastHvc continues after the stub's hvc: the requests of the scratch page,
// then back to EL0.
func (p *ipVP) pastHvc(scratch []byte) {
	le := binary.LittleEndian
	flags := le.Uint64(scratch[arm64.ScratchFlags:])
	if flags&arm64.ResumeRoot != 0 {
		p.setReg(rTTBR0, le.Uint64(scratch[arm64.ScratchRoot:]))
	}
	if flags&arm64.ResumeFlush != 0 {
		p.flush()
	}
	if flags&arm64.ResumeRet != 0 {
		p.syncX()
		p.cpu.X[0] = le.Uint64(scratch[arm64.ScratchRet:])
	}
	p.eret()
}

// run interprets until the next exception of the guest, and reports it as
// the stub would.
func (p *ipVP) run(v *VCPU, e *vpExit) error {
	if p.el1 {
		if p.pc1 != FlushVA {
			return fmt.Errorf("vcpu %d: interpreter asked to run EL1 code at %#x", v.Index, p.pc1)
		}
		p.flush()
		p.eret()
	}
	c := &p.cpu
	var x *a64.Exception
	if p.native != nil {
		var err error
		if x, err = p.native.run(v, p); err != nil {
			return err
		}
	} else {
		x = c.Run()
	}
	if x.Kind == a64.ExcCanceled {
		e.kind = exitCanceled
		return nil
	}
	const il = 1 << 25
	elr := c.PC
	var esr, far uint64
	switch x.Kind {
	case a64.ExcSVC:
		esr = arm64.ECSVC64<<26 | il | uint64(x.Imm)
		elr += 4
	case a64.ExcBRK:
		esr = arm64.ECBRK64<<26 | il | uint64(x.Imm)
	case a64.ExcUndefined:
		esr = arm64.ECUnknown<<26 | il
	case a64.ExcSysReg:
		w := x.Insn
		// ISS: Op0, Op2, Op1, CRn, Rt, CRm, direction (1 = read).
		iss := uint64(w>>19&3)<<20 | uint64(w>>5&7)<<17 | uint64(w>>16&7)<<14 |
			uint64(w>>12&15)<<10 | uint64(w&31)<<5 | uint64(w>>8&15)<<1 | uint64(w>>21&1)
		esr = arm64.ECSysReg<<26 | il | iss
	case a64.ExcDataAbort:
		iss := uint64(x.FSC)
		if x.Write {
			iss |= 1 << 6
		}
		if x.CM {
			iss |= 1 << 8
		}
		esr = arm64.ECDAbortLower<<26 | il | iss
		far = x.Addr
	case a64.ExcInstAbort:
		esr = arm64.ECIAbortLower<<26 | il | uint64(x.FSC)
		far = x.Addr
	case a64.ExcPCAlign:
		esr = arm64.ECPCAlign<<26 | il
		far = x.Addr
	case a64.ExcSPAlign:
		esr = arm64.ECSPAlign<<26 | il
	}
	p.esr, p.elr, p.spsr, p.far = esr, elr, c.NZCV, far
	p.scratch = v.scratch
	le := binary.LittleEndian
	le.PutUint64(v.scratch[arm64.ScratchESR:], esr)
	le.PutUint64(v.scratch[arm64.ScratchELR:], elr)
	le.PutUint64(v.scratch[arm64.ScratchSPSR:], c.NZCV)
	le.PutUint64(v.scratch[arm64.ScratchFAR:], far)
	p.el1, p.pc1 = true, perVCPUVA(v.Index)+arm64.VCPUPostOff
	e.kind, e.imm = exitHvc, arm64.VecLowerA64Sync
	copy(e.x[:], c.X[:9])
	return nil
}
