package whp

import (
	"encoding/binary"
	"unsafe"
)

// Partition property codes (x64).
const (
	PropExtendedVmExits     = 0x1
	PropExceptionExitBitmap = 0x2
	PropProcessorFeatures   = 0x1001
	PropXsaveFeatures       = 0x1006
	PropProcessorCount      = 0x1FFF
)

// CapXsaveFeatures is WHvCapabilityCodeProcessorXsaveFeatures.
const CapXsaveFeatures = 0x1003

// WHV_PROCESSOR_XSAVE_FEATURES bits.
const (
	XsaveSupport = 1 << 0
	XsaveAVX     = 1 << 2

	// XsaveNoVector are the XSAVE instructions themselves: XSAVE, XSAVEOPT,
	// XSAVEC, XSAVES, XGETBV with ECX=1. Other processor features depend on
	// them: on a CPU with shadow stacks (Zen 3 and newer), for example,
	// WHvSetupPartition fails without XSAVES. User mode cannot execute that.
	XsaveNoVector = 3 | 7<<11

	// XsaveAVXOnly adds the features that need no more state than AVX: AVX,
	// AVX2, FMA; GFNI, VAES; VPCLMULQDQ; AVX-VNNI, AVX-IFMA, AVX-NE-CONVERT,
	// AVX-VNNI-INT8/INT16. Not in it: MPX, AVX-512, AVX10, AMX.
	XsaveAVXOnly = XsaveNoVector | 7<<2 | 3<<19 | 1<<22 | 0x1F<<30
)

// WHV_PROCESSOR_FEATURES bits of the instructions that use the AVX registers
// but are not among the XSAVE features.
const (
	featXOP  = 1 << 6
	featFMA4 = 1 << 19
	featF16C = 1 << 20
)

// WHV_EXTENDED_VM_EXITS bits.
const (
	ExtendedExitX64Cpuid  = 1 << 0
	ExtendedExitX64Msr    = 1 << 1
	ExtendedExitException = 1 << 2
	ExtendedExitHypercall = 1 << 5
)

// WHV_EXCEPTION_TYPE (x86 vector numbers).
const (
	ExcDivideError     = 0
	ExcDebug           = 1
	ExcBreakpoint      = 3
	ExcOverflow        = 4
	ExcBoundRange      = 5
	ExcInvalidOpcode   = 6
	ExcDeviceNotAvail  = 7
	ExcDoubleFault     = 8
	ExcInvalidTSS      = 10
	ExcSegmentNotPres  = 11
	ExcStackFault      = 12
	ExcGeneralProtect  = 13
	ExcPageFault       = 14
	ExcFloatingPoint   = 16
	ExcAlignmentCheck  = 17
	ExcMachineCheck    = 18
	ExcSimdFloatingPnt = 19
)

// Register names (WHV_REGISTER_NAME, x64).
const (
	Rax    Reg = 0x00
	Rcx    Reg = 0x01
	Rdx    Reg = 0x02
	Rbx    Reg = 0x03
	Rsp    Reg = 0x04
	Rbp    Reg = 0x05
	Rsi    Reg = 0x06
	Rdi    Reg = 0x07
	R8     Reg = 0x08
	R11    Reg = 0x0B
	Rip    Reg = 0x10
	Rflags Reg = 0x11
	Es     Reg = 0x12
	Cs     Reg = 0x13
	Ss     Reg = 0x14
	Ds     Reg = 0x15
	Fs     Reg = 0x16
	Gs     Reg = 0x17
	Ldtr   Reg = 0x18
	Tr     Reg = 0x19
	Idtr   Reg = 0x1A
	Gdtr   Reg = 0x1B
	Cr0    Reg = 0x1C
	Cr2    Reg = 0x1D
	Cr3    Reg = 0x1E
	Cr4    Reg = 0x1F
	Cr8    Reg = 0x20
	XCr0   Reg = 0x27

	Xmm0             Reg = 0x1000
	FpMmx0           Reg = 0x1010
	FpControlStatus  Reg = 0x1018
	XmmControlStatus Reg = 0x1019

	Tsc          Reg = 0x2000
	Efer         Reg = 0x2001
	KernelGsBase Reg = 0x2002
	Pat          Reg = 0x2004
	Star         Reg = 0x2008
	Lstar        Reg = 0x2009
	Sfmask       Reg = 0x200B
)

// GPR returns the n-th general purpose register in encoding order
// (rax rcx rdx rbx rsp rbp rsi rdi r8..r15).
func GPR(n int) Reg  { return Rax + Reg(n) }
func XmmN(n int) Reg { return Xmm0 + Reg(n) }
func StN(n int) Reg  { return FpMmx0 + Reg(n) }

// Exit reasons (x64).
const (
	ExitNone                   = 0x0
	ExitMemoryAccess           = 0x1
	ExitX64IoPortAccess        = 0x2
	ExitUnrecoverableException = 0x4
	ExitInvalidVpRegisterValue = 0x5
	ExitUnsupportedFeature     = 0x6
	ExitX64InterruptWindow     = 0x7
	ExitX64Halt                = 0x8
	ExitX64MsrAccess           = 0x1000
	ExitX64Cpuid               = 0x1001
	ExitException              = 0x1002
	ExitHypercall              = 0x1005
	ExitCanceled               = 0x2001
)

// ExitContext is WHV_RUN_VP_EXIT_CONTEXT (x64). The buffer is larger than
// the structure; the API accepts any size >= sizeof.
type ExitContext [256]byte

