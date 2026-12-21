//go:build darwin && arm64

package mach

import (
	"encoding/binary"
	"testing"

	"github.com/shibukawa/bacon/internal/mach/machtest"
)

// TestTerminateTakesTheRight: thread_terminate moves the thread's send
// right, so its name is gone after it. Releasing the name once more, as the
// stub backend did, released whatever right had the name by then (another
// stub's thread, a reply port) and lost threads with 3 vCPUs on the CI.
func TestTerminateTakesTheRight(t *testing.T) {
	s, err := StartStub(machtest.Stub(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Kill()
	const size, va = 16384, 0x200000000000
	entry, err := NewMemoryEntry(size)
	if err != nil {
		t.Fatal(err)
	}
	defer Deallocate(entry)
	mem, err := MapLocal(entry, 0, size)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(mem, 0x14000000) // b .
	UnmapLocal(mem)
	if _, err := Map(s.Task, va, size, Fixed|Overwrite, entry, 0, ProtRead|ProtExec, ProtAll); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		th, err := CreateThread(s.Task, &ThreadState{PC: va})
		if err != nil {
			t.Fatal(err)
		}
		if err := TerminateThread(th); err != nil {
			t.Fatal(err)
		}
		var typ uint32
		if k := portType(taskSelf, th, &typ); k != 0xF { // KERN_INVALID_NAME
			t.Fatalf("thread %d: the name is still there after thread_terminate (kr %#x, type %#x)", i, k, typ)
		}
	}
}
