//go:build linux

package kvm

import (
	"fmt"
	"unsafe"
)

// arm64 has no registers in the run structure: each one is read and written
// with KVM_GET_ONE_REG and KVM_SET_ONE_REG.

// arm64 ioctl numbers.
const (
	getOneReg       = 0x4010AEAB // KVM_GET_ONE_REG
	setOneReg       = 0x4010AEAC // KVM_SET_ONE_REG
	armVCPUInit     = 0x4020AEAE // KVM_ARM_VCPU_INIT
	armPreferTarget = 0x8020AEAF // KVM_ARM_PREFERRED_TARGET
)

// Capabilities of arm64.
const (
	CapOneReg       = 70
	CapARMVMIPASize = 165 // the largest IPA size of a VM (KVM_VM_TYPE_ARM_IPA_SIZE)
)

// Reg names a register for KVM_GET_ONE_REG and KVM_SET_ONE_REG.
type Reg uint64

const (
	regARM64  = 0x6000_0000_0000_0000
	regU32    = 0x0020_0000_0000_0000
	regU64    = 0x0030_0000_0000_0000
	regU128   = 0x0040_0000_0000_0000
	regCore   = 0x0010 << 16
	regSysReg = 0x0013 << 16
)

// core is a register of struct kvm_regs at byte offset off.
func core(size uint64, off uintptr) Reg { return Reg(regARM64 | size | regCore | uint64(off/4)) }

// SysReg is the system register of the MRS encoding op0, op1, CRn, CRm, op2.
func SysReg(op0, op1, crn, crm, op2 uint64) Reg {
	return Reg(regARM64 | regU64 | regSysReg | op0<<14 | op1<<11 | crn<<7 | crm<<3 | op2)
}

// Offsets in struct kvm_regs: user_pt_regs (X0 to X30, SP_EL0, PC,
// PSTATE), SP_EL1, ELR_EL1, the five SPSRs and, 16-byte aligned,
// user_fpsimd_state (V0 to V31, FPSR, FPCR).
const (
	offSP     = 31 * 8
	offPC     = 32 * 8
	offPSTATE = 33 * 8
	offSPEL1  = 34 * 8
	offELREL1 = 35 * 8
	offSPSR   = 36 * 8 // SPSR_EL1 is the first
	offVRegs  = 336
	offFPSR   = offVRegs + 32*16
	offFPCR   = offFPSR + 4
)

// Registers.
var (
	SP      = core(regU64, offSP) // SP_EL0
	PC      = core(regU64, offPC)
	PSTATE  = core(regU64, offPSTATE)
	SpEl1   = core(regU64, offSPEL1)
	ElrEl1  = core(regU64, offELREL1)
	SpsrEl1 = core(regU64, offSPSR)
	FPSR    = core(regU32, offFPSR)
	FPCR    = core(regU32, offFPCR)

	SctlrEl1   = SysReg(3, 0, 1, 0, 0)
	CpacrEl1   = SysReg(3, 0, 1, 0, 2)
	Ttbr0El1   = SysReg(3, 0, 2, 0, 0)
	Ttbr1El1   = SysReg(3, 0, 2, 0, 1)
	TcrEl1     = SysReg(3, 0, 2, 0, 2)
	EsrEl1     = SysReg(3, 0, 5, 2, 0)
	FarEl1     = SysReg(3, 0, 6, 0, 0)
	MairEl1    = SysReg(3, 0, 10, 2, 0)
	VbarEl1    = SysReg(3, 0, 12, 0, 0)
	TpidrEl1   = SysReg(3, 0, 13, 0, 4)
	TpidrEl0   = SysReg(3, 3, 13, 0, 2)
	CntkctlEl1 = SysReg(3, 0, 14, 1, 0)
	// CntvctEl0 is the guest's virtual counter (KVM_REG_ARM_TIMER_CNT,
	// whose encoding KVM swapped with that of CNTV_CVAL_EL0 long ago).
	CntvctEl0 = SysReg(3, 3, 14, 3, 2)
)

// X is general purpose register n (X0 to X30).
func X(n int) Reg { return core(regU64, uintptr(n)*8) }

