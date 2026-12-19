package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vm"
)

const (
	seccompArch    = 0xC000003E // AUDIT_ARCH_X86_64
	syscallInsnLen = 2          // syscall: seccomp_data.instruction_pointer is after it
)

// seccompSkipped is what a system call that a filter skipped without an
// errno returns (SECCOMP_RET_TRAP): x86-64 enters with rax = -ENOSYS.
func seccompSkipped(*vm.Trap) uint64 { return errno(ENOSYS) }
