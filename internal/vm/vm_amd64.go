//go:build windows && amd64

package vm

// x86-64 guests run in 64-bit mode at CPL 3 only. There is no guest kernel
// at all: no GDT/IDT, no ring-0 code. EFER.SCE is clear, so the SYSCALL
// instruction raises #UD; every exception vector is configured to exit to
// the host (WHvPartitionPropertyCodeExceptionExitBitmap), where the trap is
// decoded. TLB invalidation is done by rewriting CR3 through the API.

import (
	"errors"
	"fmt"
	"io"

	"github.com/shibukawa/tct/internal/amd64"
	"github.com/shibukawa/tct/internal/whp"
)

// Segment selectors and attributes (Linux layout).
const (
	userCS = 0x33
	userDS = 0x2B
	// Attributes: Type | S<<4 | DPL<<5 | P<<7 | L<<13 | D/B<<14 | G<<15.
	attrUserCode = 0xB | 1<<4 | 3<<5 | 1<<7 | 1<<13 | 1<<15 // 64-bit code, DPL3
	attrUserData = 0x3 | 1<<4 | 3<<5 | 1<<7 | 1<<14 | 1<<15 // data, DPL3
	attrTSS      = 0xB | 1<<7                               // busy 64-bit TSS
	attrLDT      = 0x2 | 1<<7

	rflagsDefault = 0x202
	fcwDefault    = 0x037F
	mxcsrDefault  = 0x1F80
)

// Machine is one partition: RAM and a pool of vCPUs.
type Machine struct {
	Part *whp.Partition
	Mem  *PhysMem

	vpPool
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
	if RAMBase+cfg.RAM > 1<<uint(whp.IPABits()) {
		return nil, fmt.Errorf("RAM %d too large", cfg.RAM)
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
		err := part.MapGpa(host+uintptr(off), RAMBase+off, size, whp.MapRead|whp.MapWrite|whp.MapExecute)
		if err == nil {
			// Else the first access to each page costs some microseconds.
			part.PopulateGpa(RAMBase+off, size)
		}
		return err
	}, func(off, size uint64) error { return part.UnmapGpa(RAMBase+off, size) })
	top := uint64(1) << uint(whp.IPABits())
	if cfg.Shared != nil {
		top = mem.attachShared(cfg.Shared, top, part.MapGpa)
	}
	mem.setWindowHooks(part.MapGpa, part.UnmapGpa, top)
	m := &Machine{Part: part, Mem: mem}
	m.vpPool.init(cfg.VCPU)
	return m, nil
}

func (m *Machine) Close() {
	m.Mem.StopRelease()
	m.Part.Close()
	m.Mem.Close()
}

// VCPU is one virtual processor bound to a guest thread.
type VCPU struct {
	m     *Machine
	Index uint32
	root  uint64
	ctx   whp.ExitContext
	// FlushGen is the address space TLB generation this vCPU has seen.
	FlushGen uint64
	parked   bool // holds no VP; the context is in saved
	saved    Regs
	// Fetch reads guest user memory; used to decode the faulting
	// instruction when the hypervisor does not report its bytes.
	Fetch func(va uint64, b []byte) error
}

// initMode loads control registers and segments for CPL-3 long mode.
func (v *VCPU) initMode() error {
	p := v.m.Part
	if err := p.SetRegs(v.Index,
		[]whp.Reg{whp.Cr0, whp.Cr4, whp.Efer, whp.Pat, whp.Rflags},
		[]uint64{amd64.CR0, amd64.CR4, amd64.EFER, 0x0007040600070406, rflagsDefault}); err != nil {
		return err
	}
	code := whp.Segment(0, 0xFFFFFFFF, userCS, attrUserCode)
	data := whp.Segment(0, 0xFFFFFFFF, userDS, attrUserData)
	return p.SetRegs128(v.Index,
		[]whp.Reg{whp.Cs, whp.Ss, whp.Ds, whp.Es, whp.Fs, whp.Gs, whp.Tr, whp.Ldtr, whp.Gdtr, whp.Idtr},
		[][2]uint64{code, data, data, data, data, data,
			whp.Segment(0, 0x67, 0x40, attrTSS),
			whp.Segment(0, 0, 0, attrLDT),
			whp.Table(0, 0), whp.Table(0, 0)})
}

