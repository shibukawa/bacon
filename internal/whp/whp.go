//go:build windows && arm64

// Package whp binds the Windows Hypervisor Platform API (WinHvPlatform.dll)
// for ARM64 hosts. Definitions follow WinHvPlatformDefs.h (arm64 branch).
package whp

import (
	"encoding/binary"
	"fmt"
	"syscall"
	"unsafe"
)

var (
	dll       = syscall.NewLazyDLL("WinHvPlatform.dll")
	pGetCap   = dll.NewProc("WHvGetCapability")
	pCreate   = dll.NewProc("WHvCreatePartition")
	pSetProp  = dll.NewProc("WHvSetPartitionProperty")
	pSetup    = dll.NewProc("WHvSetupPartition")
	pDelete   = dll.NewProc("WHvDeletePartition")
	pCreateVp = dll.NewProc("WHvCreateVirtualProcessor")
	pDeleteVp = dll.NewProc("WHvDeleteVirtualProcessor")
	pSetRegs  = dll.NewProc("WHvSetVirtualProcessorRegisters")
	pGetRegs  = dll.NewProc("WHvGetVirtualProcessorRegisters")
	pMap      = dll.NewProc("WHvMapGpaRange")
	pUnmap    = dll.NewProc("WHvUnmapGpaRange")
	pRun      = dll.NewProc("WHvRunVirtualProcessor")
	pCancel   = dll.NewProc("WHvCancelRunVirtualProcessor")
)

// Error is a failing HRESULT.
type Error struct {
	Op string
	HR uint32
}

func (e *Error) Error() string { return fmt.Sprintf("%s: HRESULT %#08x", e.Op, e.HR) }

func check(op string, r uintptr) error {
	if uint32(r) != 0 {
		return &Error{op, uint32(r)}
	}
	return nil
}

// Capability codes.
const (
	CapHypervisorPresent    = 0
	CapFeatures             = 1
	CapExtendedVmExits      = 2
	CapPhysicalAddressWidth = 0x100A
)

// Partition property codes (arm64).
const (
	PropExtendedVmExits   = 0x1
	PropArm64IcParameters = 0x1012
	PropProcessorCount    = 0x1FFF
)

const ExtendedExitHypercall = 1 << 5

// Map flags.
const (
	MapRead    = 1
	MapWrite   = 2
	MapExecute = 4
)

// GIC layout (only needed so the partition can be set up).
const (
	GicdBase    = 0x0800_0000
	GicrBase    = 0x080A_0000
	GicrStride  = 0x2_0000
	ppiVTimer   = 27
	ppiPMU      = 23
	gicEmuGICv3 = 1
)

// Register names (WHV_REGISTER_NAME, arm64).
type Reg uint32

const (
	X0          Reg = 0x00020000
	Fp          Reg = 0x0002001D
	Lr          Reg = 0x0002001E
	Sp          Reg = 0x0002001F
	SpEl0       Reg = 0x00020020
	SpEl1       Reg = 0x00020021
	Pc          Reg = 0x00020022
	Pstate      Reg = 0x00020023
	Q0          Reg = 0x00030000
	MpidrEl1    Reg = 0x00040001
	SctlrEl1    Reg = 0x00040002
	CpacrEl1    Reg = 0x00040004
	Ttbr0El1    Reg = 0x00040005
	Ttbr1El1    Reg = 0x00040006
	TcrEl1      Reg = 0x00040007
	EsrEl1      Reg = 0x00040008
	FarEl1      Reg = 0x00040009
	MairEl1     Reg = 0x0004000B
	VbarEl1     Reg = 0x0004000C
	TpidrroEl0  Reg = 0x00040010
	TpidrEl0    Reg = 0x00040011
	Fpcr        Reg = 0x00040012
	Fpsr        Reg = 0x00040013
	SpsrEl1     Reg = 0x00040014
	ElrEl1      Reg = 0x00040015
	CntkctlEl1  Reg = 0x00058008
	CntvctEl0   Reg = 0x00058011
	GicrBaseGpa Reg = 0x00063000
	InternalActivityState Reg = 0x00000004

	IdAa64Pfr0El1  Reg = 0x22020
	IdAa64Isar0El1 Reg = 0x22030
	IdAa64Isar1El1 Reg = 0x22031
	IdAa64Mmfr0El1 Reg = 0x22038
	MidrEl1        Reg = 0x00040051
)

