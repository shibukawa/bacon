//go:build darwin && arm64

package hvf

import (
	"encoding/binary"
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

// The benchmarks only use the exported API, so that this file also runs in
// older versions of the package. They need the entitlement:
//
//	go test -exec "$PWD/tools/darwin/hvexec" -run '^$' -bench . ./internal/hvf

func benchVCPU(b *testing.B) *VCPU {
	if !Present() {
		b.Skip("Hypervisor.framework unavailable")
	}
	runtime.LockOSThread()
	b.Cleanup(runtime.UnlockOSThread)
	vm, err := NewVM(MaxIPABits())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { vm.Close() })
	mem, err := syscall.Mmap(-1, 0, 16384, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		b.Fatal(err)
	}
	const gpa = 0x4000_0000
	binary.LittleEndian.PutUint32(mem[0:], 0xD4000002) // hvc #0
	binary.LittleEndian.PutUint32(mem[4:], 0x17FFFFFF) // b .-4
	if err := vm.Map(uintptr(unsafe.Pointer(&mem[0])), gpa, 16384, MapRead|MapWrite|MapExecute); err != nil {
		b.Fatal(err)
	}
	c, err := NewVCPU()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { c.Close() })
	if err := c.SetRegs([]Reg{Pc, Cpsr}, []uint64{gpa, 0x3C5}); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	return c
}

// BenchmarkRun is the cost of a VM exit: a guest that only makes hypercalls.
func BenchmarkRun(b *testing.B) {
	c := benchVCPU(b)
	var e Exit
	for b.Loop() {
		if err := c.Run(&e); err != nil || e.Reason != ExitException {
			b.Fatal(err, e)
		}
	}
}

func BenchmarkRegs(b *testing.B) {
	names := make([]Reg, 31, 34)
	for i := range names {
		names[i] = Xn(i)
	}
	names = append(names, SpEl0, ElrEl1, SpsrEl1)
	vals := make([]uint64, len(names))
	var q [32][2]uint64
	for _, v := range []struct {
		name string
		f    func(c *VCPU) error
	}{
		{"Get1", func(c *VCPU) error { return c.GetRegs(names[:1], vals) }},
		{"Get34", func(c *VCPU) error { return c.GetRegs(names, vals) }},
		{"Set34", func(c *VCPU) error { return c.SetRegs(names, vals) }},
		{"GetQ", func(c *VCPU) error { return c.GetQ(&q) }},
		{"SetQ", func(c *VCPU) error { return c.SetQ(&q) }},
	} {
		b.Run(v.name, func(b *testing.B) {
			c := benchVCPU(b) // here, because a sub-benchmark has its own thread
			for b.Loop() {
				if err := v.f(c); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkAbsoluteTime(b *testing.B) {
	for b.Loop() {
		AbsoluteTime()
	}
}
