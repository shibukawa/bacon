package vm

// The Windows Hypervisor Platform part of an x86-64 machine (see
// vm_amd64.go). There is no guest kernel at all: no GDT/IDT, no ring-0 code.
// Every exception vector is configured to exit to the host
// (WHvPartitionPropertyCodeExceptionExitBitmap), where the trap is decoded.
// TLB invalidation is done by rewriting CR3 through the API.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/shibukawa/bacon/internal/amd64"
	"github.com/shibukawa/bacon/internal/whp"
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
)

type machState struct {
	Part   *whp.Partition
	avx    bool
	layout xsaveLayout
}

type vpState struct {
	ctx   whp.ExitContext
	xsave []byte // for GetRegs and SetRegs, with AVX
}

// Backend names what runs the guest's code.
func (m *Machine) Backend() string { return "whp" }

// MayStartProcesses reports whether guest code runs in processes that bacon
// starts: never here.
func MayStartProcesses() bool { return false }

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
	part, layout, err := newPartition(cfg)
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
		mem.attachShared(cfg.Shared, top, part.MapGpa)
	}
	mem.setWindowHooks(part.MapGpa, part.UnmapGpa, top)
	m := &Machine{machState: machState{Part: part, avx: layout.why == nil, layout: layout}, Mem: mem}
	m.vpPool.init(cfg.VCPU)
	return m, nil
}

// newPartition creates the partition, with AVX if the hypervisor can save
// its state. If it cannot, CPUID must not offer AVX: the guest would get #UD.
func newPartition(cfg Config) (*whp.Partition, xsaveLayout, error) {
	const need = whp.XsaveSupport | whp.XsaveAVX
	have := whp.XsaveFeatures()
	var l xsaveLayout
	switch {
	case cfg.NoAVX:
		l.why = errors.New("not wanted")
	case have&need != need:
		l.why = fmt.Errorf("XSAVE features %#x", have)
	default:
		p, err := whp.NewPartition(cfg.VCPU, have&whp.XsaveAVXOnly)
		if err != nil {
			return nil, l, err
		}
		if l = probeXsave(p); l.why == nil {
			return p, l, nil
		}
		p.Close()
	}
	p, err := whp.NewPartition(cfg.VCPU, have&whp.XsaveNoVector)
	return p, l, err
}

// xsaveLayout describes the hypervisor's XSAVE images. They can have other
// components behind the AVX state (shadow stacks), which the guest never uses.
type xsaveLayout struct {
	size  int
	xcomp uint64 // XCOMP_BV
	why   error  // why the guest has no AVX, or nil
}

// probeXsave enables AVX on VP 0 and checks that its XSAVE image has the
// AVX state where GetRegs and SetRegs expect it.
func probeXsave(p *whp.Partition) (l xsaveLayout) {
	if l.why = p.SetRegs(0, []whp.Reg{whp.Cr4, whp.XCr0}, []uint64{amd64.CR4 | amd64.CR4OSXSAVE, xcr0AVX}); l.why != nil {
		return l
	}
	b := newXsave(16 << 10)
	if l.size, l.why = p.GetXsave(0, b); l.why != nil {
		return l
	}
	l.xcomp = binary.LittleEndian.Uint64(b[xcompBV:])
	// In the compacted format all three components must be there; in the
	// standard one (0) the offsets are fixed.
	const compact = xcompCompacted | xcr0AVX
	if l.size < XsaveSize || l.size > len(b) || l.xcomp != 0 && l.xcomp&compact != compact {
		l.why = fmt.Errorf("XSAVE image of %d bytes, XCOMP_BV %#x", l.size, l.xcomp)
		return l
	}
	r := NewUserRegs(0, 0)
	r.YMMH[0][0] = 1
	b = b[:l.size]
	l.put(&r, b)
	if l.why = p.SetXsave(0, b); l.why != nil {
		l.why = fmt.Errorf("%w (%d bytes, XCOMP_BV %#x)", l.why, l.size, l.xcomp)
	}
	return l
}

// put writes r's floating point state as the hypervisor wants it.
func (l *xsaveLayout) put(r *Regs, b []byte) {
	r.PutXsave(b)
	binary.LittleEndian.PutUint64(b[xcompBV:], l.xcomp)
	clear(b[XsaveSize:]) // the other components are in their initial state
}

// newXsave returns a buffer for an XSAVE image, aligned as XSAVE wants it.
func newXsave(size int) []byte {
	b := make([]byte, size+63)
	off := int(-uintptr(unsafe.Pointer(&b[0])) & 63)
	return b[off : off+size]
}

// HasAVX reports whether the guest can use AVX.
func (m *Machine) HasAVX() bool { return m.avx }

// TSC reads the guest's TSC, and the host's just before and after.
func (v *VCPU) TSC() (before, guest, after uint64, err error) {
	var g [1]uint64
	before = HostTSC()
	err = v.m.Part.GetRegs(v.Index, []whp.Reg{whp.Tsc}, g[:])
	return before, g[0], HostTSC(), err
}

