// Code that runs in a systrap stub (systrap_linux.go), not in bacon. It is
// copied into the stub's code page, so it may refer to nothing but the
// fixed addresses of the stub's pages. Each entry point follows a marker,
// an 8-byte NOP whose displacement names it (stEntry).

#include "textflag.h"

#define CTL $0x7FFFFFFFC000
#define REQ $0x7FFFFFFFD000
#define ALT 0x7FFFFFFF9000
#define CODE 0x7FFFFFFFE000

// The data in the code page (stDataOff... in systrap_linux.go).
#define SS (CODE+0xA00)
#define SA (CODE+0xA20)
#define FULLMASK (CODE+0xA40)
#define EMPTYMASK (CODE+0xA48)
#define PROGH (CODE+0xA50)
#define PROGG (CODE+0xA60)
#define SIGLIST (CODE+0xA70)

#define FD_CODE 3
#define FD_SHM 5
#define MARK(id) BYTE $0x0F; BYTE $0x1F; BYTE $0x84; BYTE $0x00; LONG $id

// The control page (stCtl* in systrap_linux.go).
#define STATE 0
#define STUB_SLEEPING 4
#define BACON_SLEEPING 8
#define FS_BY_SYSCALL 12
#define FSBASE 16
#define GSBASE 24
#define UC 32
#define INFO 40
#define RESULT 48
#define HELPER_SLEEPING 56
#define DONE 60
#define BYTE_OUT 64

#define SPIN 2048

#define SYS_WRITE 1
#define SYS_MMAP 9
#define SYS_MUNMAP 11
#define SYS_RT_SIGACTION 13
#define SYS_RT_SIGPROCMASK 14
#define SYS_RT_SIGRETURN 15
#define SYS_CLONE 56
#define SYS_SIGALTSTACK 131
#define SYS_PRCTL 157
#define SYS_SECCOMP 317
#define SYS_EXIT_GROUP 231
#define SYS_ARCH_PRCTL 158
#define SYS_FUTEX 202
#define FUTEX_WAIT 0
#define FUTEX_WAKE 1

// rdfsbase rax, rdgsbase rax, wrfsbase rax, wrgsbase rax
#define RDFSBASE BYTE $0xF3; BYTE $0x48; BYTE $0x0F; BYTE $0xAE; BYTE $0xC0
#define RDGSBASE BYTE $0xF3; BYTE $0x48; BYTE $0x0F; BYTE $0xAE; BYTE $0xC8
#define WRFSBASE BYTE $0xF3; BYTE $0x48; BYTE $0x0F; BYTE $0xAE; BYTE $0xD0
#define WRGSBASE BYTE $0xF3; BYTE $0x48; BYTE $0x0F; BYTE $0xAE; BYTE $0xD8

TEXT ·stCode(SB), NOSPLIT|NOFRAME, $0-0
	// The stub's entry point (in its executable at 0x400000): it maps
	// the code page at CODE and goes on there.
	MARK(0xBAC00006)
	MOVQ $CODE, DI
	MOVL $4096, SI
	MOVL $5, DX // PROT_READ|PROT_EXEC
	MOVL $0x11, R10 // MAP_SHARED|MAP_FIXED
	MOVL $FD_CODE, R8
	XORL R9, R9
	MOVL $SYS_MMAP, AX
	SYSCALL
	CMPQ AX, DI
	JNE fail
	MOVQ $0x1122334455667788, AX // stImage puts the address of high there
	JMP AX

	// Setting itself up, at CODE. Nothing of the guest has run yet.
	MARK(0xBAC00007)
	MOVQ $ALT, DI // the alternate stack and the control page
	MOVL $(4*4096), SI
	MOVL $3, DX // PROT_READ|PROT_WRITE
	MOVL $0x11, R10
	MOVL $FD_SHM, R8
	XORL R9, R9
	MOVL $SYS_MMAP, AX
	SYSCALL
	CMPQ AX, DI
	JNE fail
	MOVQ REQ, DI // the request page, read-only
	MOVL $4096, SI
	MOVL $1, DX // PROT_READ
	MOVL $0x11, R10
	MOVL $FD_SHM, R8
	MOVL $(4*4096), R9
	MOVL $SYS_MMAP, AX
	SYSCALL
	CMPQ AX, DI
	JNE fail
	MOVL $2, DI // SIG_SETMASK: everything blocked, which the helper keeps
	MOVQ $FULLMASK, SI
	XORL DX, DX
	MOVL $8, R10
	MOVL $SYS_RT_SIGPROCMASK, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	MOVQ $SS, DI
	XORL SI, SI
	MOVL $SYS_SIGALTSTACK, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	MOVQ $SIGLIST, BX
