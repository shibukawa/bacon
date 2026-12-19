package vm

import (
	"encoding/binary"

	"github.com/shibukawa/bacon/internal/arm64"
)

// The fast path of system calls in the EL1 stub (arm64.AddFast). Only
// hypervisors have it: the stub backends run no EL1 code.

// Fast is a vCPU's scratch page, where the fast path has its answers, or nil.
type Fast struct{ b []byte }

func (v *VCPU) Fast() *Fast {
	if !hasFastCalls || v.ip != nil {
		return nil
	}
	return &Fast{v.scratch}
}

// FastIDs are what the fast path answers getpid() and its kin with.
type FastIDs struct {
	PID, TID, UID, EUID, GID, EGID uint64
}

// Set enables the fast path (or not) for the next Run, with the thread's
// identity, its signal mask and the signals pending for it.
func (f *Fast) Set(on bool, ids FastIDs, mask, pending uint64) {
	le := binary.LittleEndian
	en := uint64(0)
	if on {
		en = 1
	}
	le.PutUint64(f.b[arm64.FastEnabled:], en)
	// In the order of the system calls; getppid changes behind our back.
	for i, v := range [arm64.FastCount]uint64{ids.PID, arm64.FastNothing, ids.UID, ids.EUID, ids.GID, ids.EGID, ids.TID} {
		le.PutUint64(f.b[arm64.FastIDs+8*i:], v)
	}
	le.PutUint64(f.b[arm64.FastMask:], mask)
	le.PutUint64(f.b[arm64.FastPending:], pending)
}

// Mask returns the signal mask as the fast path left it.
func (f *Fast) Mask() uint64 { return binary.LittleEndian.Uint64(f.b[arm64.FastMask:]) }

// TIDAddress returns the address of a set_tid_address that the fast path
// answered, once.
func (f *Fast) TIDAddress() (uint64, bool) {
	le := binary.LittleEndian
	if le.Uint64(f.b[arm64.FastTIDSet:]) == 0 {
		return 0, false
	}
	le.PutUint64(f.b[arm64.FastTIDSet:], 0)
	return le.Uint64(f.b[arm64.FastTIDAddr:]), true
}

// leaveFast makes a vCPU that was stopped at pc in the fast path one that was
// stopped in user code: nothing else would stop it there. It reports whether
// that was so.
func (v *VCPU) leaveFast(pc uint64) (bool, error) {
	base := perVCPUVA(v.Index)
	if !hasFastCalls || pc < base || pc >= base+scratchOff {
		return false, nil
	}
	names := []reg{rX(0), rX(1), rX(2), rX(3), rELR1, rSPSR1, rESR1}
	vals := make([]uint64, len(names))
	if err := v.getRegs(names, vals); err != nil {
		return false, err
	}
	s := arm64.FastState{X: [4]uint64(vals), ELR: vals[4], SPSR: vals[5], ESR: vals[6]}
	if !arm64.FastStop(pc-base, &s, v.scratch) {
		return false, nil
	}
	names = []reg{rX(0), rX(1), rX(2), rX(3), rELR1, rSPSR1, rPC, rPSTATE}
	vals = append(s.X[:], s.ELR, s.SPSR, s.ELR, s.SPSR)
	return true, v.setRegs(names, vals)
}
