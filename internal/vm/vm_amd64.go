package vm

// This file is the hypervisor-independent part of an x86-64 machine. Guest
// programs run in 64-bit mode at CPL 3, with EFER.SCE clear so that SYSCALL
// raises #UD. How exceptions reach the host differs, so each hypervisor
// provides the rest in hv_<GOOS>_amd64.go (WHP: windows, KVM: linux):
//
//	type machState struct // embedded in Machine
//	type vpState struct   // embedded in VCPU
//	func NewMachine(Config) (*Machine, error)
//	func (*Machine) Close()
//	func (*Machine) HasAVX() bool // the guest can use AVX
//	func (*Machine) bindVP(v *VCPU, idx uint32) error // v's thread takes VP idx (pool)
//	func (*Machine) unbindVP(v *VCPU)                 // before the VP goes back to the pool
//	func (*Machine) cancelVP(idx uint32) error        // from any thread
//	func (*VCPU) initMode() error                     // CPL-3 long mode on a newly bound VP
//	func (*VCPU) SetRoot(cr3 uint64) error
//	func (*VCPU) GetRegs(*Regs) error
//	func (*VCPU) SetRegs(*Regs) error
//	func (*VCPU) UserSP() (uint64, error)
//	func (*VCPU) FSBase, GSBase() (uint64, error); SetFSBase, SetGSBase(uint64) error
//	func (*VCPU) Run(flush bool, t *Trap) error
//	func (*VCPU) ReturnSyscall(t *Trap, ret uint64) error
//	func (*VCPU) Resume(t *Trap) error
//	func (*VCPU) RestartSyscall(t *Trap) error
//	func (*VCPU) SetSyscallRet(ret uint64) error
//	func (*VCPU) DebugState() string

import (
	"fmt"
	"io"
	"time"
)

const (
	rflagsDefault = 0x202
	fcwDefault    = 0x037F
	mxcsrDefault  = 0x1F80
	mxcsrMask     = 0xFFFF
)

// Machine is one VM: RAM and a pool of vCPUs.
type Machine struct {
	machState
	Mem *PhysMem

	vpPool
}

// VCPU is one virtual processor bound to a guest thread.
type VCPU struct {
	vpState
	bound time.Time // when it took its VP (ShouldYield)
	m     *Machine
	Index uint32
	root  uint64
	// FlushGen is the address space TLB generation this vCPU has seen.
	FlushGen uint64
	// TLB describes the changes behind FlushGen, if set; with SetRoot.
	TLB    TLBLog
	parked bool // holds no VP; the context is in saved
	saved  Regs
	// Fetch reads guest user memory; used to decode the faulting
	// instruction when the hypervisor does not report its bytes.
	Fetch func(va uint64, b []byte) error
}

// HasAVX reports whether the guest can use AVX (see Machine.HasAVX).
func (v *VCPU) HasAVX() bool { return v.m.HasAVX() }

// Regs is the user thread context.
type Regs struct {
	GPR    [16]uint64 // rax rcx rdx rbx rsp rbp rsi rdi r8..r15
	RIP    uint64
	RFLAGS uint64
	FSBase uint64
	GSBase uint64
	XMM    [16][2]uint64
	YMMH   [16][2]uint64 // upper halves of YMM0-15; 0 without AVX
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
	r.XmmCS[1] = mxcsrDefault | mxcsrMask<<32
	return r
}

func (r *Regs) Pc() uint64      { return r.RIP }
func (r *Regs) SetPc(v uint64)  { r.RIP = v }
func (r *Regs) Sp() uint64      { return r.GPR[RSP] }
func (r *Regs) SetSp(v uint64)  { r.GPR[RSP] = v }
func (r *Regs) SetRet(v uint64) { r.GPR[RAX] = v }
func (r *Regs) SetTLS(v uint64) { r.FSBase = v }
func (r *Regs) TLS() uint64     { return r.FSBase }

// x86 exception vectors.
const (
	excDivideError     = 0
	excDebug           = 1
	excBreakpoint      = 3
	excOverflow        = 4
	excBoundRange      = 5
	excInvalidOpcode   = 6
	excDeviceNotAvail  = 7
	excDoubleFault     = 8
	excInvalidTSS      = 10
	excSegmentNotPres  = 11
	excStackFault      = 12
	excGeneralProtect  = 13
	excPageFault       = 14
	excFloatingPoint   = 16
	excAlignmentCheck  = 17
	excMachineCheck    = 18
	excSimdFloatingPnt = 19
)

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