sigs:
	MOVBQZX (BX), DI
	TESTQ DI, DI
	JEQ sigsdone
	MOVQ $SA, SI
	XORL DX, DX
	MOVL $8, R10
	MOVL $SYS_RT_SIGACTION, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	INCQ BX
	JMP sigs
sigsdone:
	// The executable, stack, vDSO: all of it goes.
	XORL DI, DI
	MOVQ $ALT, SI
	MOVL $SYS_MUNMAP, AX
	MARK(0xBAC00001)
	SYSCALL
	TESTQ AX, AX
	JNE fail
	// CPUID faults, so that bacon answers it (cpuid_linux_amd64.go). The
	// helper and the threads after it inherit that. Where the CPU cannot,
	// this fails and CPUID runs as it is.
	MOVL $0x1012, DI // ARCH_SET_CPUID
	XORL SI, SI
	MOVL $SYS_ARCH_PRCTL, AX
	SYSCALL
	MOVL $38, DI // PR_SET_NO_NEW_PRIVS
	MOVL $1, SI
	XORL DX, DX
	XORL R10, R10
	XORL R8, R8
	MOVL $SYS_PRCTL, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	MOVL $1, DI // SECCOMP_SET_MODE_FILTER
	XORL SI, SI
	MOVQ $PROGH, DX
	MOVL $SYS_SECCOMP, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	// The helper: a thread with every signal blocked and only the
	// first filter.
	MOVL $0x50F00, DI // CLONE_VM|FS|FILES|SIGHAND|THREAD|SYSVSEM
	XORL SI, SI
	XORL DX, DX
	XORL R10, R10
	XORL R8, R8
	MOVL $SYS_CLONE, AX
	SYSCALL
	TESTQ AX, AX
	JEQ helper
	JLT fail
	MOVL $2, DI
	MOVQ $EMPTYMASK, SI
	XORL DX, DX
	MOVL $8, R10
	MOVL $SYS_RT_SIGPROCMASK, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail
	MOVL $1, DI
	XORL SI, SI
	MOVQ $PROGG, DX
	MOVL $SYS_SECCOMP, AX
	SYSCALL
	TESTQ AX, AX
	JNE fail

	// Ready: a trap, whose frame bacon takes as the guest's.
	MARK(0xBAC00002)
	INT $3

fail:
	MOVQ AX, DI
	NEGQ DI
	MOVL $SYS_EXIT_GROUP, AX
	SYSCALL
	INT $3

	// sa_restorer of the handler.
	MARK(0xBAC00003)
	MOVL $SYS_RT_SIGRETURN, AX
	SYSCALL
	INT $3

	// The handler of every signal that the guest's code raises (and of
	// the cancel signal), on the alternate stack: it tells bacon and
	// waits until bacon has changed the frame, then returns into the
	// restorer. It runs with every signal blocked.
	MARK(0xBAC00004)
	MOVQ CTL, R13
	MOVQ DX, UC(R13)
	MOVQ SI, INFO(R13)
	MOVL FS_BY_SYSCALL(R13), AX
	TESTL AX, AX
	JNE getbases
	RDFSBASE
	MOVQ AX, FSBASE(R13)
	RDGSBASE
	MOVQ AX, GSBASE(R13)
	JMP report
