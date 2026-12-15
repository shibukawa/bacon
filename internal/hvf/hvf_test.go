//go:build darwin && arm64

package hvf

import (
	"encoding/binary"
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func need(t *testing.T) {
	if err := Unavailable(); err == ErrNotSigned {
		t.Skip("Hypervisor.framework unavailable: use go test -exec tools/darwin/hvexec")
	} else if err != nil {
		t.Skip(err)
	}
}

// TestHypercallPC checks what the vm package relies on: an hvc from EL1
// exits with EC 0x16 and its immediate, and PC already points after it.
func TestHypercallPC(t *testing.T) {
	need(t)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t.Logf("max IPA %d bits, max %d vCPUs", MaxIPABits(), MaxVCPUs())
	vm, err := NewVM(MaxIPABits())
	if err != nil {
		t.Fatal(err)
	}
	defer vm.Close()
	mem, err := syscall.Mmap(-1, 0, 16384, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	const gpa = 0x4000_0000
	binary.LittleEndian.PutUint32(mem[0:], 0xD4000102) // hvc #8
	binary.LittleEndian.PutUint32(mem[4:], 0xD4000122) // hvc #9
	binary.LittleEndian.PutUint32(mem[8:], 0x14000000) // b .
	if err := vm.Map(uintptr(unsafe.Pointer(&mem[0])), gpa, 16384, MapRead|MapWrite|MapExecute); err != nil {
		t.Fatal(err)
	}
	c, err := NewVCPU()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewVCPU(); err == nil {
		t.Fatal("a second vCPU on the same thread")
	}
	if err := c.SetRegs([]Reg{Pc, Cpsr, Xn(3)}, []uint64{gpa, 0x3C5, 77}); err != nil {
		t.Fatal(err)
	}
	for i, imm := range []uint64{8, 9} {
		var e Exit
		if err := c.Run(&e); err != nil {
			t.Fatal(err)
		}
		var pc [1]uint64
		c.GetRegs([]Reg{Pc}, pc[:])
		t.Logf("exit reason=%d esr=%#x pc=%#x x3=%d", e.Reason, e.Syndrome, pc[0], e.X[3])
		if e.Reason != ExitException || e.Syndrome>>26 != 0x16 || e.Syndrome&0xFFFF != imm || e.X[3] != 77 {
			t.Fatalf("exit %d: %+v", i, e)
		}
		if want := uint64(gpa + 4*(i+1)); pc[0] != want {
			t.Fatalf("pc %#x, want %#x", pc[0], want)
		}
	}
	// Now spinning at "b .": cancel it from another thread.
	id := c.ID()
	go func() { time.Sleep(10 * time.Millisecond); ExitVCPU(id) }()
	var e Exit
	if err := c.Run(&e); err != nil {
		t.Fatal(err)
	}
	if e.Reason != ExitCanceled {
		t.Fatalf("reason %d, want canceled", e.Reason)
	}
	// A cancel before Run: does it stick?
	ExitVCPU(id)
	done := make(chan uint32, 1)
	go func() { time.Sleep(200 * time.Millisecond); ExitVCPU(id) }()
	start := time.Now()
	c.Run(&e)
	done <- e.Reason
	t.Logf("run after early cancel returned after %v (reason %d)", time.Since(start), e.Reason)

	var q [32][2]uint64
	q[5] = [2]uint64{0x1122, 0x3344}
	if err := c.SetQ(&q); err != nil {
		t.Fatal(err)
	}
	var q2 [32][2]uint64
	if err := c.GetQ(&q2); err != nil || q2[5] != q[5] {
		t.Fatalf("q5 %#x %v", q2[5], err)
	}
	off, err := c.VTimerOffset()
	t.Logf("vtimer offset %#x %v", off, err)

	c.Close()
	start = time.Now()
	for range 100 {
		v, err := NewVCPU()
		if err != nil {
			t.Fatal(err)
		}
		v.Close()
	}
	t.Logf("vCPU create+destroy: %v", time.Since(start)/100)
}
