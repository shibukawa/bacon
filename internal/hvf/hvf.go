//go:build darwin && arm64

// Package hvf binds Apple's Hypervisor.framework on arm64.
//
// The framework allows one VM per process, and a vCPU belongs to the thread
// that created it: every call on it except ExitVCPU must come from that thread,
// so callers lock their goroutine to its OS thread for the vCPU's lifetime.
// The process must be signed with the com.apple.security.hypervisor
// entitlement (see tools/darwin).
package hvf

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"github.com/shibukawa/bacon/internal/cfunc"
)

// The framework's functions that are called one at a time. Those on a running
// vCPU go through call lists (calls.go).
const framework = "/System/Library/Frameworks/Hypervisor.framework/Hypervisor"

var (
	vmConfigCreate      = cfunc.New(framework, "hv_vm_config_create")
	vmConfigSetIPASize  = cfunc.New(framework, "hv_vm_config_set_ipa_size")
	vmConfigGetMaxIPA   = cfunc.New(framework, "hv_vm_config_get_max_ipa_size")
	vmGetMaxVCPUCount   = cfunc.New(framework, "hv_vm_get_max_vcpu_count")
	vmCreate            = cfunc.New(framework, "hv_vm_create")
	vmDestroy           = cfunc.New(framework, "hv_vm_destroy")
	vmMap               = cfunc.New(framework, "hv_vm_map")
	vmUnmap             = cfunc.New(framework, "hv_vm_unmap")
	vcpuCreate          = cfunc.New(framework, "hv_vcpu_create")
	vcpuDestroy         = cfunc.New(framework, "hv_vcpu_destroy")
	vcpuRun             = cfunc.New(framework, "hv_vcpu_run")
	vcpuGetReg          = cfunc.New(framework, "hv_vcpu_get_reg")
	vcpuSetReg          = cfunc.New(framework, "hv_vcpu_set_reg")
	vcpuGetSysReg       = cfunc.New(framework, "hv_vcpu_get_sys_reg")
	vcpuSetSysReg       = cfunc.New(framework, "hv_vcpu_set_sys_reg")
	vcpuGetSIMDReg      = cfunc.New(framework, "hv_vcpu_get_simd_fp_reg")
	vcpuSetSIMDReg      = cfunc.New(framework, "hv_vcpu_set_simd_fp_reg")
	vcpuGetVTimerOffset = cfunc.New(framework, "hv_vcpu_get_vtimer_offset")
	vcpusExit           = cfunc.New(framework, "hv_vcpus_exit")
	vcpuSetPendingIntr  = cfunc.New(framework, "hv_vcpu_set_pending_interrupt")
	osRelease           = cfunc.New("", "os_release")
	machContinuousTime  = cfunc.New("", "mach_continuous_time")
	machAbsoluteTime    = cfunc.New("", "mach_absolute_time")
)

// load finds all of the framework's functions, so that a macOS without one of
// them is reported instead of crashing at its first use.
var load = sync.OnceValue(func() error {
	for _, f := range []*cfunc.Func{
		vmConfigCreate, vmConfigSetIPASize, vmConfigGetMaxIPA, vmGetMaxVCPUCount, vmCreate, vmDestroy, vmMap, vmUnmap,
		vcpuCreate, vcpuDestroy, vcpuRun, vcpuGetReg, vcpuSetReg, vcpuGetSysReg, vcpuSetSysReg,
		vcpuGetSIMDReg, vcpuSetSIMDReg, vcpuGetVTimerOffset, vcpusExit, vcpuSetPendingIntr, osRelease,
	} {
		if _, err := f.Find(); err != nil {
			return fmt.Errorf("Hypervisor.framework: %w", err)
		}
	}
	return nil
})

// Error is a failing hv_return_t.
type Error struct {
	Op   string
	Code uint32
}

func (e *Error) Error() string {
	name := map[uint32]string{
		0xfae94001: "HV_ERROR", 0xfae94002: "HV_BUSY", 0xfae94003: "HV_BAD_ARGUMENT",
		0xfae94004: "HV_ILLEGAL_GUEST_STATE", 0xfae94005: "HV_NO_RESOURCES", 0xfae94006: "HV_NO_DEVICE",
		0xfae94007: "HV_DENIED", 0xfae9400f: "HV_UNSUPPORTED",
	}[e.Code]
	if name == "" {
		name = fmt.Sprintf("%#x", e.Code)
	}
	return e.Op + ": " + name
}

const hvSuccess = 0

func check(op string, r uint32) error {
	if r != hvSuccess {
		return &Error{op, r}
	}
	return nil
}