func Xn(n int) Reg { return X0 + Reg(n) }
func Qn(n int) Reg { return Q0 + Reg(n) }

// AnyVP is used for partition-wide registers (ID registers).
const AnyVP = 0xFFFFFFFF

// Exit reasons.
const (
	ExitNone                   = 0
	ExitUnmappedGpa            = 0x80000000
	ExitGpaIntercept           = 0x80000001
	ExitInvalidVpRegisterValue = 0x80000020
	ExitUnrecoverableException = 0x80000021
	ExitUnsupportedFeature     = 0x80000022
	ExitHypercall              = 0x80000050
	ExitArm64Reset             = 0x8001000C
	ExitCanceled               = 0xFFFFFFFF
)

// ExitContext is WHV_RUN_VP_EXIT_CONTEXT (272 bytes on arm64).
type ExitContext [272]byte

func (c *ExitContext) u64(off int) uint64 { return binary.LittleEndian.Uint64(c[off:]) }
func (c *ExitContext) Reason() uint32     { return binary.LittleEndian.Uint32(c[0:]) }
func (c *ExitContext) Pc() uint64         { return c.u64(24) }
func (c *ExitContext) Cpsr() uint64       { return c.u64(32) }
func (c *ExitContext) AccessType() uint8  { return c[21] }

// Hypercall exit fields.
func (c *ExitContext) HvcImm() uint16 { return binary.LittleEndian.Uint16(c[40:]) }
func (c *ExitContext) HvcX(n int) uint64 {
	return c.u64(48 + 8*n) // X0..X17
}

// Memory access exit fields.
func (c *ExitContext) Gva() uint64      { return c.u64(56) }
func (c *ExitContext) Gpa() uint64      { return c.u64(64) }
func (c *ExitContext) Syndrome() uint64 { return c.u64(72) }

func GetCapability(code uint32, out []byte) error {
	var written uint32
	r, _, _ := pGetCap.Call(uintptr(code), uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)), uintptr(unsafe.Pointer(&written)))
	return check("WHvGetCapability", r)
}

func Present() bool {
	var b [8]byte
	if err := GetCapability(CapHypervisorPresent, b[:]); err != nil {
		return false
	}
	return b[0] != 0
}

// IPABits returns the supported guest physical address width.
func IPABits() int {
	var b [8]byte
	if err := GetCapability(CapPhysicalAddressWidth, b[:]); err != nil {
		return 36
	}
	return int(binary.LittleEndian.Uint32(b[:]))
}

type Partition struct {
	h   uintptr
	nvp uint32
}

// NewPartition creates and sets up a partition with nvp processors and
// hypercall exits enabled.
func NewPartition(nvp uint32) (*Partition, error) {
	p := &Partition{nvp: nvp}
	r, _, _ := pCreate.Call(uintptr(unsafe.Pointer(&p.h)))
	if err := check("WHvCreatePartition", r); err != nil {
		return nil, err
	}
	var cnt [4]byte
	binary.LittleEndian.PutUint32(cnt[:], nvp)
	if err := p.setProp(PropProcessorCount, cnt[:]); err != nil {
		p.Close()
		return nil, err
	}
	var ic [64]byte
	binary.LittleEndian.PutUint32(ic[0:], gicEmuGICv3)
	binary.LittleEndian.PutUint64(ic[8:], GicdBase)
	binary.LittleEndian.PutUint32(ic[32:], ppiVTimer)
	binary.LittleEndian.PutUint32(ic[36:], ppiPMU)
	if err := p.setProp(PropArm64IcParameters, ic[:]); err != nil {
		p.Close()
		return nil, err
	}
	var ext [8]byte
	binary.LittleEndian.PutUint64(ext[:], ExtendedExitHypercall)
	if err := p.setProp(PropExtendedVmExits, ext[:]); err != nil {
		p.Close()
		return nil, err
	}
	r, _, _ = pSetup.Call(p.h)
	if err := check("WHvSetupPartition", r); err != nil {
		p.Close()
		return nil, err
	}
	for i := uint32(0); i < nvp; i++ {
		if err := p.CreateVP(i); err != nil {
			p.Close()
			return nil, err
		}
	}
	return p, nil
}

