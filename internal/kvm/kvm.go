//go:build linux && amd64

// Package kvm wraps the parts of the Linux KVM API (/dev/kvm) that bacon
// needs: a VM with memory slots and vCPUs that run until an exit. Only
// x86-64 is done so far; arm64 lacks synchronized registers and would
// need another way to read them at exits.
package kvm

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ioctl numbers (linux/kvm.h).
const (
	getAPIVersion       = 0xAE00
	createVM            = 0xAE01
	checkExtension      = 0xAE03
	getVCPUMmapSize     = 0xAE04
	createVCPU          = 0xAE41
	setUserMemoryRegion = 0x4020AE46
	run                 = 0xAE80
)

// Capabilities (KVM_CHECK_EXTENSION).
const (
	CapNrMemslots    = 10
	CapMaxVCPUs      = 66
	CapSyncRegs      = 74
	CapReadonlyMem   = 81
	CapImmediateExit = 136
)

// Exit reasons.
const (
	ExitException     = 1
	ExitIO            = 2
	ExitHLT           = 5
	ExitIRQWindowOpen = 7
	ExitMMIO          = 6
	ExitShutdown      = 8
	ExitFailEntry     = 9
	ExitIntr          = 10
	ExitInternalError = 17
	ExitMemoryFault   = 39
)

// MemReadonly makes a memory slot read-only for the guest.
const MemReadonly = 2

const path = "/dev/kvm"

func ioctl(fd int, req, arg uintptr) (uintptr, error) {
	r, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, arg)
	if e != 0 {
		return r, e
	}
	return r, nil
}

var sys = sync.OnceValues(func() (int, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if v, err := ioctl(fd, getAPIVersion, 0); err != nil || v != 12 {
		unix.Close(fd)
		return -1, fmt.Errorf("kvm: unsupported API version %d", v)
	}
	return fd, nil
})

// Open reports why /dev/kvm cannot be used, if it cannot.
func Open() error {
	_, err := sys()
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("/dev/kvm does not exist: KVM is not enabled (virtualization off in the firmware, or no kvm module)")
	}
	if errors.Is(err, os.ErrPermission) {
		return errors.New("no permission to open /dev/kvm: add the user to the kvm group (sudo usermod -aG kvm $USER, then log in again)")
	}
	return err
}

// Present reports whether KVM can be used.
func Present() bool { return Open() == nil }

// Check returns the value of capability c on the system (0: absent).
func Check(c uintptr) int {
	fd, err := sys()
	if err != nil {
		return 0
	}
	r, err := ioctl(fd, checkExtension, c)
	if err != nil {
		return 0
	}
	return int(r)
}

// VM is one virtual machine.
type VM struct {
	fd       int
	mmapSize int
}

// NewVM creates a VM.
func NewVM() (*VM, error) {
	s, err := sys()
	if err != nil {
		return nil, Open()
	}
	for _, c := range []struct {
		cap  uintptr
		name string
	}{{CapSyncRegs, "synchronized registers"}, {CapImmediateExit, "immediate exit"}, {CapReadonlyMem, "read-only memory"}} {
		if Check(c.cap) == 0 {
			return nil, fmt.Errorf("kvm: the kernel lacks %s (KVM_CAP %d)", c.name, c.cap)
		}
	}
	var fd uintptr
	for {
		fd, err = ioctl(s, createVM, 0)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("kvm: create VM: %w", err)
	}
	size, err := ioctl(s, getVCPUMmapSize, 0)
	if err != nil {
		unix.Close(int(fd))
		return nil, fmt.Errorf("kvm: vCPU mmap size: %w", err)
	}
	unix.CloseOnExec(int(fd))
	return &VM{fd: int(fd), mmapSize: int(size)}, nil
}

// Close destroys the VM (once its vCPUs are closed).
func (vm *VM) Close() { unix.Close(vm.fd) }

func (vm *VM) ioctl(req uintptr, arg unsafe.Pointer) error {
	_, err := ioctl(vm.fd, req, uintptr(arg))
	return err
}

type memoryRegion struct {
	slot, flags         uint32
	gpa, size, userAddr uint64
}

// SetMemory maps size bytes of host memory at host into the guest at gpa as
// slot; size 0 deletes the slot.
func (vm *VM) SetMemory(slot uint32, flags uint32, gpa, size uint64, host uintptr) error {
	r := memoryRegion{slot: slot, flags: flags, gpa: gpa, size: size, userAddr: uint64(host)}
	if err := vm.ioctl(setUserMemoryRegion, unsafe.Pointer(&r)); err != nil {
		return fmt.Errorf("kvm: memory slot %d (%#x+%#x): %w", slot, gpa, size, err)
	}
	return nil
}

// VCPU is one virtual processor. Its shared run structure has the exit
// information and, synchronized at each exit and entry, the registers.
type VCPU struct {
	fd  int
	run unsafe.Pointer // struct kvm_run
	vm  *VM
}

// NewVCPU creates vCPU id.
func (vm *VM) NewVCPU(id uint32) (*VCPU, error) {
	fd, err := ioctl(vm.fd, createVCPU, uintptr(id))
	if err != nil {
		return nil, fmt.Errorf("kvm: create vCPU %d: %w", id, err)
	}
	unix.CloseOnExec(int(fd))
	b, err := unix.Mmap(int(fd), 0, vm.mmapSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		unix.Close(int(fd))
		return nil, fmt.Errorf("kvm: map vCPU %d: %w", id, err)
	}
	c := &VCPU{fd: int(fd), run: unsafe.Pointer(&b[0]), vm: vm}
	*c.field32(offValidRegs) = syncRegs
	return c, nil
}

// Close destroys the vCPU.
func (c *VCPU) Close() {
	unix.Munmap(unsafe.Slice((*byte)(c.run), c.vm.mmapSize))
	unix.Close(c.fd)
}

func (c *VCPU) ioctl(req uintptr, arg unsafe.Pointer) error {
	_, err := ioctl(c.fd, req, uintptr(arg))
	return err
}

func (c *VCPU) field32(off uintptr) *uint32 { return (*uint32)(unsafe.Add(c.run, off)) }
func (c *VCPU) field64(off uintptr) *uint64 { return (*uint64)(unsafe.Add(c.run, off)) }

// Offsets in struct kvm_run.
const (
	offImmediateExit = 0 // u8 at 1, after request_interrupt_window; the word at 0 is changed atomically
	offExitReason    = 8
	offExit          = 32 // union of the exit details
	offValidRegs     = 288
	offDirtyRegs     = 296
	offSyncRegs      = 304
)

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

// RequestExit makes the current or next Run return EINTR soon; may be
// called from any thread. Only Run's EINTR shows that it took effect, and
// ClearExit must follow.
func (c *VCPU) RequestExit() {
	atomic.OrUint32(c.field32(offImmediateExit), 1<<8)
}

// ClearExit undoes RequestExit; it reports whether there was a request.
func (c *VCPU) ClearExit() bool {
	return atomic.AndUint32(c.field32(offImmediateExit), ^uint32(0xFF00))&0xFF00 != 0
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

// ExitData returns the first n bytes of the exit details.
func (c *VCPU) ExitData(n int) []byte { return unsafe.Slice((*byte)(unsafe.Add(c.run, offExit)), n) }