// result makes the hv_return_t of a cfunc call an error.
func result(op string, r uintptr) error { return check(op, uint32(r)) }

// Memory flags for Map (hv_memory_flags_t); the same values as WHP's.
const (
	MapRead    = 1
	MapWrite   = 2
	MapExecute = 4
)

// Exit reasons (hv_exit_reason_t).
const (
	ExitCanceled  = 0
	ExitException = 1
	ExitVTimer    = 2
	ExitUnknown   = 3
)

// Reg names a register for GetRegs and SetRegs: general registers as
// hv_reg_t, system registers as hv_sys_reg_t with sysBit set.
type Reg uint32

const sysBit = 0x80000000

// sys names a system register by its encoding in MRS and MSR, which is how
// hv_sys_reg_t numbers them.
func sys(op0, op1, crn, crm, op2 Reg) Reg {
	return op0<<14 | op1<<11 | crn<<7 | crm<<3 | op2 | sysBit
}

const (
	X0   Reg = 0
	Pc   Reg = 31
	Fpcr Reg = 32
	Fpsr Reg = 33
	Cpsr Reg = 34
)

var (
	SpEl0      = sys(3, 0, 4, 1, 0)
	SpEl1      = sys(3, 4, 4, 1, 0)
	ElrEl1     = sys(3, 0, 4, 0, 1)
	SpsrEl1    = sys(3, 0, 4, 0, 0)
	EsrEl1     = sys(3, 0, 5, 2, 0)
	FarEl1     = sys(3, 0, 6, 0, 0)
	SctlrEl1   = sys(3, 0, 1, 0, 0)
	TcrEl1     = sys(3, 0, 2, 0, 2)
	MairEl1    = sys(3, 0, 10, 2, 0)
	CpacrEl1   = sys(3, 0, 1, 0, 2)
	Ttbr0El1   = sys(3, 0, 2, 0, 0)
	Ttbr1El1   = sys(3, 0, 2, 0, 1)
	VbarEl1    = sys(3, 0, 12, 0, 0)
	TpidrEl0   = sys(3, 3, 13, 0, 2)
	TpidrEl1   = sys(3, 0, 13, 0, 4)
	CntkctlEl1 = sys(3, 0, 14, 1, 0)
	// ID registers, read only.
	IdAa64Mmfr1El1 = sys(3, 0, 0, 7, 1)
)

// Xn returns the name of general register n (0-30).
func Xn(n int) Reg { return X0 + Reg(n) }

// MaxIPABits returns the widest guest physical address space a VM can have.
func MaxIPABits() int {
	var n uint32
	if load() != nil {
		return 36
	}
	if r, _ := vmConfigGetMaxIPA.Call(uintptr(unsafe.Pointer(&n))); uint32(r) != hvSuccess {
		return 36
	}
	return int(n)
}

// MaxVCPUs returns how many vCPUs a VM can have.
func MaxVCPUs() uint32 {
	var n uint32
	if load() != nil {
		return 0
	}
	if r, _ := vmGetMaxVCPUCount.Call(uintptr(unsafe.Pointer(&n))); uint32(r) != hvSuccess {
		return 0
	}
	return n
}

// createVM creates the process's VM; ipaBits 0 stands for the default.
func createVM(ipaBits int) error {
	if err := load(); err != nil {
		return err
	}
	cfg, _ := vmConfigCreate.Call()
	defer osRelease.Call(cfg)
	if ipaBits != 0 {
		r, _ := vmConfigSetIPASize.Call(cfg, uintptr(ipaBits))
		if err := result("hv_vm_config_set_ipa_size", r); err != nil {
			return err
		}
	}
	r, _ := vmCreate.Call(cfg)
	return result("hv_vm_create", r)
}

// ErrNotSigned is why a program without the hypervisor entitlement cannot
// create a VM.
var ErrNotSigned = errors.New("Hypervisor.framework is not available: the program must be signed with the com.apple.security.hypervisor entitlement (see tools/darwin)")

const hvDenied = 0xfae94007

var (
	vmMu    sync.Mutex
	vmLive  bool
	present = sync.OnceValue(func() error {
		// Creating a VM is the only reliable test: it fails without the
		// entitlement or on a machine without virtualization.
		vmMu.Lock()
		defer vmMu.Unlock()
		if vmLive {
			return nil
		}
		err := createVM(0)
		if err == nil {
			vmDestroy.Call()
			return nil
		}
		if e, ok := err.(*Error); ok && e.Code == hvDenied {
			return ErrNotSigned
		}
		// Virtual Macs, such as CI runners, usually cannot nest VMs.
		return fmt.Errorf("Hypervisor.framework cannot create a VM on this Mac (%w)", err)
	})
)

