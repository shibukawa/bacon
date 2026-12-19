package arm64

// The fast path of system calls: a few that need nothing of the host but
// values it keeps up to date are answered in the guest, by the EL1 stub
// (fast_arm64.s). A hypervisor takes microseconds to leave the guest and
// enter it again.

import (
	"encoding/binary"
	"errors"
	"sync"
	"unsafe"
)

// Offsets in the scratch page. The host writes these before it runs the
// vCPU, and reads the mask and the address of set_tid_address back.
const (
	FastEnabled  = 0x100
	FastIDs      = 0x108 // answers of the system calls FastFirst and up
	FastMask     = 0x140
	FastPending  = 0x148
	FastTIDAddr  = 0x150
	FastTIDSet   = 0x158
	fastSaveELR  = 0x160
	fastSaveSPSR = 0x168
	fastSaveESR  = 0x170

	FastFirst   = 172       // getpid
	FastCount   = 7         // to gettid
	FastNothing = 1<<64 - 1 // an answer that the host has to give

	// VCPUFastOff is where the fast path is in the vector page.
	VCPUFastOff = 0xA00
)

func fastCode()
func fastCodePC() unsafe.Pointer

type fastLayout struct {
	code []byte
	// Offsets of instructions:
	slow         int // the branch to the stub
	load, store  int // the accesses to user memory
	done         int // after the system call took effect
	fault        int // the handler of exceptions at EL1
	loadA, storA int // ADRs of load and store
}

var fastEntry = sync.OnceValues(func() (fastLayout, error) {
	words := unsafe.Slice((*uint32)(fastCodePC()), 256)
	var l fastLayout
	found := map[uint32]int{}
	for i, w := range words {
		if w&0xFFE0001F != 0xD280001F { // movz xzr, #id
			continue
		}
		id := w >> 5 & 0xFFFF
		if id == 0xFAFF {
			l.code = unsafe.Slice((*byte)(fastCodePC()), 4*i)
			break
		}
		found[id] = 4*i + 4
	}
	if l.code == nil || len(found) != 8 || found[0xFA01] != 4 {
		return l, errors.New("arm64: the fast system call path is not as expected")
	}
	l.slow, l.load, l.store, l.done = found[0xFA02], found[0xFA03], found[0xFA04], found[0xFA05]
	l.fault, l.loadA, l.storA = found[0xFA06], found[0xFA07], found[0xFA08]
	return l, nil
})

// AddFast puts the fast path into a vector page of VCPUVectors.
func AddFast(page []byte) error {
	l, err := fastEntry()
	if err != nil {
		return err
	}
	if VCPUStubOff+4*vcpuStubLen > VCPUFastOff || VCPUFastOff+len(l.code) > len(page) {
		return errors.New("arm64: the fast system call path does not fit")
	}
	b := page[VCPUFastOff : VCPUFastOff+len(l.code)]
	copy(b, l.code)
	put32(b[l.slow:], B(int32(VCPUStubOff-VCPUFastOff-l.slow)))
	put32(b[l.loadA:], ADR(2, int32(l.load-l.loadA)))
	put32(b[l.storA:], ADR(2, int32(l.store-l.storA)))
	entry := VecLowerA64Sync * VectorStride
	put32(page[entry:], B(int32(VCPUFastOff-entry)))
	entry = VecCurSPxSync * VectorStride
	put32(page[entry:], B(int32(VCPUFastOff+l.fault-entry)))
	return nil
}

// FastState is a vCPU that was stopped in the fast path.
type FastState struct {
	X              [4]uint64 // X0 to X3
	ELR, SPSR, ESR uint64
}

// FastStop turns the state of a vCPU that was stopped at offset pc of its
// vector page into one that is in user mode: before the system call, or, if
// that has had its effect, after it. An exception that is not a system call
// comes again when the user goes on. ok is false if it was not in the fast
// path.
func FastStop(pc uint64, s *FastState, scratch []byte) (ok bool) {
	l, err := fastEntry()
	if err != nil {
		return false
	}
	off := int(pc) - VCPUFastOff
	if pc == VecLowerA64Sync*VectorStride {
		off = 0 // at the branch to it
	}
	if off < 0 || off == l.slow || off >= len(l.code) {
		return false
	}
	le := binary.LittleEndian
	if off >= 12 { // the mark and the two saves are done
		top := len(scratch)
		for i, at := range []int{32, 24, 48, 40} {
			s.X[i] = le.Uint64(scratch[top-at:])
		}
	}
	if off >= l.fault {
		// Of the system call, not of the exception in its handling.
		s.ELR, s.SPSR, s.ESR = le.Uint64(scratch[fastSaveELR:]), le.Uint64(scratch[fastSaveSPSR:]), le.Uint64(scratch[fastSaveESR:])
	}
	switch {
	case off >= l.done-4 && off < l.fault-4:
		s.X[0] = 0
	case ESRClass(s.ESR) == ECSVC64:
		s.ELR -= 4
	}
	return true
}