func (p *Partition) setProp(code uint32, b []byte) error {
	r, _, _ := pSetProp.Call(p.h, uintptr(code), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	return check(fmt.Sprintf("WHvSetPartitionProperty(%#x)", code), r)
}

func (p *Partition) Close() {
	if p.h != 0 {
		pDelete.Call(p.h)
		p.h = 0
	}
}

func (p *Partition) MapGpa(host uintptr, gpa, size uint64, flags uint32) error {
	r, _, _ := pMap.Call(p.h, host, uintptr(gpa), uintptr(size), uintptr(flags))
	return check("WHvMapGpaRange", r)
}

func (p *Partition) UnmapGpa(gpa, size uint64) error {
	r, _, _ := pUnmap.Call(p.h, uintptr(gpa), uintptr(size))
	return check("WHvUnmapGpaRange", r)
}

func (p *Partition) CreateVP(index uint32) error {
	r, _, _ := pCreateVp.Call(p.h, uintptr(index), 0)
	if err := check("WHvCreateVirtualProcessor", r); err != nil {
		return err
	}
	return p.SetRegs(index, []Reg{GicrBaseGpa}, []uint64{GicrBase + GicrStride*uint64(index)})
}

func (p *Partition) DeleteVP(index uint32) error {
	r, _, _ := pDeleteVp.Call(p.h, uintptr(index))
	return check("WHvDeleteVirtualProcessor", r)
}

// SetRegs sets 64-bit registers.
func (p *Partition) SetRegs(vp uint32, names []Reg, vals []uint64) error {
	buf := make([]uint64, 2*len(vals))
	for i, v := range vals {
		buf[2*i] = v
	}
	r, _, _ := pSetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&names[0])), uintptr(len(names)), uintptr(unsafe.Pointer(&buf[0])))
	return check("WHvSetVirtualProcessorRegisters", r)
}

// GetRegs reads 64-bit registers into vals.
func (p *Partition) GetRegs(vp uint32, names []Reg, vals []uint64) error {
	buf := make([]uint64, 2*len(names))
	r, _, _ := pGetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&names[0])), uintptr(len(names)), uintptr(unsafe.Pointer(&buf[0])))
	if err := check("WHvGetVirtualProcessorRegisters", r); err != nil {
		return err
	}
	for i := range names {
		vals[i] = buf[2*i]
	}
	return nil
}

// SetRegs128 / GetRegs128 handle Q registers (lo, hi pairs).
func (p *Partition) SetRegs128(vp uint32, names []Reg, vals [][2]uint64) error {
	r, _, _ := pSetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&names[0])), uintptr(len(names)), uintptr(unsafe.Pointer(&vals[0])))
	return check("WHvSetVirtualProcessorRegisters", r)
}

func (p *Partition) GetRegs128(vp uint32, names []Reg, vals [][2]uint64) error {
	r, _, _ := pGetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&names[0])), uintptr(len(names)), uintptr(unsafe.Pointer(&vals[0])))
	return check("WHvGetVirtualProcessorRegisters", r)
}

// Run runs the VP until the next exit. Call from a locked OS thread.
func (p *Partition) Run(vp uint32, ctx *ExitContext) error {
	r, _, _ := pRun.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&ctx[0])), unsafe.Sizeof(*ctx))
	return check("WHvRunVirtualProcessor", r)
}

// Cancel forces a running VP to exit with ExitCanceled.
func (p *Partition) Cancel(vp uint32) error {
	r, _, _ := pCancel.Call(p.h, uintptr(vp), 0)
	return check("WHvCancelRunVirtualProcessor", r)
}