// Present reports whether this process can create a VM.
func Present() bool { return present() == nil }

// Unavailable says why this process cannot create a VM, or returns nil.
func Unavailable() error { return present() }

// VM is the process's virtual machine.
type VM struct{ closed bool }

// NewVM creates the VM with an ipaBits-wide guest physical address space.
// Only one may exist at a time.
func NewVM(ipaBits int) (*VM, error) {
	vmMu.Lock()
	defer vmMu.Unlock()
	if vmLive {
		return nil, &Error{"hv_vm_create", 0xfae94002}
	}
	if err := createVM(ipaBits); err != nil {
		return nil, err
	}
	vmLive = true
	return &VM{}, nil
}

// Close destroys the VM; its vCPUs must be destroyed already.
func (v *VM) Close() error {
	vmMu.Lock()
	defer vmMu.Unlock()
	if v.closed {
		return nil
	}
	// It fails while a thread still has a vCPU; the VM then stays.
	r, _ := vmDestroy.Call()
	if err := result("hv_vm_destroy", r); err != nil {
		return err
	}
	v.closed, vmLive = true, false
	return nil
}

// Map maps host memory [host, host+size) at guest physical address gpa. All
// three must be multiples of the host page size (16 KB).
func (v *VM) Map(host uintptr, gpa, size uint64, flags uint32) error {
	r, _ := vmMap.Call(host, uintptr(gpa), uintptr(size), uintptr(flags))
	return result("hv_vm_map", r)
}

// Unmap removes guest physical [gpa, gpa+size).
func (v *VM) Unmap(gpa, size uint64) error {
	r, _ := vmUnmap.Call(uintptr(gpa), uintptr(size))
	return result("hv_vm_unmap", r)
}

// exitInfo is hv_vcpu_exit_t, where the framework describes the last exit.
type exitInfo struct {
	reason   uint32
	syndrome uint64
	va, pa   uint64
}

// VCPU is a virtual processor, owned by the OS thread that created it.
type VCPU struct {
	id   uint64
	exit *exitInfo // the framework's memory
	s    *scratch
}

// scratch is what the call lists of a vCPU point to. It has no Go pointers,
// and comes from a pool because that puts it on the heap, where it does not
// move.
type scratch struct {
	q     [32][2]uint64 // first, to be aligned to 16 bytes
	regs  [maxBatch]uint64
	x     [9]uint64
	run   [10]call // hv_vcpu_run, then X0..X8 into x
	calls [maxBatch]call
	args  [2]uintptr
}

const maxBatch = 64

var scratches = sync.Pool{New: func() any { return new(scratch) }}

// NewVCPU creates a vCPU owned by the calling thread, which must be locked.
func NewVCPU() (*VCPU, error) {
	if err := load(); err != nil {
		return nil, err
	}
	var id uint64
	var exit *exitInfo
	r, _ := vcpuCreate.Call(uintptr(unsafe.Pointer(&id)), uintptr(unsafe.Pointer(&exit)), 0)
	if err := result("hv_vcpu_create", r); err != nil {
		return nil, err
	}
	s := scratches.Get().(*scratch)
	// A hypercall's arguments are always needed, so a run reads them too.
	s.run[0] = call{fn: vcpuRun.Addr(), a: [3]uintptr{uintptr(id)}}
	for i := range s.x {
		s.run[1+i] = call{fn: vcpuGetReg.Addr(), a: [3]uintptr{uintptr(id), uintptr(Xn(i)), uintptr(unsafe.Pointer(&s.x[i]))}}
	}
	return &VCPU{id: id, exit: exit, s: s}, nil
}

// ID returns the vCPU's identifier, for Exit.
func (c *VCPU) ID() uint64 { return c.id }

// Close destroys the vCPU. Call it from the owning thread.
func (c *VCPU) Close() error {
	r, _ := vcpuDestroy.Call(uintptr(c.id))
	scratches.Put(c.s)
	*c = VCPU{}
	return result("hv_vcpu_destroy", r)
}

func (c *VCPU) do(calls []call) uint32 { return do(calls, &c.s.args) }