// SetRoot switches the address space (CR3).
func (v *VCPU) SetRoot(cr3 uint64) error {
	if v.root == cr3 {
		return nil
	}
	v.root = cr3
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Cr3}, []uint64{cr3})
}

// Regs is the user thread context.
type Regs struct {
	GPR    [16]uint64 // rax rcx rdx rbx rsp rbp rsi rdi r8..r15
	RIP    uint64
	RFLAGS uint64
	FSBase uint64
	GSBase uint64
	XMM    [16][2]uint64
	ST     [8][2]uint64
	FpCS   [2]uint64 // WHV_X64_FP_CONTROL_STATUS_REGISTER
	XmmCS  [2]uint64 // WHV_X64_XMM_CONTROL_STATUS_REGISTER (MXCSR in [1] low 32 bits)
}

// GPR indexes.
const (
	RAX = iota
	RCX
	RDX
	RBX
	RSP
	RBP
	RSI
	RDI
	R8
	R9
	R10
	R11
	R12
	R13
	R14
	R15
)

// NewUserRegs returns a fresh context starting at pc with stack sp.
func NewUserRegs(pc, sp uint64) Regs {
	r := Regs{RIP: pc, RFLAGS: rflagsDefault}
	r.GPR[RSP] = sp
	r.FpCS[0] = fcwDefault
	r.XmmCS[1] = mxcsrDefault | 0xFFFF<<32
	return r
}

func (r *Regs) Pc() uint64      { return r.RIP }
func (r *Regs) SetPc(v uint64)  { r.RIP = v }
func (r *Regs) Sp() uint64      { return r.GPR[RSP] }
func (r *Regs) SetSp(v uint64)  { r.GPR[RSP] = v }
func (r *Regs) SetRet(v uint64) { r.GPR[RAX] = v }
func (r *Regs) SetTLS(v uint64) { r.FSBase = v }
func (r *Regs) TLS() uint64     { return r.FSBase }

var gpNames = func() []whp.Reg {
	n := make([]whp.Reg, 0, 18)
	for i := 0; i < 16; i++ {
		n = append(n, whp.GPR(i))
	}
	return append(n, whp.Rip, whp.Rflags)
}()

var wideNames = func() []whp.Reg {
	n := []whp.Reg{whp.Fs, whp.Gs, whp.FpControlStatus, whp.XmmControlStatus}
	for i := 0; i < 16; i++ {
		n = append(n, whp.XmmN(i))
	}
	for i := 0; i < 8; i++ {
		n = append(n, whp.StN(i))
	}
	return n
}()

// GetRegs reads the full user context.
func (v *VCPU) GetRegs(r *Regs) error {
	vals := make([]uint64, len(gpNames))
	if err := v.m.Part.GetRegs(v.Index, gpNames, vals); err != nil {
		return err
	}
	copy(r.GPR[:], vals[:16])
	r.RIP, r.RFLAGS = vals[16], vals[17]
	wide := make([][2]uint64, len(wideNames))
	if err := v.m.Part.GetRegs128(v.Index, wideNames, wide); err != nil {
		return err
	}
	r.FSBase, r.GSBase = wide[0][0], wide[1][0]
	r.FpCS, r.XmmCS = wide[2], wide[3]
	copy(r.XMM[:], wide[4:20])
	copy(r.ST[:], wide[20:28])
	return nil
}

// SetRegs loads a full user context; the next Run continues at r.RIP.
func (v *VCPU) SetRegs(r *Regs) error {
	vals := make([]uint64, 0, len(gpNames))
	vals = append(vals, r.GPR[:]...)
	vals = append(vals, r.RIP, r.RFLAGS|0x2)
	if err := v.m.Part.SetRegs(v.Index, gpNames, vals); err != nil {
		return err
	}
	wide := make([][2]uint64, 0, len(wideNames))
	wide = append(wide,
		whp.Segment(r.FSBase, 0xFFFFFFFF, userDS, attrUserData),
		whp.Segment(r.GSBase, 0xFFFFFFFF, userDS, attrUserData),
		r.FpCS, r.XmmCS)
	wide = append(wide, r.XMM[:]...)
	wide = append(wide, r.ST[:]...)
	return v.m.Part.SetRegs128(v.Index, wideNames, wide)
}

