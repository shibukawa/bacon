// Package whp binds the Windows Hypervisor Platform API (WinHvPlatform.dll).
// Architecture-specific definitions follow WinHvPlatformDefs.h and live in
// whp_windows_arm64.go and whp_windows_amd64.go.
package whp

import (
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	dll       = syscall.NewLazyDLL("WinHvPlatform.dll")
	pGetCap   = dll.NewProc("WHvGetCapability")
	pCreate   = dll.NewProc("WHvCreatePartition")
	pSetProp  = dll.NewProc("WHvSetPartitionProperty")
	pGetProp  = dll.NewProc("WHvGetPartitionProperty")
	pSetup    = dll.NewProc("WHvSetupPartition")
	pDelete   = dll.NewProc("WHvDeletePartition")
	pCreateVp = dll.NewProc("WHvCreateVirtualProcessor")
	pDeleteVp = dll.NewProc("WHvDeleteVirtualProcessor")
	pSetRegs  = dll.NewProc("WHvSetVirtualProcessorRegisters")
	pGetRegs  = dll.NewProc("WHvGetVirtualProcessorRegisters")
	pMap      = dll.NewProc("WHvMapGpaRange")
	pUnmap    = dll.NewProc("WHvUnmapGpaRange")
	pAdvise   = dll.NewProc("WHvAdviseGpaRange")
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

// Capability codes shared by both architectures.
const (
	CapHypervisorPresent = 0
	CapFeatures          = 1
	CapExtendedVmExits   = 2
)

// Reg is a WHV_REGISTER_NAME.
type Reg uint32

// AnyVP is used for partition-wide registers.
const AnyVP = 0xFFFFFFFF

// Map flags.
const (
	MapRead    = 1
	MapWrite   = 2
	MapExecute = 4
)

type Partition struct {
	h   uintptr
	nvp uint32
}

// GetCapability is the first call into WinHvPlatform.dll (Present calls it
// before anything else), so it is the one that finds out whether the DLL can
// be loaded: Call would panic where it cannot.
func GetCapability(code uint32, out []byte) error {
	if err := pGetCap.Find(); err != nil {
		return fmt.Errorf("WHvGetCapability: %w", err)
	}
	var written uint32
	var r uintptr
	privileged(func() {
		r, _, _ = pGetCap.Call(uintptr(code), uintptr(unsafe.Pointer(&out[0])), uintptr(len(out)), uintptr(unsafe.Pointer(&written)))
	})
	return check("WHvGetCapability", r)
}

// Present reports whether the hypervisor can be used. Once it could, that is
// remembered: a confined process cannot ask again after DropToken.
func Present() bool {
	if present.Load() {
		return true
	}
	var b [8]byte
	if err := GetCapability(CapHypervisorPresent, b[:]); err != nil || b[0] == 0 {
		return false
	}
	present.Store(true)
	return true
}

var present atomic.Bool

func (p *Partition) setProp(code uint32, b []byte) error {
	r, _, _ := pSetProp.Call(p.h, uintptr(code), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)))
	return check(fmt.Sprintf("WHvSetPartitionProperty(%#x)", code), r)
}

func (p *Partition) getProp(code uint32, b []byte) error {
	var n uint32
	r, _, _ := pGetProp.Call(p.h, uintptr(code), uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&n)))
	return check(fmt.Sprintf("WHvGetPartitionProperty(%#x)", code), r)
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

// PopulateGpa makes the hypervisor map all pages of a range at once, instead
// of each when the guest first writes to it. It is only a hint.
func (p *Partition) PopulateGpa(gpa, size uint64) error {
	if err := pAdvise.Find(); err != nil {
		return err
	}
	const populate, write = 0, 1
	r := [2]uint64{gpa, size}
	how := [2]uint32{0, write} // flags, access type
	hr, _, _ := pAdvise.Call(p.h, uintptr(unsafe.Pointer(&r)), 1, populate, uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how))
	return check("WHvAdviseGpaRange", hr)
}

func (p *Partition) UnmapGpa(gpa, size uint64) error {
	r, _, _ := pUnmap.Call(p.h, uintptr(gpa), uintptr(size))
	return check("WHvUnmapGpaRange", r)
}

func (p *Partition) DeleteVP(index uint32) error {
	r, _, _ := pDeleteVp.Call(p.h, uintptr(index))
	return check("WHvDeleteVirtualProcessor", r)
}

// regBuf is what GetRegs and SetRegs pass to the DLL. They run at each system
// call, and what is passed must be on the heap (Call is uintptrescapes), so
// the buffers are used again. The names are copied too, for the callers'
// slices to stay on their stacks.
type regBuf struct {
	names [maxRegs]Reg
	vals  [maxRegs][2]uint64 // WHV_REGISTER_VALUE
}

// maxRegs is the most registers that GetRegs and SetRegs take at once.
const maxRegs = 64

var regBufs = sync.Pool{New: func() any { return new(regBuf) }}

// SetRegs sets 64-bit registers.
func (p *Partition) SetRegs(vp uint32, names []Reg, vals []uint64) error {
	b := regBufs.Get().(*regBuf)
	defer regBufs.Put(b)
	n := copy(b.names[:len(names)], names)
	for i, v := range vals[:n] {
		b.vals[i] = [2]uint64{v}
	}
	r, _, _ := pSetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&b.names)), uintptr(n), uintptr(unsafe.Pointer(&b.vals)))
	return check("WHvSetVirtualProcessorRegisters", r)
}

// GetRegs reads 64-bit registers into vals.
func (p *Partition) GetRegs(vp uint32, names []Reg, vals []uint64) error {
	b := regBufs.Get().(*regBuf)
	defer regBufs.Put(b)
	n := copy(b.names[:len(names)], names)
	r, _, _ := pGetRegs.Call(p.h, uintptr(vp), uintptr(unsafe.Pointer(&b.names)), uintptr(n), uintptr(unsafe.Pointer(&b.vals)))
	if err := check("WHvGetVirtualProcessorRegisters", r); err != nil {
		return err
	}
	for i := range n {
		vals[i] = b.vals[i][0]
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