// batch prepares the calls gen or, for system registers, sys for names.
func (c *VCPU) batch(names []Reg, gen, sys *cfunc.Func) []call {
	if len(names) > maxBatch {
		panic("hvf: too many registers")
	}
	calls := c.s.calls[:len(names)]
	genFn, sysFn := gen.Addr(), sys.Addr()
	for i, n := range names {
		fn := genFn
		if n&sysBit != 0 {
			fn, n = sysFn, n&^sysBit
		}
		calls[i].fn, calls[i].a[0], calls[i].a[1] = fn, uintptr(c.id), uintptr(n)
	}
	return calls
}

// GetRegs reads registers into vals.
func (c *VCPU) GetRegs(names []Reg, vals []uint64) error {
	if len(names) == 0 {
		return nil
	}
	calls := c.batch(names, vcpuGetReg, vcpuGetSysReg)
	for i := range calls {
		calls[i].a[2] = uintptr(unsafe.Pointer(&c.s.regs[i]))
	}
	if err := check("hv_vcpu_get_reg", c.do(calls)); err != nil {
		return err
	}
	copy(vals[:len(names)], c.s.regs[:])
	return nil
}

// SetRegs writes registers.
func (c *VCPU) SetRegs(names []Reg, vals []uint64) error {
	if len(names) == 0 {
		return nil
	}
	calls := c.batch(names, vcpuSetReg, vcpuSetSysReg)
	for i := range calls {
		calls[i].a[2] = uintptr(vals[i])
	}
	return check("hv_vcpu_set_reg", c.do(calls))
}

// GetQ reads Q0..Q31 (low, high halves).
func (c *VCPU) GetQ(q *[32][2]uint64) error {
	calls, fn := c.s.calls[:len(q)], vcpuGetSIMDReg.Addr()
	for i := range calls {
		calls[i].fn = fn
		calls[i].a = [3]uintptr{uintptr(c.id), uintptr(i), uintptr(unsafe.Pointer(&c.s.q[i]))}
	}
	if err := check("hv_vcpu_get_simd_fp_reg", c.do(calls)); err != nil {
		return err
	}
	*q = c.s.q
	return nil
}

// SetQ writes Q0..Q31.
func (c *VCPU) SetQ(q *[32][2]uint64) error {
	calls, fn := c.s.calls[:len(q)], vcpuSetSIMDReg.Addr()
	for i := range calls {
		calls[i] = call{fn: fn, a: [3]uintptr{uintptr(c.id), uintptr(i)}, v: q[i]}
	}
	return check("hv_vcpu_set_simd_fp_reg", c.do(calls))
}

// Exit describes why Run returned.
type Exit struct {
	Reason   uint32
	Syndrome uint64 // ESR_EL2 of an exception exit
	VA, PA   uint64
	X        [9]uint64 // X0..X8 at an exception exit
}

// Run runs the vCPU until it exits.
func (c *VCPU) Run(e *Exit) error {
	if err := check("hv_vcpu_run", c.do(c.s.run[:])); err != nil {
		return err
	}
	e.Reason = c.exit.reason
	if e.Reason == ExitException {
		e.Syndrome, e.VA, e.PA = c.exit.syndrome, c.exit.va, c.exit.pa
		e.X = c.s.x
	}
	return nil
}

// VTimerOffset returns the offset of the guest's counter: guest CNTVCT =
// host CNTVCT - offset.
func (c *VCPU) VTimerOffset() (uint64, error) {
	var off uint64
	r, _ := vcpuGetVTimerOffset.Call(uintptr(c.id), uintptr(unsafe.Pointer(&off)))
	return off, result("hv_vcpu_get_vtimer_offset", r)
}

// SetPendingIRQ makes an IRQ pending for the vCPU (or not): the guest takes
// it when it unmasks IRQs.
func (c *VCPU) SetPendingIRQ(pending bool) error {
	p := uintptr(0)
	if pending {
		p = 1
	}
	r, _ := vcpuSetPendingIntr.Call(uintptr(c.id), 0, p) // HV_INTERRUPT_TYPE_IRQ
	return result("hv_vcpu_set_pending_interrupt", r)
}

// Exit makes the vCPU with the given ID leave the guest (Run returns
// ExitCanceled). Any thread may call it.
func ExitVCPU(id uint64) error {
	r, _ := vcpusExit.Call(uintptr(unsafe.Pointer(&id)), 1)
	return result("hv_vcpus_exit", r)
}

// ContinuousTime and AbsoluteTime are the host's counters, in counter ticks:
// mach_continuous_time includes the time the host slept,
// mach_absolute_time (CNTVCT_EL0 in host processes) does not.
func ContinuousTime() uint64 { r, _ := machContinuousTime.Call(); return uint64(r) }
func AbsoluteTime() uint64   { r, _ := machAbsoluteTime.Call(); return uint64(r) }
