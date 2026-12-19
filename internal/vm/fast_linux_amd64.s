// The fast path of the KVM stub's SYSCALL entry (fast_linux_amd64.go). It
// runs in the guest, in ring 0, and is copied into the stub's code page, so
// it refers only to the per-VP area that GS points to after SWAPGS. It must
// not fault but on user memory, and only where marked (fastUser*), and it
// keeps every register of the user but RAX, RCX and R11, as SYSCALL does.

#include "textflag.h"

#define MARK(id) BYTE $0x0F; BYTE $0x1F; BYTE $0x84; BYTE $0x00; LONG $id

// The per-VP area (fast* in fast_linux_amd64.go), from GS.
#define ENABLED 0
#define PID 8
#define TID 16
#define UID 24
#define EUID 32
#define GID 40
#define EGID 48
#define MASK 56
#define PENDING 64
#define TIDADDR 72
#define TIDSET 80
#define SAVE_RAX 88
#define SAVE_RCX 96
#define SAVE_RDX 104
#define SAVE_R8 112
#define SAVE_R9 120

// SWAPGS, SYSRETQ, the GS prefix
#define SWAPGS BYTE $0x0F; BYTE $0x01; BYTE $0xF8
#define SYSRETQ BYTE $0x48; BYTE $0x0F; BYTE $0x07


TEXT ·fastCode(SB), NOSPLIT|NOFRAME, $0-0
	MARK(0xFA570001)
	SWAPGS
	MOVQ AX, SAVE_RAX(GS)
	MOVQ R8, SAVE_R8(GS)
	MOVQ R9, SAVE_R9(GS)
	CMPL ENABLED(GS), $0
	JEQ slow
	CMPQ AX, $39
	JEQ getpid
	CMPQ AX, $186
	JEQ gettid
	CMPQ AX, $102
	JEQ getuid
	CMPQ AX, $107
	JEQ geteuid
	CMPQ AX, $104
	JEQ getgid
	CMPQ AX, $108
	JEQ getegid
	CMPQ AX, $218
	JEQ settid
	CMPQ AX, $14
	JEQ sigprocmask
	CMPQ AX, $158
	JEQ archprctl

slow:
	MOVQ SAVE_R8(GS), R8
	MOVQ SAVE_R9(GS), R9
	MOVQ SAVE_RAX(GS), AX
	SWAPGS
	// jmp to the stub's SYSCALL entry, which reports to the host; the
	// displacement is put here when the code is copied.
	MARK(0xFA570002)
	BYTE $0xE9; LONG $0

getpid:
	MOVQ PID(GS), AX
	JMP done
gettid:
	MOVQ TID(GS), AX
	JMP done
getuid:
	MOVQ UID(GS), AX
	JMP done
geteuid:
	MOVQ EUID(GS), AX
	JMP done
getgid:
	MOVQ GID(GS), AX
	JMP done
getegid:
	MOVQ EGID(GS), AX
	JMP done

settid:
	MOVQ DI, TIDADDR(GS)
	MOVL $1, TIDSET(GS)
	MOVQ TID(GS), AX
	JMP done

	// arch_prctl(ARCH_SET_FS, addr) with addr in the lower half: the FS
	// base is the vCPU's, which the host reads from the vCPU too.
archprctl:
	CMPQ DI, $0x1002
	JNE slow
	MOVQ $0x800000000000, AX
	CMPQ SI, AX
	JAE slow
	MOVQ CX, SAVE_RCX(GS)
	MOVQ DX, SAVE_RDX(GS)
	MOVL $0xC0000100, CX // MSR_FS_BASE
	MOVQ SI, AX
	MOVQ SI, DX
	SHRQ $32, DX
	WRMSR
	MOVQ SAVE_RCX(GS), CX
	MOVQ SAVE_RDX(GS), DX
	XORL AX, AX
	JMP done

	// rt_sigprocmask(how, set, oldset, 8). Whatever the host must see
	// (EINVAL, a pointer it must check, a pending signal that becomes
	// deliverable) goes the slow way. Nothing changes until both user
	// accesses are done: a fault there makes the host run the system
	// call the slow way from the start.
sigprocmask:
	CMPQ R10, $8
	JNE slow
	MOVQ MASK(GS), R8 // old
	MOVQ R8, R9 // new, if set is NULL
	TESTQ SI, SI
	JEQ oldset
	MOVQ $0x7FFFFFFFEFF8, AX
	CMPQ SI, AX
	JA slow
	MARK(0xFA570003) // fastUser: from here
	MOVQ (SI), R9
	CMPQ DI, $0
	JEQ block
	CMPQ DI, $1
	JEQ unblock
	CMPQ DI, $2
	JNE slow
	JMP masked
block:
	ORQ R8, R9
	JMP masked
unblock:
	NOTQ R9
	ANDQ R8, R9
masked:
	ANDQ $~0x40100, R9
	// A pending signal that the new mask does not block: deliver it.
	MOVQ R9, AX
	NOTQ AX
	ANDQ PENDING(GS), AX
	JNE slow
oldset:
	TESTQ DX, DX
	JEQ commit
	MOVQ $0x7FFFFFFFEFF8, AX
	CMPQ DX, AX
	JA slow
	MOVQ R8, (DX)
	MARK(0xFA570004) // fastUser: to here
commit:
	MOVQ R9, MASK(GS)
	XORL AX, AX

done:
	MOVQ SAVE_R8(GS), R8
	MOVQ SAVE_R9(GS), R9
	SWAPGS
	SYSRETQ

	MARK(0xFA57FFFF)

// fastCodePC returns where fastCode is.
TEXT ·fastCodePC(SB), NOSPLIT, $0-8
	LEAQ ·fastCode(SB), AX
	MOVQ AX, ret+0(FP)
	RET
