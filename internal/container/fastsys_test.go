package container

import (
	"runtime"
	"testing"

	"github.com/shibukawa/bacon/internal/vm"
)

// TestFastSyscalls runs testdata/fastsys: getpid and its kin, set_tid_address
// and rt_sigprocmask, which KVM and Hypervisor.framework answer in the guest
// (vm.Fast), must agree with what the kernel says otherwise: /proc, IDs that
// change, fork, threads, pending signals, bad and lazily mapped pointers.
func TestFastSyscalls(t *testing.T) {
	// With the stub on Windows ARM64 the program hung once in three CI runs
	// (no output, until the test binary's timeout); not found yet. There is
	// no fast path there, only the ordinary one that the program checks.
	if runtime.GOOS == "windows" {
		if b, _ := vm.Selected(); b == "stub" {
			t.Skip("hangs at times with the stub on Windows ARM64; not found yet")
		}
	}
	runGuestGo(t, "fastsys")
}