func (c *ExitContext) u64(off int) uint64 { return binary.LittleEndian.Uint64(c[off:]) }
func (c *ExitContext) u32(off int) uint32 { return binary.LittleEndian.Uint32(c[off:]) }
func (c *ExitContext) Reason() uint32     { return c.u32(0) }

// VpContext (offset 8): ExecutionState u16, InstructionLength:4|Cr8:4 u8,
// reserved, Cs segment (16 bytes) at 16, Rip at 32, Rflags at 40.
func (c *ExitContext) InstructionLength() int { return int(c[10] & 0xF) }
func (c *ExitContext) Rip() uint64            { return c.u64(32) }
func (c *ExitContext) Rflags() uint64         { return c.u64(40) }

// Exception context (union at 48).
func (c *ExitContext) ExcInstructionBytes() []byte {
	n := int(c[48])
	if n > 16 {
		n = 16
	}
	return c[52 : 52+n]
}
func (c *ExitContext) ExcInfo() uint32       { return c.u32(68) }
func (c *ExitContext) ExcType() uint8        { return c[72] }
func (c *ExitContext) ExcErrorCode() uint32  { return c.u32(76) }
func (c *ExitContext) ExcParameter() uint64  { return c.u64(80) }
func (c *ExitContext) MemGpa() uint64        { return c.u64(72) }
func (c *ExitContext) MemGva() uint64        { return c.u64(80) }
func (c *ExitContext) MemAccessInfo() uint32 { return c.u32(68) }

// IPABits is the guest physical address width assumed on x64 hosts.
func IPABits() int { return 36 }

// XsaveFeatures returns the XSAVE features that a partition can have.
func XsaveFeatures() uint64 {
	var b [8]byte
	if pGetXsave.Find() != nil || pSetXsave.Find() != nil || GetCapability(CapXsaveFeatures, b[:]) != nil {
		return 0
	}
	return binary.LittleEndian.Uint64(b[:])
}

// NewPartition creates and sets up an x64 partition with nvp processors in
// which every guest exception exits to the host (there is no guest kernel).
// CPUID offers of the vector extensions only those in xsave.
func NewPartition(nvp uint32, xsave uint64) (p *Partition, err error) {
	privileged(func() { p, err = newPartition(nvp, xsave) })
	return p, err
}

func newPartition(nvp uint32, xsave uint64) (*Partition, error) {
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
	var xs [8]byte
	binary.LittleEndian.PutUint64(xs[:], xsave)
	if err := p.setProp(PropXsaveFeatures, xs[:]); err != nil {
		p.Close()
		return nil, err
	}
	if xsave&XsaveAVX == 0 {
		var f [8]byte
		if err := p.getProp(PropProcessorFeatures, f[:]); err != nil {
			p.Close()
			return nil, err
		}
		binary.LittleEndian.PutUint64(f[:], binary.LittleEndian.Uint64(f[:])&^(featXOP|featFMA4|featF16C))
		if err := p.setProp(PropProcessorFeatures, f[:]); err != nil {
			p.Close()
			return nil, err
		}
	}
	var ext [8]byte
	binary.LittleEndian.PutUint64(ext[:], ExtendedExitException)
	if err := p.setProp(PropExtendedVmExits, ext[:]); err != nil {
		p.Close()
		return nil, err
	}
	var bm [8]byte
	mask := uint64(0)
	for _, e := range []uint{ExcDivideError, ExcDebug, ExcBreakpoint, ExcOverflow, ExcBoundRange,
		ExcInvalidOpcode, ExcDeviceNotAvail, ExcDoubleFault, ExcInvalidTSS, ExcSegmentNotPres,
		ExcStackFault, ExcGeneralProtect, ExcPageFault, ExcFloatingPoint, ExcAlignmentCheck,
		ExcSimdFloatingPnt} {
		mask |= 1 << e
	}
	binary.LittleEndian.PutUint64(bm[:], mask)
	if err := p.setProp(PropExceptionExitBitmap, bm[:]); err != nil {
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

// CreateVP creates virtual processor index.
func (p *Partition) CreateVP(index uint32) error {
	r, _, _ := pCreateVp.Call(p.h, uintptr(index), 0)
	return check("WHvCreateVirtualProcessor", r)
}

var (
	pGetXsave = dll.NewProc("WHvGetVirtualProcessorXsaveState")
	pSetXsave = dll.NewProc("WHvSetVirtualProcessorXsaveState")
)

// GetXsave reads the XSAVE image (in the compacted format) into b and
// returns its size.
func (p *Partition) GetXsave(vp uint32, b []byte) (int, error) {
	var n uint32
	r, _, _ := pGetXsave.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n)))
	return int(n), check("WHvGetVirtualProcessorXsaveState", r)
}

// SetXsave loads an XSAVE image in the format and size that GetXsave returns.
func (p *Partition) SetXsave(vp uint32, b []byte) error {
	r, _, _ := pSetXsave.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	return check("WHvSetVirtualProcessorXsaveState", r)
}

// Segment builds a WHV_X64_SEGMENT_REGISTER value.
func Segment(base uint64, limit uint32, selector uint16, attr uint16) [2]uint64 {
	return [2]uint64{base, uint64(limit) | uint64(selector)<<32 | uint64(attr)<<48}
}

// Table builds a WHV_X64_TABLE_REGISTER value (Pad[3], Limit, Base).
func Table(base uint64, limit uint16) [2]uint64 {
	return [2]uint64{uint64(limit) << 48, base}
}
