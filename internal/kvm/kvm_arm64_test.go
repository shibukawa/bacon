//go:build linux

package kvm

import (
	"encoding/binary"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/shibukawa/bacon/internal/arm64"
)

// TestRegs writes and reads back registers of each kind (the encodings of
// their IDs), on vCPUs created after another one ran.
func TestRegs(t *testing.T) {
	if err := Open(); err != nil {
		t.Skip(err)
	}
	vm, err := NewVM(IPABits())
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	for id := uint32(0); id < 3; id++ {
		c, err := vm.NewVCPU(id)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		for _, r := range []struct {
			reg Reg
			val uint64
		}{{X(0), 0x1234}, {X(30), 0x5678}, {SP, 0x7000}, {PC, 0x1000}, {SpEl1, 0x8000}, {ElrEl1, 0x2000}, {SpsrEl1, 0x3C5},
			{FPCR, 0x0300_0000}, {FPSR, 0x8000_0000}, {TpidrEl0, 0xABCD}, {VbarEl1, 0xFFFF_FFFF_FFE0_0000}, {MairEl1, 0xFF}} {
			if err := c.SetReg(r.reg, r.val); err != nil {
				t.Fatal(err)
			}
			if got, err := c.GetReg(r.reg); err != nil || got != r.val {
				t.Errorf("register %#x: %#x, %v; want %#x", uint64(r.reg), got, err, r.val)
			}
		}
		q := [2]uint64{0x0102030405060708, 0x1112131415161718}
		if err := c.SetReg128(V(31), q); err != nil {
			t.Fatal(err)
		}
		if got, err := c.GetReg128(V(31)); err != nil || got != q {
			t.Errorf("V31: %x, %v", got, err)
		}
		// A run that returns at once makes the vCPU one that has run.
		c.RequestExit()
		if _, err := c.Run(); err == nil {
			t.Error("Run with immediate exit succeeded")
		}
		c.ClearExit()
	}
}

// TestCounter compares the guest's virtual counter as code at EL1 reads it
// with what KVM_GET_ONE_REG says, and with the host's.
func TestCounter(t *testing.T) {
	if err := Open(); err != nil {
		t.Skip(err)
	}
	vm, err := NewVM(IPABits())
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	mem, err := unix.Mmap(-1, 0, 1<<16, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(mem)
	// mrs x0, cntvct_el0; movz x1, #0x1000, lsl #16; str x0, [x1]; b .-12
	for i, w := range []uint32{0xD53BE040, 0xD2A20001, 0xF9000020, 0x17FFFFFD} {
		binary.LittleEndian.PutUint32(mem[0x1000+4*i:], w)
	}
	if err := vm.SetMemory(0, 0, 0, uint64(len(mem)), uintptr(unsafe.Pointer(&mem[0]))); err != nil {
		t.Fatal(err)
	}
	c, err := vm.NewVCPU(0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetReg(PC, 0x1000); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		h0 := arm64.HostCounter()
		r, err := c.Run()
		h1 := arm64.HostCounter()
		if err != nil || r != ExitMMIO {
			t.Fatalf("run: %d %v", r, err)
		}
		gpa, write, _ := c.MMIO()
		g := binary.LittleEndian.Uint64(unsafe.Slice((*byte)(unsafe.Add(c.run, offExit+8)), 8))
		one, err := c.GetReg(CntvctEl0)
		h2 := arm64.HostCounter()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("gpa=%#x write=%v: host-guest in [%d, %d] (guest's read), [%d, %d] (one reg) ticks at %d Hz",
			gpa, write, int64(h0-g), int64(h1-g), int64(h1-one), int64(h2-one), arm64.CounterFreq())
	}
}
