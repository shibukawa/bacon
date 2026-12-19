package container

import "testing"

// TestFastSyscalls runs testdata/fastsys: getpid and its kin, set_tid_address
// and rt_sigprocmask, which KVM and Hypervisor.framework answer in the guest
// (vm.Fast), must agree with what the kernel says otherwise: /proc, IDs that
// change, fork, threads, pending signals, bad and lazily mapped pointers.
func TestFastSyscalls(t *testing.T) {
	runGuestGo(t, "fastsys")
}