// UserSP returns the stack pointer.
func (v *VCPU) UserSP() (uint64, error) {
	var sp [1]uint64
	err := v.m.Part.GetRegs(v.Index, []whp.Reg{whp.Rsp}, sp[:])
	return sp[0], err
}

// FSBase / SetFSBase / GSBase / SetGSBase implement arch_prctl.
func (v *VCPU) FSBase() (uint64, error) { return v.segBase(whp.Fs) }
func (v *VCPU) GSBase() (uint64, error) { return v.segBase(whp.Gs) }
func (v *VCPU) SetFSBase(b uint64) error {
	return v.m.Part.SetRegs128(v.Index, []whp.Reg{whp.Fs}, [][2]uint64{whp.Segment(b, 0xFFFFFFFF, userDS, attrUserData)})
}
func (v *VCPU) SetGSBase(b uint64) error {
	return v.m.Part.SetRegs128(v.Index, []whp.Reg{whp.Gs}, [][2]uint64{whp.Segment(b, 0xFFFFFFFF, userDS, attrUserData)})
}

func (v *VCPU) segBase(r whp.Reg) (uint64, error) {
	var s [1][2]uint64
	err := v.m.Part.GetRegs128(v.Index, []whp.Reg{r}, s[:])
	return s[0][0], err
}

// archTrap holds the raw exception state.
type archTrap struct {
	rip, rflags uint64
	vector      uint8
	errcode     uint32
	resumeRIP   uint64 // where Resume continues
}

// Exception returns the x86 vector and error code of a trap.
func (t *Trap) Exception() (vector uint8, errcode uint32) {
	return t.arch.vector, t.arch.errcode
}

// Values of Trap.Code (Linux si_code).
const (
	siKernel  = 0x80
	fpeIntDiv = 1
	trapTrace = 2
)

var sysArgNames = []whp.Reg{whp.Rax, whp.Rdi, whp.Rsi, whp.Rdx, whp.GPR(10), whp.GPR(8), whp.GPR(9)}

// Run enters the guest. flush requests a TLB invalidation first (done by
// reloading CR3). It returns the next trap.
func (v *VCPU) Run(flush bool, t *Trap) error {
	if flush && v.root != 0 {
		if err := v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Cr3}, []uint64{v.root}); err != nil {
			return err
		}
	}
	for {
		if err := v.m.Part.Run(v.Index, &v.ctx); err != nil {
			return err
		}
		c := &v.ctx
		switch c.Reason() {
		case whp.ExitException:
			a := archTrap{rip: c.Rip(), rflags: c.Rflags(), vector: c.ExcType(), errcode: c.ExcErrorCode()}
			a.resumeRIP = a.rip
			*t = Trap{arch: a, PC: a.rip}
			if err := v.decode(t); err != nil {
				return err
			}
			return nil
		case whp.ExitCanceled:
			return ErrCanceled
		case whp.ExitMemoryAccess:
			return fmt.Errorf("vcpu %d: access to unmapped GPA %#x (gva %#x) at rip=%#x", v.Index, c.MemGpa(), c.MemGva(), c.Rip())
		case whp.ExitUnrecoverableException:
			return fmt.Errorf("vcpu %d: unrecoverable exception (triple fault) at rip=%#x", v.Index, c.Rip())
		case whp.ExitInvalidVpRegisterValue:
			return fmt.Errorf("vcpu %d: invalid VP register value (rip=%#x)", v.Index, c.Rip())
		default:
			return fmt.Errorf("vcpu %d: unexpected exit %#x at rip=%#x", v.Index, c.Reason(), c.Rip())
		}
	}
}

