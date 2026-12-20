//go:build linux

package kvm

import (
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// x86 ioctl numbers.
const (
	getSupportedCPUID = 0xC008AE05
	setTSSAddr        = 0xAE47
	getRegs           = 0x8090AE81
	setRegs           = 0x4090AE82
	getSregs          = 0x8138AE83
	setSregs          = 0x4138AE84
	getFPU            = 0x81A0AE8C
	setFPU            = 0x41A0AE8D
	setCPUID2         = 0x4008AE90
	setMSRs           = 0x4008AE89
	getMSRs           = 0xC008AE88
	getXsave          = 0x9000AEA4
	setXsave          = 0x5000AEA5
	setXCRs           = 0x4188AEA7
	setDeviceAttr     = 0x4018AEE1
)

// CapVCPUAttributes is KVM_CAP_VCPU_ATTRIBUTES: KVM_SET_DEVICE_ATTR on a
// vCPU, which sets its TSC offset (Linux 5.16).
const CapVCPUAttributes = 127

const (
	syncRegs = 1 // KVM_SYNC_X86_REGS
)

// Offsets in struct kvm_run of the synchronized registers.
const (
	offValidRegs = 288
	offDirtyRegs = 296
	offSyncRegs  = 304
)

type vcpuArch struct{}

// NewVM creates a VM.
func NewVM() (*VM, error) {
	return newVM(0, []capability{{CapSyncRegs, "synchronized registers"}, {CapImmediateExit, "immediate exit"}, {CapReadonlyMem, "read-only memory"}})
}

// NewVCPU creates vCPU id, whose general purpose registers are synchronized
// through the run structure at each exit and entry.
func (vm *VM) NewVCPU(id uint32) (*VCPU, error) {
	c, err := vm.newVCPU(id)
	if err != nil {
		return nil, err
	}
	*c.field32(offValidRegs) = syncRegs
	return c, nil
}

// Run enters the guest until an exit, whose reason it returns. A signal
// or RequestExit makes it fail with EINTR.
func (c *VCPU) Run() (uint32, error) {
	dirty := *c.field64(offDirtyRegs) != 0
	var saved Regs
	if dirty {
		saved = *c.Regs()
	}
	*c.field32(offExitReason) = 0
	if _, err := ioctl(c.fd, run, 0); err != nil {
		if err == unix.EINTR && dirty && *c.field32(offExitReason) != ExitIntr {
			// Stopped before entering (RequestExit): KVM did not load the
			// registers but wrote the old ones over them.
			*c.Regs() = saved
			c.MarkRegs()
		}
		return 0, err
	}
	return *c.field32(offExitReason), nil
}

// RequestWindow makes Run return ExitIRQWindowOpen as soon as the guest
// enables interrupts (with no interrupt controller in the kernel), until
// ClearWindow.
func (c *VCPU) RequestWindow() {
	atomic.OrUint32(c.field32(offImmediateExit), 1)
}

func (c *VCPU) ClearWindow() {
	atomic.AndUint32(c.field32(offImmediateExit), ^uint32(0xFF))
}

// IO returns the details of an ExitIO: the port, whether it was OUT, the
// access size and the data.
func (c *VCPU) IO() (port uint16, out bool, size uint8, data []byte) {
	p := unsafe.Add(c.run, offExit)
	dir := *(*uint8)(p)
	size = *(*uint8)(unsafe.Add(p, 1))
	port = *(*uint16)(unsafe.Add(p, 2))
	count := *(*uint32)(unsafe.Add(p, 4))
	off := *(*uint64)(unsafe.Add(p, 8))
	return port, dir == 1, size, unsafe.Slice((*byte)(unsafe.Add(c.run, off)), int(size)*int(count))
}

// Regs is struct kvm_regs.
type Regs struct {
	RAX, RBX, RCX, RDX, RSI, RDI, RSP, RBP uint64
	R8, R9, R10, R11, R12, R13, R14, R15   uint64
	RIP, RFLAGS                            uint64
}

// Segment is struct kvm_segment.
type Segment struct {
	Base     uint64
	Limit    uint32
	Selector uint16
	Type     uint8
	Present  uint8
	DPL      uint8
	DB       uint8
	S        uint8
	L        uint8
	G        uint8
	AVL      uint8
	Unusable uint8
	_        uint8
}

// DTable is struct kvm_dtable.
type DTable struct {
	Base  uint64
	Limit uint16
	_     [3]uint16
}

// Sregs is struct kvm_sregs.
type Sregs struct {
	CS, DS, ES, FS, GS, SS Segment
	TR, LDT                Segment
	GDT, IDT               DTable
	CR0, CR2, CR3, CR4     uint64
	CR8                    uint64
	EFER                   uint64
	APICBase               uint64
	InterruptBitmap        [4]uint64
}

// FPU is struct kvm_fpu (the FXSAVE state).
type FPU struct {
	FPR        [8][16]byte
	FCW, FSW   uint16
	FTWX       uint8
	_          uint8
	LastOpcode uint16
	LastIP     uint64
	LastDP     uint64
	XMM        [16][16]byte
	MXCSR      uint32
	_          uint32
}

// CPUIDEntry is struct kvm_cpuid_entry2.
type CPUIDEntry struct {
	Function, Index, Flags uint32
	EAX, EBX, ECX, EDX     uint32
	_                      [3]uint32
}

var _ = [1]struct{}{}[unsafe.Sizeof(Sregs{})-312]
var _ = [1]struct{}{}[unsafe.Sizeof(FPU{})-416]
var _ = [1]struct{}{}[unsafe.Sizeof(CPUIDEntry{})-40]

// SupportedCPUID returns the CPUID leaves that KVM can present.
func SupportedCPUID() ([]CPUIDEntry, error) {
	fd, err := sys()
	if err != nil {
		return nil, err
	}
	for n := 128; n <= 4096; n *= 2 {
		buf := make([]byte, 8+n*40)
		*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(n)
		_, err := ioctl(fd, getSupportedCPUID, uintptr(unsafe.Pointer(&buf[0])))
		if err == nil {
			got := *(*uint32)(unsafe.Pointer(&buf[0]))
			return append([]CPUIDEntry(nil), unsafe.Slice((*CPUIDEntry)(unsafe.Pointer(&buf[8])), got)...), nil
		}
		if !errors.Is(err, unix.E2BIG) { // E2BIG: more room needed
			return nil, fmt.Errorf("kvm: supported CPUID: %w", err)
		}
	}
	return nil, fmt.Errorf("kvm: supported CPUID: too many entries")
}

// SetTSSAddr reserves the three pages at gpa that Intel CPUs need for
// real mode emulation (never used here, but KVM requires it).
func (vm *VM) SetTSSAddr(gpa uint64) error {
	_, err := ioctl(vm.fd, setTSSAddr, uintptr(gpa))
	return err
}

// SetCPUID sets the CPUID leaves the guest sees.
func (c *VCPU) SetCPUID(e []CPUIDEntry) error {
	buf := make([]byte, 8+len(e)*40)
	*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(len(e))
	copy(unsafe.Slice((*CPUIDEntry)(unsafe.Pointer(&buf[8])), len(e)), e)
	if err := c.ioctl(setCPUID2, unsafe.Pointer(&buf[0])); err != nil {
		return fmt.Errorf("kvm: set CPUID: %w", err)
	}
	return nil
}

// SetTSCOffset makes the guest's TSC the host's plus off
// (KVM_VCPU_TSC_CTRL, KVM_VCPU_TSC_OFFSET). KVM makes it start at 0 when
// the vCPU is created, and vCPUs created a second or more apart would not
// agree.
func (c *VCPU) SetTSCOffset(off int64) error {
	v := new(int64) // on the heap: the kernel reads it through an integer
	*v = off
	attr := struct {
		flags, group uint32
		attr, addr   uint64
	}{addr: uint64(uintptr(unsafe.Pointer(v)))}
	err := c.ioctl(setDeviceAttr, unsafe.Pointer(&attr))
	runtime.KeepAlive(v)
	if err != nil {
		return fmt.Errorf("kvm: set TSC offset: %w", err)
	}
	return nil
}

// SetMSRs writes model specific registers (index -> value).
func (c *VCPU) SetMSRs(msrs map[uint32]uint64) error {
	buf := make([]byte, 8+16*len(msrs))
	*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(len(msrs))
	i := 0
	for idx, v := range msrs {
		e := buf[8+16*i:]
		*(*uint32)(unsafe.Pointer(&e[0])) = idx
		*(*uint64)(unsafe.Pointer(&e[8])) = v
		i++
	}
	n, err := ioctl(c.fd, setMSRs, uintptr(unsafe.Pointer(&buf[0])))
	if err == nil && int(n) != len(msrs) {
		err = fmt.Errorf("%d of %d written", n, len(msrs))
	}
	if err != nil {
		return fmt.Errorf("kvm: set MSRs: %w", err)
	}
	return nil
}

// GetMSRs reads model specific registers.
func (c *VCPU) GetMSRs(idx ...uint32) ([]uint64, error) {
	buf := make([]byte, 8+16*len(idx))
	*(*uint32)(unsafe.Pointer(&buf[0])) = uint32(len(idx))
	for i, x := range idx {
		*(*uint32)(unsafe.Pointer(&buf[8+16*i])) = x
	}
	n, err := ioctl(c.fd, getMSRs, uintptr(unsafe.Pointer(&buf[0])))
	if err == nil && int(n) != len(idx) {
		err = fmt.Errorf("%d of %d read", n, len(idx))
	}
	if err != nil {
		return nil, fmt.Errorf("kvm: get MSRs: %w", err)
	}
	v := make([]uint64, len(idx))
	for i := range idx {
		v[i] = *(*uint64)(unsafe.Pointer(&buf[8+16*i+8]))
	}
	return v, nil
}

// Regs returns the general purpose registers in the run structure: valid
// after each exit, and loaded at the next Run after MarkRegs.
func (c *VCPU) Regs() *Regs { return (*Regs)(unsafe.Add(c.run, offSyncRegs)) }

// MarkRegs makes the next Run load Regs.
func (c *VCPU) MarkRegs() { *c.field64(offDirtyRegs) |= syncRegs }

// GetSregs reads the special registers.
func (c *VCPU) GetSregs(s *Sregs) error { return c.ioctl(getSregs, unsafe.Pointer(s)) }

// SetSregs loads the special registers.
func (c *VCPU) SetSregs(s *Sregs) error { return c.ioctl(setSregs, unsafe.Pointer(s)) }

// GetFPU reads the x87 and SSE state.
func (c *VCPU) GetFPU(f *FPU) error { return c.ioctl(getFPU, unsafe.Pointer(f)) }

// SetFPU loads the x87 and SSE state.
func (c *VCPU) SetFPU(f *FPU) error { return c.ioctl(setFPU, unsafe.Pointer(f)) }

// Xsave is struct kvm_xsave: an XSAVE image in the standard format.
type Xsave [4096]byte

// GetXsave reads the x87, SSE and AVX state.
func (c *VCPU) GetXsave(x *Xsave) error { return c.ioctl(getXsave, unsafe.Pointer(x)) }

// SetXsave loads the x87, SSE and AVX state.
func (c *VCPU) SetXsave(x *Xsave) error { return c.ioctl(setXsave, unsafe.Pointer(x)) }

// SetXCR0 sets the extended control register 0. SetCPUID must come first.
func (c *VCPU) SetXCR0(v uint64) error {
	var x struct { // struct kvm_xcrs
		n, flags uint32
		xcrs     [16]struct {
			xcr, _ uint32
			value  uint64
		}
		_ [16]uint64
	}
	x.n = 1
	x.xcrs[0].value = v
	return c.ioctl(setXCRs, unsafe.Pointer(&x))
}

// LoadRegs writes the general purpose registers right away (outside a
// Run, e.g. before the first one).
func (c *VCPU) LoadRegs(r *Regs) error { return c.ioctl(setRegs, unsafe.Pointer(r)) }

// ReadRegs reads the general purpose registers right away.
func (c *VCPU) ReadRegs(r *Regs) error { return c.ioctl(getRegs, unsafe.Pointer(r)) }
