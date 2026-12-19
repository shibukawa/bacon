package kernel

import "github.com/shibukawa/bacon/internal/vm"

const (
	seccompArch    = 0xC00000B7 // AUDIT_ARCH_AARCH64
	syscallInsnLen = 4          // svc #0: seccomp_data.instruction_pointer is after it
)

// seccompSkipped is what a system call that a filter skipped without an
// errno returns (SECCOMP_RET_TRAP): arm64 leaves x0, its first argument.
func seccompSkipped(e *vm.Trap) uint64 { return e.Args[0] }
