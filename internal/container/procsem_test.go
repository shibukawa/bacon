package container

import "testing"

// Process semantics that programs rely on without seeing them fail: robust
// futexes, death signals and subreapers, pidfds, seccomp, CPU-time timers.
// Each runs a Go program of testdata alone in a container.

// TestRobustFutex runs testdata/robust: locks on the robust list of a thread
// that exits get FUTEX_OWNER_DIED and their waiters are woken.
func TestRobustFutex(t *testing.T) {
	runGuestGo(t, "robust")
}