// V is vector register n (128 bits).
func V(n int) Reg { return core(regU128, offVRegs+uintptr(n)*16) }

// IPABits returns the largest guest physical address size of a VM.
func IPABits() int {
	if n := Check(CapARMVMIPASize); n > 0 {
		return n
	}
	return 40 // all that KVM had before the capability
}

// NewVM creates a VM with guest physical addresses of ipaBits.
func NewVM(ipaBits int) (*VM, error) {
	typ := uintptr(0)
	if Check(CapARMVMIPASize) > 0 {
		typ = uintptr(ipaBits) & 0xFF
	}
	return newVM(typ, []capability{{CapOneReg, "access to single registers"}, {CapImmediateExit, "immediate exit"}, {CapReadonlyMem, "read-only memory"}})
}

// vcpuInit is struct kvm_vcpu_init.
type vcpuInit struct {
	target   uint32
	features [7]uint32
}

// NewVCPU creates vCPU id and initializes it as the host's kind of CPU,
// with no optional features (no PSCI, PMU or SVE): it is reset at EL1 with
// the MMU off.
func (vm *VM) NewVCPU(id uint32) (*VCPU, error) {
	init := new(vcpuInit)
	if err := vm.ioctl(armPreferTarget, unsafe.Pointer(init)); err != nil {
		return nil, fmt.Errorf("kvm: preferred vCPU target: %w", err)
	}
	init.features = [7]uint32{}
	c, err := vm.newVCPU(id)
	if err != nil {
		return nil, err
	}
	if err := c.ioctl(armVCPUInit, unsafe.Pointer(init)); err != nil {
		c.Close()
		return nil, fmt.Errorf("kvm: initialize vCPU %d: %w", id, err)
	}
	return c, nil
}

// vcpuArch holds what KVM_GET_ONE_REG and KVM_SET_ONE_REG take: struct
// kvm_one_reg and the value it points to. They are in the heap, which
// does not move, unlike a stack.
type vcpuArch struct {
	one oneReg
	val [2]uint64
}

type oneReg struct {
	id   uint64
	addr uint64
}

// GetReg reads a register of 64 bits or fewer.
func (c *VCPU) GetReg(r Reg) (uint64, error) {
	c.arch.val = [2]uint64{}
	err := c.oneReg(getOneReg, r)
	return c.arch.val[0], err
}

// SetReg writes a register of 64 bits or fewer.
func (c *VCPU) SetReg(r Reg, val uint64) error {
	c.arch.val = [2]uint64{val}
	return c.oneReg(setOneReg, r)
}

// GetReg128 reads a vector register.
func (c *VCPU) GetReg128(r Reg) ([2]uint64, error) {
	err := c.oneReg(getOneReg, r)
	return c.arch.val, err
}

// SetReg128 writes a vector register.
func (c *VCPU) SetReg128(r Reg, val [2]uint64) error {
	c.arch.val = val
	return c.oneReg(setOneReg, r)
}

func (c *VCPU) oneReg(req uintptr, r Reg) error {
	a := &c.arch
	a.one = oneReg{id: uint64(r), addr: uint64(uintptr(unsafe.Pointer(&a.val)))}
	if err := c.ioctl(req, unsafe.Pointer(&a.one)); err != nil {
		return fmt.Errorf("kvm: register %#x: %w", uint64(r), err)
	}
	return nil
}

// Run enters the guest until an exit, whose reason it returns. A signal
// or RequestExit makes it fail with EINTR. After ExitMMIO, the next Run
// completes the access first (it steps over the instruction), even one that
// fails with EINTR at once.
func (c *VCPU) Run() (uint32, error) {
	if _, err := ioctl(c.fd, run, 0); err != nil {
		return 0, err
	}
	return *c.field32(offExitReason), nil
}

// MMIO returns the details of an ExitMMIO: the guest physical address,
// whether it was a write, and its length.
func (c *VCPU) MMIO() (gpa uint64, write bool, size uint32) {
	p := unsafe.Add(c.run, offExit)
	gpa = *(*uint64)(p)
	size = *(*uint32)(unsafe.Add(p, 16))
	write = *(*uint8)(unsafe.Add(p, 20)) != 0
	return gpa, write, size
}