// exception describes a trap for decode.
type exception struct {
	insn []byte // bytes at RIP if the hypervisor reports them
	cr2  uint64 // fault address of a page fault
	// sysArgs returns RAX and the six system call argument registers.
	sysArgs func() ([7]uint64, error)
}

func (a *archTrap) info() string {
	return fmt.Sprintf("vector=%d err=%#x rip=%#x", a.vector, a.errcode, a.rip)
}

// decode classifies the exception in t.arch. index names the vCPU in errors.
func (v *VCPU) decode(t *Trap, e exception) error {
	a := &t.arch
	switch a.vector {
	case excInvalidOpcode:
		b := e.insn
		if len(b) < 2 && v.Fetch != nil {
			var code [2]byte
			if v.Fetch(a.rip, code[:]) == nil {
				b = code[:]
			}
		}
		if len(b) >= 2 && b[0] == 0x0F && b[1] == 0x05 { // SYSCALL
			vals, err := e.sysArgs()
			if err != nil {
				return err
			}
			t.Kind = TrapSyscall
			t.Nr = vals[0]
			copy(t.Args[:], vals[1:])
			return nil
		}
		t.Kind = TrapIllegal
		t.Addr = a.rip
	case excPageFault:
		t.Addr = e.cr2
		t.Write = a.errcode&2 != 0
		t.Exec = a.errcode&0x10 != 0
		if a.errcode&8 != 0 {
			// A reserved bit is set in a paging entry: not the program's fault.
			return fmt.Errorf("vcpu %d: page table entry with reserved bits: %s addr=%#x (physical address too large for this CPU?)", v.Index, t.Info(), t.Addr)
		}
		t.Kind = TrapPageFault
	case excGeneralProtect, excStackFault, excSegmentNotPres, excBoundRange, excOverflow, excInvalidTSS:
		// No fault address is known (e.g. a non-canonical pointer).
		t.Kind = TrapSegv
		t.Code = siKernel
	case excDivideError, excFloatingPoint, excSimdFloatingPnt:
		t.Kind = TrapFPE
		t.Addr = a.rip
		if a.vector == excDivideError {
			t.Code = fpeIntDiv
		}
	case excBreakpoint:
		// INT3 is a trap: the handler sees RIP after the instruction.
		t.Kind = TrapBreakpoint
		t.Code = siKernel
		a.resumeRIP = a.rip + 1
	case excDebug:
		t.Kind = TrapBreakpoint
		t.Code = trapTrace
		t.Addr = a.rip
	case excAlignmentCheck:
		t.Kind = TrapAlignment
		t.Addr = e.cr2
	case excDeviceNotAvail:
		t.Kind = TrapIllegal
		t.Addr = a.rip
	case excDoubleFault, excMachineCheck:
		return fmt.Errorf("vcpu %d: fatal exception %d at rip=%#x", v.Index, a.vector, a.rip)
	default:
		t.Kind = TrapUnknown
		t.Addr = a.rip
	}
	return nil
}

// ClearTF makes the trap look as if the processor had not run step by step.
func (t *Trap) ClearTF() { t.arch.rflags &^= 1 << 8 }

// FinishSyscall moves a context read during system call t past the SYSCALL
// instruction, as ReturnSyscall does for the live vCPU. SYSCALL is trapped as
// #UD (a fault), so until then RIP still points at the instruction.
func (r *Regs) FinishSyscall(t *Trap) {
	r.RIP = t.arch.rip + 2
	r.GPR[RCX] = r.RIP
	r.GPR[R11] = t.arch.rflags
}

// RewindSyscall turns a context read while system call t was in progress
// (before ReturnSyscall) into one that executes the call again.
func (r *Regs) RewindSyscall(t *Trap) {
	r.RIP = t.arch.rip
	r.GPR[RAX] = t.Nr
}

// Load fills a new machine's RAM from a checkpoint (see PhysMem.Load).
func (m *Machine) Load(r io.Reader, img *MemImage) (map[uint64]uint64, error) {
	moved, err := m.Mem.Load(r, img)
	if err == nil {
		err = m.afterLoad()
	}
	return moved, err
}

// Interpreted reports whether guest code is interpreted: there is no
// interpreter for x86-64.
func (m *Machine) Interpreted() bool { return false }