func (v *VCPU) decode(t *Trap) error {
	a := &t.arch
	c := &v.ctx
	t.Info = fmt.Sprintf("vector=%d err=%#x rip=%#x", a.vector, a.errcode, a.rip)
	switch a.vector {
	case whp.ExcInvalidOpcode:
		b := c.ExcInstructionBytes()
		if len(b) < 2 && v.Fetch != nil {
			var code [2]byte
			if v.Fetch(a.rip, code[:]) == nil {
				b = code[:]
			}
		}
		if len(b) >= 2 && b[0] == 0x0F && b[1] == 0x05 { // SYSCALL
			vals := make([]uint64, len(sysArgNames))
			if err := v.m.Part.GetRegs(v.Index, sysArgNames, vals); err != nil {
				return err
			}
			t.Kind = TrapSyscall
			t.Nr = vals[0]
			copy(t.Args[:], vals[1:])
			return nil
		}
		t.Kind = TrapIllegal
		t.Addr = a.rip
	case whp.ExcPageFault:
		t.Addr = c.ExcParameter() // CR2
		t.Write = a.errcode&2 != 0
		t.Exec = a.errcode&0x10 != 0
		if a.errcode&8 != 0 { // reserved bit set in a paging entry
			t.Kind = TrapSegv
		} else {
			t.Kind = TrapPageFault
		}
	case whp.ExcGeneralProtect, whp.ExcStackFault, whp.ExcSegmentNotPres, whp.ExcBoundRange, whp.ExcOverflow, whp.ExcInvalidTSS:
		// No fault address is known (e.g. a non-canonical pointer).
		t.Kind = TrapSegv
		t.Code = siKernel
	case whp.ExcDivideError, whp.ExcFloatingPoint, whp.ExcSimdFloatingPnt:
		t.Kind = TrapFPE
		t.Addr = a.rip
		if a.vector == whp.ExcDivideError {
			t.Code = fpeIntDiv
		}
	case whp.ExcBreakpoint:
		// INT3 is a trap: the handler sees RIP after the instruction.
		t.Kind = TrapBreakpoint
		t.Code = siKernel
		a.resumeRIP = a.rip + 1
	case whp.ExcDebug:
		t.Kind = TrapBreakpoint
		t.Code = trapTrace
		t.Addr = a.rip
	case whp.ExcAlignmentCheck:
		t.Kind = TrapAlignment
		t.Addr = c.ExcParameter()
	case whp.ExcDeviceNotAvail:
		t.Kind = TrapIllegal
		t.Addr = a.rip
	case whp.ExcDoubleFault, whp.ExcMachineCheck:
		return fmt.Errorf("vcpu %d: fatal exception %d at rip=%#x", v.Index, a.vector, a.rip)
	default:
		t.Kind = TrapUnknown
		t.Addr = a.rip
	}
	return nil
}

// ReturnSyscall completes a SYSCALL with result ret, emulating its effects
// on RCX and R11.
func (v *VCPU) ReturnSyscall(t *Trap, ret uint64) error {
	next := t.arch.rip + 2
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Rax, whp.Rcx, whp.R11, whp.Rip},
		[]uint64{ret, next, t.arch.rflags, next})
}

// FinishSyscall moves a context read during system call t past the SYSCALL
// instruction, as ReturnSyscall does for the live vCPU. SYSCALL is trapped as
// #UD (a fault), so until then RIP still points at the instruction.
func (r *Regs) FinishSyscall(t *Trap) {
	r.RIP = t.arch.rip + 2
	r.GPR[RCX] = r.RIP
	r.GPR[R11] = t.arch.rflags
}

// Resume continues after a fixed fault (re-executing the instruction).
func (v *VCPU) Resume(t *Trap) error {
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Rip}, []uint64{t.arch.resumeRIP})
}

// RestartSyscall makes the next Run execute the SYSCALL again.
func (v *VCPU) RestartSyscall(t *Trap) error {
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Rax, whp.Rip}, []uint64{t.Nr, t.arch.rip})
}

// SetSyscallRet overrides the result register.
func (v *VCPU) SetSyscallRet(ret uint64) error {
	return v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Rax}, []uint64{ret})
}

// DebugState describes where the vCPU is (for diagnostics).
func (v *VCPU) DebugState() string {
	vals := make([]uint64, 4)
	v.m.Part.GetRegs(v.Index, []whp.Reg{whp.Rip, whp.Rsp, whp.Rflags, whp.Cr3}, vals)
	return fmt.Sprintf("rip=%#x rsp=%#x rflags=%#x cr3=%#x", vals[0], vals[1], vals[2], vals[3])
}

// RewindSyscall turns a context read while system call t was in progress
// (before ReturnSyscall) into one that executes the call again.
func (r *Regs) RewindSyscall(t *Trap) {
	r.RIP = t.arch.rip
	r.GPR[RAX] = t.Nr
}

// Load fills a new machine's RAM from a checkpoint (see PhysMem.Load).
func (m *Machine) Load(r io.Reader, img *MemImage) (map[uint64]uint64, error) {
	return m.Mem.Load(r, img)
}
