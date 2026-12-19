//go:build !(linux && amd64)

package vm

// Fast is the fast path of system calls in the guest, which only KVM on
// x86-64 has (fast_linux_amd64.go).
type Fast struct{}

// FastIDs are what the fast path answers getpid() and its kin with.
type FastIDs struct {
	PID, TID, UID, EUID, GID, EGID uint64
}

// Fast returns nil: there is no fast path.
func (v *VCPU) Fast() *Fast { return nil }

func (f *Fast) Set(on bool, ids FastIDs, mask, pending uint64) {}
func (f *Fast) Mask() uint64                                   { return 0 }
func (f *Fast) TIDAddress() (uint64, bool)                     { return 0, false }
