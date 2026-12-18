//go:build darwin && arm64

package mach_test

import (
	"encoding/binary"
	"testing"

	"github.com/shibukawa/bacon/internal/mach"
	"github.com/shibukawa/bacon/internal/mach/machtest"
)

// TestStub runs a few instructions in a stub: they take a breakpoint,
// which comes back as an exception, and continue after the reply.
func TestStub(t *testing.T) {
	s, err := mach.StartStub(machtest.Stub(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Kill()
	const size = 16384
	entry, err := mach.NewMemoryEntry(size)
	if err != nil {
		t.Fatal(err)
	}
	defer mach.Deallocate(entry)
	mem, err := mach.MapLocal(entry, 0, size)
	if err != nil {
		t.Fatal(err)
	}
	defer mach.UnmapLocal(mem)
	code := []uint32{
		0xD2800540, // mov x0, #42
		0xD4200020, // brk #1
		0x91000400, // add x0, x0, #1
		0xD4200040, // brk #2
	}
	for i, w := range code {
		binary.LittleEndian.PutUint32(mem[4*i:], w)
	}
	const va = 0x200000000000
	if _, err := mach.Map(s.Task, va, size, mach.Fixed|mach.Overwrite, entry, 0, mach.ProtRead|mach.ProtExec, mach.ProtAll); err != nil {
		t.Fatal(err)
	}
	port, err := mach.NewReceivePort()
	if err != nil {
		t.Fatal(err)
	}
	defer mach.DestroyPort(port)
	if err := mach.SetTaskExceptionPorts(s.Task, mach.MaskBreakpoint|mach.MaskBadAccess|mach.MaskBadInstruction,
		port, mach.BehaviorState|mach.CodesBit, mach.FlavorThread); err != nil {
		t.Fatal(err)
	}
	th, err := mach.CreateThread(s.Task, &mach.ThreadState{PC: va})
	if err != nil {
		t.Fatal(err)
	}
	defer mach.Deallocate(th)
	var e mach.Exception
	if _, err := e.Receive(port, 5000); err != nil {
		t.Fatal(err)
	}
	if e.Type != mach.ExcBreakpoint || e.State.PC != va+4 || e.State.X[0] != 42 {
		t.Fatalf("first exception: type %d pc %#x x0 %d", e.Type, e.State.PC, e.State.X[0])
	}
	e.State.PC += 4
	e.State.X[0] = 100
	if err := e.Reply(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Receive(port, 5000); err != nil {
		t.Fatal(err)
	}
	if e.State.PC != va+12 || e.State.X[0] != 101 {
		t.Fatalf("second exception: pc %#x x0 %d", e.State.PC, e.State.X[0])
	}
}
