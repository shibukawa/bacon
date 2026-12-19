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

// TestStubSandboxed has a thread of the stub open a file with a macOS
// system call, as guest code could by jumping into libSystem: the stub's
// sandbox refuses (EPERM).
func TestStubSandboxed(t *testing.T) {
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
		0x10000100, // adr x0, path (+32)
		0xD2800001, // mov x1, #0 (O_RDONLY)
		0xD28000B0, // mov x16, #5 (open)
		0xD4001001, // svc #0x80
		0xD4200020, // brk #1
	}
	for i, w := range code {
		binary.LittleEndian.PutUint32(mem[4*i:], w)
	}
	copy(mem[32:], "/etc/hosts\x00")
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
	const carry = 1 << 29 // a macOS system call failed
	if e.Type != mach.ExcBreakpoint || e.State.CPSR&carry == 0 || e.State.X[0] != 1 {
		t.Fatalf("open in the stub: type %d, x0 %d, carry %v; want EPERM (1)", e.Type, e.State.X[0], e.State.CPSR&carry != 0)
	}
}
