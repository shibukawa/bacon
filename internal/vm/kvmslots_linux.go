//go:build linux && (amd64 || arm64)

package vm

import (
	"fmt"
	"sync"

	"github.com/shibukawa/bacon/internal/kvm"
)

// The memory slots of a KVM machine: RAM, the shared cache, and windows
// (PhysMem.setWindowHooks), each in its own.

// slotTable hands out KVM memory slots for windows.
type slotTable struct {
	mu    sync.Mutex
	next  uint32
	free  []uint32
	byGPA map[uint64]uint32
}

const (
	slotRAM    = 0
	slotShared = 1
	slotFirst  = 2 // of the windows
)

func (m *Machine) mapWindow(host uintptr, gpa, size uint64, flags uint32) error {
	s := &m.slots
	s.mu.Lock()
	defer s.mu.Unlock()
	var slot uint32
	if n := len(s.free); n > 0 {
		slot, s.free = s.free[n-1], s.free[:n-1]
	} else {
		slot = s.next
		s.next++
	}
	var f uint32
	if flags&mapWrite == 0 {
		f = kvm.MemReadonly
	}
	if err := m.vm.SetMemory(slot, f, gpa, size, host); err != nil {
		s.free = append(s.free, slot)
		return err
	}
	s.byGPA[gpa] = slot
	return nil
}

func (m *Machine) unmapWindow(gpa, size uint64) error {
	s := &m.slots
	s.mu.Lock()
	defer s.mu.Unlock()
	slot, ok := s.byGPA[gpa]
	if !ok {
		return fmt.Errorf("vm: no window at %#x", gpa)
	}
	if err := m.vm.SetMemory(slot, 0, gpa, 0, 0); err != nil {
		return err
	}
	delete(s.byGPA, gpa)
	s.free = append(s.free, slot)
	return nil
}