getbases:
	MOVL $0x1003, DI // ARCH_GET_FS
	LEAQ FSBASE(R13), SI
	MOVL $SYS_ARCH_PRCTL, AX
	SYSCALL
	MOVL $0x1004, DI // ARCH_GET_GS
	LEAQ GSBASE(R13), SI
	MOVL $SYS_ARCH_PRCTL, AX
	SYSCALL
report:
	MOVL $1, AX
	XCHGL AX, STATE(R13)
	MOVL BACON_SLEEPING(R13), AX
	TESTL AX, AX
	JEQ wait
	MOVQ R13, DI
	MOVL $FUTEX_WAKE, SI
	MOVL $1, DX
	MOVL $SYS_FUTEX, AX
	SYSCALL
wait:
	MOVL $SPIN, CX
spin:
	CMPL STATE(R13), $2
	JEQ resume
	PAUSE
	DECL CX
	JNE spin
	MOVL $1, AX
	XCHGL AX, STUB_SLEEPING(R13)
	CMPL STATE(R13), $2
	JEQ woke
	MOVQ R13, DI
	MOVL $FUTEX_WAIT, SI
	MOVL $1, DX
	XORL R10, R10
	MOVL $SYS_FUTEX, AX
	SYSCALL
woke:
	XORL AX, AX
	XCHGL AX, STUB_SLEEPING(R13)
	JMP wait
resume:
	MOVL $0, STATE(R13)
	MOVL FS_BY_SYSCALL(R13), AX
	TESTL AX, AX
	JNE setbases
	MOVQ FSBASE(R13), AX
	WRFSBASE
	MOVQ GSBASE(R13), AX
	WRGSBASE
	RET
setbases:
	MOVL $0x1002, DI // ARCH_SET_FS
	MOVQ FSBASE(R13), SI
	MOVL $SYS_ARCH_PRCTL, AX
	SYSCALL
	MOVL $0x1001, DI // ARCH_SET_GS
	MOVQ GSBASE(R13), SI
	MOVL $SYS_ARCH_PRCTL, AX
	SYSCALL
	RET

	// The helper thread: it executes the system calls that bacon puts
	// in the request page, which the stub can only read, one at a time,
	// and writes a byte to the pipe after each. No thread but it can
	// write to the pipe, so the byte cannot be forged by guest code.
	// It uses no stack.
	MARK(0xBAC00005)
helper:
	MOVQ REQ, R12
	MOVQ CTL, R13
	XORL R15, R15
hloop:
	MOVL 0(R12), AX
	CMPL AX, R15
	JNE hwork
	MOVL $SPIN, CX
hspin:
	PAUSE
	MOVL 0(R12), AX
	CMPL AX, R15
	JNE hwork
	DECL CX
	JNE hspin
	MOVL $1, AX
	XCHGL AX, HELPER_SLEEPING(R13)
	MOVL 0(R12), AX
	CMPL AX, R15
	JNE hwoke
	MOVQ R12, DI
	MOVL $FUTEX_WAIT, SI
	MOVL R15, DX
	XORL R10, R10
	MOVL $SYS_FUTEX, AX
	SYSCALL
hwoke:
	XORL AX, AX
	XCHGL AX, HELPER_SLEEPING(R13)
	JMP hloop
hwork:
	MOVL AX, R15
	MOVQ 8(R12), AX
	MOVQ 16(R12), DI
	MOVQ 24(R12), SI
	MOVQ 32(R12), DX
	MOVQ 40(R12), R10
	MOVQ 48(R12), R8
	MOVQ 56(R12), R9
	SYSCALL
	MOVQ AX, RESULT(R13)
	MOVL R15, DONE(R13)
	MOVL $6, DI
	LEAQ BYTE_OUT(R13), SI
	MOVL $1, DX
	MOVL $SYS_WRITE, AX
	SYSCALL
	JMP hloop

	MARK(0xBAC0FFFF)

// stCodePC returns where stCode is.
TEXT ·stCodePC(SB), NOSPLIT, $0-8
	LEAQ ·stCode(SB), AX
	MOVQ AX, ret+0(FP)
	RET