// TSCStable reports whether the host's TSC can keep time: it is invariant
// (CPUID 0x80000007 EDX bit 8), as Windows wants it for its own performance
// counter.
var TSCStable = sync.OnceValue(func() bool {
	if max, _, _, _ := hostCPUID(0x8000_0000, 0); max < 0x8000_0007 {
		return false
	}
	_, _, _, d := hostCPUID(0x8000_0007, 0)
	return d&(1<<8) != 0
})

// HostCPUID reports false: the hypervisor answers CPUID as bacon says.
func (m *Machine) HostCPUID() bool { return false }

func (m *Machine) Close() {
	m.Mem.StopRelease()
	m.Part.Close()
	m.Mem.Close()
}

// initMode loads control registers and segments for CPL-3 long mode.
func (v *VCPU) initMode() error {
	p := v.m.Part
	names := []whp.Reg{whp.Cr0, whp.Cr4, whp.Efer, whp.Pat, whp.Rflags}
	vals := []uint64{amd64.CR0, amd64.CR4, amd64.EFER, 0x0007040600070406, rflagsDefault}
	if v.m.avx {
		vals[1] |= amd64.CR4OSXSAVE
		names, vals = append(names, whp.XCr0), append(vals, xcr0AVX)
		if v.xsave == nil {
			v.xsave = newXsave(v.m.layout.size)
		}
	}
	if err := p.SetRegs(v.Index, names, vals); err != nil {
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

var gpNames = func() []whp.Reg {
	n := make([]whp.Reg, 0, 18)
	for i := 0; i < 16; i++ {
		n = append(n, whp.GPR(i))
	}
	return append(n, whp.Rip, whp.Rflags)
}()

// wideNames are the registers wider than 64 bits. With AVX all but the first
// two come from the XSAVE image instead.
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
	names := wideNames
	if v.m.avx {
		names = names[:2]
	}
	wide := make([][2]uint64, len(names))
	if err := v.m.Part.GetRegs128(v.Index, names, wide); err != nil {
		return err
	}
	r.FSBase, r.GSBase = wide[0][0], wide[1][0]
	if v.m.avx {
		if _, err := v.m.Part.GetXsave(v.Index, v.xsave); err != nil {
			return err
		}
		r.GetXsave(v.xsave)
		return nil
	}
	r.YMMH = [16][2]uint64{}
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
		whp.Segment(r.GSBase, 0xFFFFFFFF, userDS, attrUserData))
	if v.m.avx {
		if err := v.m.Part.SetRegs128(v.Index, wideNames[:2], wide); err != nil {
			return err
		}
		v.m.layout.put(r, v.xsave)
		return v.m.Part.SetXsave(v.Index, v.xsave)
	}
	wide = append(wide, r.FpCS, r.XmmCS)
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

var sysArgNames = []whp.Reg{whp.Rax, whp.Rdi, whp.Rsi, whp.Rdx, whp.GPR(10), whp.GPR(8), whp.GPR(9)}

// Run enters the guest. flush requests a TLB invalidation first (done by
// reloading CR3). It returns the next trap.
func (v *VCPU) Run(flush bool, t *Trap) error {
	if flush && v.root != 0 {
		if err := v.m.Part.SetRegs(v.Index, []whp.Reg{whp.Cr3}, []uint64{v.root}); err != nil {
			return err
		}
	}
	for again := 0; ; again++ {
		if err := v.m.Part.Run(v.Index, &v.ctx); err != nil {
			return err
		}
		c := &v.ctx
		switch c.Reason() {
		case whp.ExitException:
			a := archTrap{rip: c.Rip(), rflags: c.Rflags(), vector: c.ExcType(), errcode: c.ExcErrorCode()}
			a.resumeRIP = a.rip
			*t = Trap{arch: a, PC: a.rip}
			if err := v.decode(t, v.exception()); err != nil {
				return err
			}
			return nil
		case whp.ExitCanceled:
			return ErrCanceled
		case whp.ExitMemoryAccess:
			if again <= 16 && v.m.Mem.detached(c.MemGpa()) {
				continue
			}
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

// exception collects what decode needs from the exit context.
func (v *VCPU) exception() exception {
	c := &v.ctx
	return exception{
		insn: c.ExcInstructionBytes(),
		cr2:  c.ExcParameter(),
		sysArgs: func() ([7]uint64, error) {
			var vals [7]uint64
			err := v.m.Part.GetRegs(v.Index, sysArgNames, vals[:])
			return vals, err
		},
	}
}

// ReturnSyscall completes a SYSCALL with result ret, emulating its effects
// on RCX and R11.
func (v *VCPU) ReturnSyscall(t *Trap, ret uint64) error {
	next := t.arch.rip + 2
	return v.m.Part.SetRegs(v.Index,
		[]whp.Reg{whp.Rax, whp.Rcx, whp.R11, whp.Rip},
		[]uint64{ret, next, t.arch.rflags, next})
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

// afterLoad has nothing to do: the WHP stub has no code in guest memory.
func (m *Machine) afterLoad() error { return nil }
