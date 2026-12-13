//go:build darwin && arm64

// Package hvf binds Apple's Hypervisor.framework on arm64.
//
// The framework allows one VM per process, and a vCPU belongs to the thread
// that created it: every call on it except ExitVCPU must come from that thread,
// so callers lock their goroutine to its OS thread for the vCPU's lifetime.
// The process must be signed with the com.apple.security.hypervisor
// entitlement (see tools/darwin).
package hvf

/*
#cgo LDFLAGS: -framework Hypervisor
#include <Hypervisor/Hypervisor.h>
#include <stdlib.h>
#include <string.h>
#include <mach/mach_time.h>

// Register names with this bit are system registers (hv_sys_reg_t).
#define TCT_SYS 0x80000000u

static hv_return_t tct_get_regs(hv_vcpu_t v, const uint32_t *names, uint64_t *vals, int n) {
	for (int i = 0; i < n; i++) {
		uint32_t k = names[i];
		hv_return_t r = (k & TCT_SYS) ? hv_vcpu_get_sys_reg(v, (hv_sys_reg_t)(k & 0xffff), &vals[i])
		                              : hv_vcpu_get_reg(v, (hv_reg_t)k, &vals[i]);
		if (r != HV_SUCCESS) return r;
	}
	return HV_SUCCESS;
}

static hv_return_t tct_set_regs(hv_vcpu_t v, const uint32_t *names, const uint64_t *vals, int n) {
	for (int i = 0; i < n; i++) {
		uint32_t k = names[i];
		hv_return_t r = (k & TCT_SYS) ? hv_vcpu_set_sys_reg(v, (hv_sys_reg_t)(k & 0xffff), vals[i])
		                              : hv_vcpu_set_reg(v, (hv_reg_t)k, vals[i]);
		if (r != HV_SUCCESS) return r;
	}
	return HV_SUCCESS;
}

// The SIMD registers are vector types, which Go cannot pass.
static hv_return_t tct_get_q(hv_vcpu_t v, void *out) {
	for (int i = 0; i < 32; i++) {
		hv_simd_fp_uchar16_t x;
		hv_return_t r = hv_vcpu_get_simd_fp_reg(v, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), &x);
		if (r != HV_SUCCESS) return r;
		memcpy((char *)out + 16 * i, &x, 16);
	}
	return HV_SUCCESS;
}

static hv_return_t tct_set_q(hv_vcpu_t v, const void *in) {
	for (int i = 0; i < 32; i++) {
		hv_simd_fp_uchar16_t x;
		memcpy(&x, (const char *)in + 16 * i, 16);
		hv_return_t r = hv_vcpu_set_simd_fp_reg(v, (hv_simd_fp_reg_t)(HV_SIMD_FP_REG_Q0 + i), x);
		if (r != HV_SUCCESS) return r;
	}
	return HV_SUCCESS;
}

// tct_exit is what Run reports. For an exception it also holds X0..X8,
// read in the same call because a hypercall's arguments are always needed.
typedef struct {
	uint32_t reason;
	uint64_t syndrome, va, pa;
	uint64_t x[9];
} tct_exit;

static hv_return_t tct_run(hv_vcpu_t v, const hv_vcpu_exit_t *e, tct_exit *out) {
	hv_return_t r = hv_vcpu_run(v);
	if (r != HV_SUCCESS) return r;
	out->reason = e->reason;
	if (e->reason == HV_EXIT_REASON_EXCEPTION) {
		out->syndrome = e->exception.syndrome;
		out->va = e->exception.virtual_address;
		out->pa = e->exception.physical_address;
		for (int i = 0; i < 9; i++) {
			r = hv_vcpu_get_reg(v, (hv_reg_t)(HV_REG_X0 + i), &out->x[i]);
			if (r != HV_SUCCESS) return r;
		}
	}
	return HV_SUCCESS;
}

// tct_map takes the host address as an integer: it is not Go memory.
static hv_return_t tct_map(uintptr_t addr, hv_ipa_t ipa, size_t size, hv_memory_flags_t flags) {
	return hv_vm_map((void *)addr, ipa, size, flags);
}

static hv_return_t tct_vm_create(uint32_t ipa) {
	hv_vm_config_t c = hv_vm_config_create();
	hv_return_t r = HV_SUCCESS;
	if (ipa) r = hv_vm_config_set_ipa_size(c, ipa);
	if (r == HV_SUCCESS) r = hv_vm_create(c);
	os_release(c);
	return r;
}
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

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

func check(op string, r C.hv_return_t) error {
	if r != C.HV_SUCCESS {
		return &Error{op, uint32(r)}
	}
	return nil
}

// Memory flags for Map; the same values as WHP's.
const (
	MapRead    = C.HV_MEMORY_READ
	MapWrite   = C.HV_MEMORY_WRITE
	MapExecute = C.HV_MEMORY_EXEC
)

// Exit reasons.
const (
	ExitCanceled  = C.HV_EXIT_REASON_CANCELED
	ExitException = C.HV_EXIT_REASON_EXCEPTION
	ExitVTimer    = C.HV_EXIT_REASON_VTIMER_ACTIVATED
	ExitUnknown   = C.HV_EXIT_REASON_UNKNOWN
)

// Reg names a register for GetRegs and SetRegs: general registers as
// hv_reg_t, system registers as hv_sys_reg_t with sysBit set.
type Reg uint32

const sysBit = 0x80000000

func sys(r C.hv_sys_reg_t) Reg { return Reg(r) | sysBit }

var (
	X0   = Reg(C.HV_REG_X0)
	Pc   = Reg(C.HV_REG_PC)
	Cpsr = Reg(C.HV_REG_CPSR)
	Fpcr = Reg(C.HV_REG_FPCR)
	Fpsr = Reg(C.HV_REG_FPSR)

	SpEl0      = sys(C.HV_SYS_REG_SP_EL0)
	SpEl1      = sys(C.HV_SYS_REG_SP_EL1)
	ElrEl1     = sys(C.HV_SYS_REG_ELR_EL1)
	SpsrEl1    = sys(C.HV_SYS_REG_SPSR_EL1)
	EsrEl1     = sys(C.HV_SYS_REG_ESR_EL1)
	FarEl1     = sys(C.HV_SYS_REG_FAR_EL1)
	SctlrEl1   = sys(C.HV_SYS_REG_SCTLR_EL1)
	TcrEl1     = sys(C.HV_SYS_REG_TCR_EL1)
	MairEl1    = sys(C.HV_SYS_REG_MAIR_EL1)
	CpacrEl1   = sys(C.HV_SYS_REG_CPACR_EL1)
	Ttbr0El1   = sys(C.HV_SYS_REG_TTBR0_EL1)
	Ttbr1El1   = sys(C.HV_SYS_REG_TTBR1_EL1)
	VbarEl1    = sys(C.HV_SYS_REG_VBAR_EL1)
	TpidrEl0   = sys(C.HV_SYS_REG_TPIDR_EL0)
	TpidrEl1   = sys(C.HV_SYS_REG_TPIDR_EL1)
	CntkctlEl1 = sys(C.HV_SYS_REG_CNTKCTL_EL1)
)

// Xn returns the name of general register n (0-30).
func Xn(n int) Reg { return X0 + Reg(n) }

// MaxIPABits returns the widest guest physical address space a VM can have.
func MaxIPABits() int {
	var n C.uint32_t
	if C.hv_vm_config_get_max_ipa_size(&n) != C.HV_SUCCESS {
		return 36
	}
	return int(n)
}

// MaxVCPUs returns how many vCPUs a VM can have.
func MaxVCPUs() uint32 {
	var n C.uint32_t
	if C.hv_vm_get_max_vcpu_count(&n) != C.HV_SUCCESS {
		return 0
	}
	return uint32(n)
}

var (
	vmMu    sync.Mutex
	vmLive  bool
	present = sync.OnceValue(func() bool {
		// Creating a VM is the only reliable test: it fails without the
		// entitlement or on a machine without virtualization.
		vmMu.Lock()
		defer vmMu.Unlock()
		if vmLive {
			return true
		}
		if C.tct_vm_create(0) != C.HV_SUCCESS {
			return false
		}
		C.hv_vm_destroy()
		return true
	})
)

// Present reports whether this process can create a VM.
func Present() bool { return present() }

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
	if err := check("hv_vm_create", C.tct_vm_create(C.uint32_t(ipaBits))); err != nil {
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
	if err := check("hv_vm_destroy", C.hv_vm_destroy()); err != nil {
		return err
	}
	v.closed, vmLive = true, false
	return nil
}

// Map maps host memory [host, host+size) at guest physical address gpa. All
// three must be multiples of the host page size (16 KB).
func (v *VM) Map(host uintptr, gpa, size uint64, flags uint32) error {
	return check("hv_vm_map", C.tct_map(C.uintptr_t(host), C.hv_ipa_t(gpa), C.size_t(size), C.hv_memory_flags_t(flags)))
}

// Unmap removes guest physical [gpa, gpa+size).
func (v *VM) Unmap(gpa, size uint64) error {
	return check("hv_vm_unmap", C.hv_vm_unmap(C.hv_ipa_t(gpa), C.size_t(size)))
}

// VCPU is a virtual processor, owned by the OS thread that created it.
type VCPU struct {
	id   C.hv_vcpu_t
	exit *C.hv_vcpu_exit_t
	out  *C.tct_exit // C memory: cgo forbids passing Go pointers kept by C
	regs *C.uint64_t // scratch for register batches (64 entries)
	nms  *C.uint32_t
	q    unsafe.Pointer // 512 bytes for the SIMD registers
}

// NewVCPU creates a vCPU owned by the calling thread, which must be locked.
func NewVCPU() (*VCPU, error) {
	c := &VCPU{}
	if err := check("hv_vcpu_create", C.hv_vcpu_create(&c.id, &c.exit, nil)); err != nil {
		return nil, err
	}
	c.out = (*C.tct_exit)(C.calloc(1, C.size_t(unsafe.Sizeof(C.tct_exit{}))))
	c.regs = (*C.uint64_t)(C.calloc(64, 8))
	c.nms = (*C.uint32_t)(C.calloc(64, 4))
	c.q = C.calloc(32, 16)
	return c, nil
}

// ID returns the vCPU's identifier, for Exit.
func (c *VCPU) ID() uint64 { return uint64(c.id) }

// Close destroys the vCPU. Call it from the owning thread.
func (c *VCPU) Close() error {
	err := check("hv_vcpu_destroy", C.hv_vcpu_destroy(c.id))
	C.free(unsafe.Pointer(c.out))
	C.free(unsafe.Pointer(c.regs))
	C.free(unsafe.Pointer(c.nms))
	C.free(c.q)
	*c = VCPU{}
	return err
}

func (c *VCPU) batch(names []Reg) (*[64]C.uint32_t, *[64]C.uint64_t) {
	if len(names) > 64 {
		panic("hvf: too many registers")
	}
	nms := (*[64]C.uint32_t)(unsafe.Pointer(c.nms))
	for i, n := range names {
		nms[i] = C.uint32_t(n)
	}
	return nms, (*[64]C.uint64_t)(unsafe.Pointer(c.regs))
}

// GetRegs reads registers into vals.
func (c *VCPU) GetRegs(names []Reg, vals []uint64) error {
	_, v := c.batch(names)
	if err := check("hv_vcpu_get_reg", C.tct_get_regs(c.id, c.nms, c.regs, C.int(len(names)))); err != nil {
		return err
	}
	for i := range names {
		vals[i] = uint64(v[i])
	}
	return nil
}

// SetRegs writes registers.
func (c *VCPU) SetRegs(names []Reg, vals []uint64) error {
	_, v := c.batch(names)
	for i := range names {
		v[i] = C.uint64_t(vals[i])
	}
	return check("hv_vcpu_set_reg", C.tct_set_regs(c.id, c.nms, c.regs, C.int(len(names))))
}

// GetQ reads Q0..Q31 (low, high halves).
func (c *VCPU) GetQ(q *[32][2]uint64) error {
	if err := check("hv_vcpu_get_simd_fp_reg", C.tct_get_q(c.id, c.q)); err != nil {
		return err
	}
	*q = *(*[32][2]uint64)(c.q)
	return nil
}

// SetQ writes Q0..Q31.
func (c *VCPU) SetQ(q *[32][2]uint64) error {
	*(*[32][2]uint64)(c.q) = *q
	return check("hv_vcpu_set_simd_fp_reg", C.tct_set_q(c.id, c.q))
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
	if err := check("hv_vcpu_run", C.tct_run(c.id, c.exit, c.out)); err != nil {
		return err
	}
	o := c.out
	e.Reason = uint32(o.reason)
	if e.Reason == ExitException {
		e.Syndrome, e.VA, e.PA = uint64(o.syndrome), uint64(o.va), uint64(o.pa)
		for i := range e.X {
			e.X[i] = uint64(o.x[i])
		}
	}
	return nil
}

// VTimerOffset returns the offset of the guest's counter: guest CNTVCT =
// host CNTVCT - offset.
func (c *VCPU) VTimerOffset() (uint64, error) {
	var off C.uint64_t
	err := check("hv_vcpu_get_vtimer_offset", C.hv_vcpu_get_vtimer_offset(c.id, &off))
	return uint64(off), err
}

// Exit makes the vCPU with the given ID leave the guest (Run returns
// ExitCanceled). Any thread may call it.
func ExitVCPU(id uint64) error {
	v := C.hv_vcpu_t(id)
	return check("hv_vcpus_exit", C.hv_vcpus_exit(&v, 1))
}

// ContinuousTime and AbsoluteTime are the host's counters, in counter ticks:
// mach_continuous_time includes the time the host slept,
// mach_absolute_time (CNTVCT_EL0 in host processes) does not.
func ContinuousTime() uint64 { return uint64(C.mach_continuous_time()) }
func AbsoluteTime() uint64   { return uint64(C.mach_absolute_time()) }
