package whp

import (
	"encoding/binary"
	"unsafe"
)

// Capability codes (arm64).
const CapPhysicalAddressWidth = 0x100A

// Partition property codes (arm64).
const (
	PropExtendedVmExits   = 0x1
	PropArm64IcParameters = 0x1012
	PropProcessorCount    = 0x1FFF
)

const ExtendedExitHypercall = 1 << 5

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

const (
	X0                    Reg = 0x00020000
	Fp                    Reg = 0x0002001D
	Lr                    Reg = 0x0002001E
	Sp                    Reg = 0x0002001F
	SpEl0                 Reg = 0x00020020
	SpEl1                 Reg = 0x00020021
	Pc                    Reg = 0x00020022
	Pstate                Reg = 0x00020023
	Q0                    Reg = 0x00030000
	MpidrEl1              Reg = 0x00040001
	SctlrEl1              Reg = 0x00040002
	CpacrEl1              Reg = 0x00040004
	Ttbr0El1              Reg = 0x00040005
	Ttbr1El1              Reg = 0x00040006
	TcrEl1                Reg = 0x00040007
	EsrEl1                Reg = 0x00040008
	FarEl1                Reg = 0x00040009
	MairEl1               Reg = 0x0004000B
	VbarEl1               Reg = 0x0004000C
	TpidrroEl0            Reg = 0x00040010
	TpidrEl1              Reg = 0x0004000E
	TpidrEl0              Reg = 0x00040011
	Fpcr                  Reg = 0x00040012
	Fpsr                  Reg = 0x00040013
	SpsrEl1               Reg = 0x00040014
	ElrEl1                Reg = 0x00040015
	CntkctlEl1            Reg = 0x00058008
	CntvctEl0             Reg = 0x00058011
	GicrBaseGpa           Reg = 0x00063000
	InternalActivityState Reg = 0x00000004

	IdAa64Pfr0El1  Reg = 0x22020
	IdAa64Isar0El1 Reg = 0x22030
	IdAa64Isar1El1 Reg = 0x22031
	IdAa64Mmfr0El1 Reg = 0x22038
	MidrEl1        Reg = 0x00040051
)

func Xn(n int) Reg { return X0 + Reg(n) }
func Qn(n int) Reg { return Q0 + Reg(n) }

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

// IPABits returns the supported guest physical address width.
func IPABits() int {
	var b [8]byte
	if err := GetCapability(CapPhysicalAddressWidth, b[:]); err != nil {
		return 36
	}
	return int(binary.LittleEndian.Uint32(b[:]))
}

// NewPartition creates and sets up a partition with nvp processors and
// hypercall exits enabled.
func NewPartition(nvp uint32) (p *Partition, err error) {
	privileged(func() { p, err = newPartition(nvp) })
	return p, err
}

func newPartition(nvp uint32) (*Partition, error) {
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

func (p *Partition) CreateVP(index uint32) error {
	r, _, _ := pCreateVp.Call(p.h, uintptr(index), 0)
	if err := check("WHvCreateVirtualProcessor", r); err != nil {
		return err
	}
	return p.SetRegs(index, []Reg{GicrBaseGpa}, []uint64{GicrBase + GicrStride*uint64(index)})
}
