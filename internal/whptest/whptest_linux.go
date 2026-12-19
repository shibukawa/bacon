package whptest

import (
	"os"
	"runtime"
	"strings"
)

// missing says what this machine lacks to run virtual processors, if anything.
// Without KVM, x86-64 runs guest code in traced processes (vm.NewMachine),
// which needs ptrace.
func missing() string {
	if runtime.GOARCH != "amd64" {
		return "no hypervisor backend for Linux on " + runtime.GOARCH + " yet"
	}
	backend := os.Getenv("BACON_BACKEND")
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
