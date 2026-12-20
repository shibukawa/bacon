package container

import "testing"

// TestFastSyscalls runs testdata/fastsys: getpid and its kin, set_tid_address
// and rt_sigprocmask, which KVM and Hypervisor.framework answer in the guest
// (vm.Fast), must agree with what the kernel says otherwise: /proc, IDs that
// change, fork, threads, pending signals, bad and lazily mapped pointers.
func TestFastSyscalls(t *testing.T) {
	// The program names its parts as it starts them: when it runs out of time,
	// the output in the failure says in which part.
	const want = "ids\ncreds\nthreads\nforked\nmasks\npending\npointers\nok\n"
	if out := runGuestGoWith(t, "fastsys", nil); out != want {
		t.Fatalf("output %q", out)
	}
}
