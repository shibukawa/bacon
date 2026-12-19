package whptest

import (
	"os"
	"strings"
)

// missing says what this machine lacks to run virtual processors, if anything.
// Without KVM (always on arm64), guest code runs in traced processes
// (vm.NewMachine), which needs ptrace.
func missing() string {
	backend := os.Getenv("BACON_BACKEND")
	if backend == "interp" {
		return ""
	}
	if backend != "ptrace" && backend != "systrap" {
		err := kvmOpen()
		if err == nil {
			return ""
		}
		if backend == "kvm" {
			return err.Error()
		}
	}
	if b, err := os.ReadFile("/proc/sys/kernel/yama/ptrace_scope"); err == nil && strings.TrimSpace(string(b)) == "3" {
		return "no KVM, and ptrace is disabled (kernel.yama.ptrace_scope=3)"
	}
	return ""
}
