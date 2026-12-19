//go:build (linux && amd64) || (darwin && arm64)

package vm

// The host's side of the fast path of system calls, which answers getpid()
// and its kin, set_tid_address and rt_sigprocmask in the guest without
// leaving the VM: in the KVM stub's SYSCALL entry (fast_linux_amd64.go), and
// in the EL1 vectors on Hypervisor.framework (arm64.VCPUVectors,
// fast_darwin_arm64.go). Both keep the same per-VP area, which the guest
// cannot reach, and which the host fills before each Run and reads back
// after it.

import "encoding/binary"

// The area's fields (arm64.Fast* are the same).
const (
	fastEnabled = 0
	fastPID     = 8
	fastTID     = 16
	fastUID     = 24
	fastEUID    = 32
	fastGID     = 40
	fastEGID    = 48
	fastMask    = 56
	fastPending = 64
	fastTIDAddr = 72
	fastTIDSet  = 80
)

// Fast is a VP's area for the fast path.
type Fast struct{ b []byte }

// FastIDs are what the fast path answers getpid() and its kin with.
type FastIDs struct {
	PID, TID, UID, EUID, GID, EGID uint64
}

// Set enables the fast path (or not) for the next Run, with the thread's
// identity, its signal mask and the signals pending for it.
func (f *Fast) Set(on bool, ids FastIDs, mask, pending uint64) {
	le := binary.LittleEndian
	b := f.b
	en := uint64(0)
	if on {
		en = 1
	}
	le.PutUint64(b[fastEnabled:], en)
	le.PutUint64(b[fastPID:], ids.PID)
	le.PutUint64(b[fastTID:], ids.TID)
	le.PutUint64(b[fastUID:], ids.UID)
	le.PutUint64(b[fastEUID:], ids.EUID)
	le.PutUint64(b[fastGID:], ids.GID)
	le.PutUint64(b[fastEGID:], ids.EGID)
	le.PutUint64(b[fastMask:], mask)
	le.PutUint64(b[fastPending:], pending)
}

// Mask returns the signal mask as the fast path left it.
func (f *Fast) Mask() uint64 { return binary.LittleEndian.Uint64(f.b[fastMask:]) }

// TIDAddress returns the address of a set_tid_address that the fast path
// answered, once.
func (f *Fast) TIDAddress() (uint64, bool) {
	le := binary.LittleEndian
	if le.Uint64(f.b[fastTIDSet:]) == 0 {
		return 0, false
	}
	le.PutUint64(f.b[fastTIDSet:], 0)
	return le.Uint64(f.b[fastTIDAddr:]), true
}
