//go:build !(darwin && arm64)

package vm

// OnLockedThread reports that v's vCPU is on the OS thread of its goroutine:
// only Hypervisor.framework's are.
func (v *VCPU) OnLockedThread() bool { return false }

// LocksThreads reports that a thread is locked to its OS thread while it
// has a VP, and only then: only Hypervisor.framework's backend does so.
func (m *Machine) LocksThreads() bool { return false }
