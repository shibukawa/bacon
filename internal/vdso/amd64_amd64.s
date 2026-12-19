#include "textflag.h"

// The x86-64 vDSO's code (amd64.go). It is copied into the vDSO, so it may
// refer only to itself and to the vvar page, which it finds relative to
// itself: VVAR is "lea r8, [rip+disp32]" with a displacement that
// BuildAMD64 fills in. Each function follows a marker, an 8-byte NOP whose
// displacement names it.

#define MARK(id) BYTE $0x0F; BYTE $0x1F; BYTE $0x84; BYTE $0x00; LONG $id
#define VVAR BYTE $0x4C; BYTE $0x8D; BYTE $0x05; LONG $0xBAC0DDDD

// Offsets in the vvar page (vdso.Vvar*).
#define SEQ 0
#define MODE 4
#define CNTBASE 8
#define MONOBASE 16
#define REALOFF 24
#define MULT 32
#define SHIFT 40

// FAST is the bit set of the clock ids the vDSO answers (fastClocks).
#define FAST $0xF3

// NS reads the clock into AX as nanoseconds of CLOCK_MONOTONIC, under the
// sequence lock in R9 (read again by the caller). It jumps to sys in
// system call mode, and if the counter is behind its base (the host's TSC
// went back). Clobbers AX, CX, DX.
#define NS(retry, wait, sys) \
retry: \
	MOVL SEQ(R8), R9; \
	TESTL $1, R9; \
	JNE wait; \
	MOVL MODE(R8), AX; \
	TESTL AX, AX; \
	JNE sys; \
	LFENCE; \
	RDTSC; \
	SHLQ $32, DX; \
	ORQ DX, AX; \
	SUBQ CNTBASE(R8), AX; \
	JCS sys; \
	MULQ MULT(R8); \
	MOVL SHIFT(R8), CX; \
	SHRQ CX, DX, AX; \
	ADDQ MONOBASE(R8), AX

// int clock_gettime(clockid_t id, struct timespec *ts)
TEXT ·code(SB), NOSPLIT|NOFRAME, $0-0
	MARK(0xBAC10001)
	CMPL DI, $7
	JHI cgt_sys
	MOVL FAST, AX
	BTL DI, AX
	JCC cgt_sys
	VVAR
	NS(cgt_retry, cgt_wait, cgt_sys)
	TESTL DI, DI
	JEQ cgt_real
	CMPL DI, $5
	JNE cgt_mono
cgt_real:
	ADDQ REALOFF(R8), AX
cgt_mono:
	MOVL SEQ(R8), R10
	CMPL R10, R9
	JNE cgt_retry
	XORL DX, DX
	MOVQ $1000000000, CX
	DIVQ CX
	MOVQ AX, 0(SI)
	MOVQ DX, 8(SI)
	XORL AX, AX
	RET
cgt_wait:
	PAUSE
	JMP cgt_retry
cgt_sys:
	MOVL $228, AX
	SYSCALL
	RET

	// int gettimeofday(struct timeval *tv, struct timezone *tz)
	MARK(0xBAC10002)
	TESTQ SI, SI
	JNE gtod_sys // the time zone: let the kernel fill it
	TESTQ DI, DI
	JEQ gtod_done
	VVAR
	NS(gtod_retry, gtod_wait, gtod_sys)
	ADDQ REALOFF(R8), AX
	MOVL SEQ(R8), R10
	CMPL R10, R9
	JNE gtod_retry
	XORL DX, DX
	MOVQ $1000000000, CX
	DIVQ CX
	MOVQ AX, 0(DI)
	MOVQ DX, AX
	XORL DX, DX
	MOVQ $1000, CX
	DIVQ CX
	MOVQ AX, 8(DI)
gtod_done:
	XORL AX, AX
	RET
gtod_wait:
	PAUSE
	JMP gtod_retry
gtod_sys:
	MOVL $96, AX
	SYSCALL
	RET

	// time_t time(time_t *t)
	MARK(0xBAC10003)
	VVAR
	NS(time_retry, time_wait, time_sys)
	ADDQ REALOFF(R8), AX
	MOVL SEQ(R8), R10
	CMPL R10, R9
	JNE time_retry
	XORL DX, DX
	MOVQ $1000000000, CX
	DIVQ CX
	TESTQ DI, DI
	JEQ time_ret
	MOVQ AX, 0(DI)
time_ret:
	RET
time_wait:
	PAUSE
	JMP time_retry
time_sys:
	MOVL $201, AX
	SYSCALL
	RET

	// int clock_getres(clockid_t id, struct timespec *res): 1 ns.
	MARK(0xBAC10004)
	CMPL DI, $7
	JHI res_sys
	MOVL FAST, AX
	BTL DI, AX
	JCC res_sys
	TESTQ SI, SI
	JEQ res_done
	MOVQ $0, 0(SI)
	MOVQ $1, 8(SI)
res_done:
	XORL AX, AX
	RET
res_sys:
	MOVL $229, AX
	SYSCALL
	RET

	// int getcpu(unsigned *cpu, unsigned *node, void *cache): CPU 0 and
	// node 0, as the system call says.
	MARK(0xBAC10005)
	TESTQ DI, DI
	JEQ cpu_node
	MOVL $0, 0(DI)
cpu_node:
	TESTQ SI, SI
	JEQ cpu_done
	MOVL $0, 0(SI)
cpu_done:
	XORL AX, AX
	RET

	// The signal return trampoline (rt_sigreturn).
	MARK(0xBAC10006)
	MOVL $15, AX
	SYSCALL
	MARK(0xBAC1FFFF)

// func codePC() unsafe.Pointer
TEXT ·codePC(SB), NOSPLIT, $0-8
	LEAQ ·code(SB), AX
	MOVQ AX, ret+0(FP)
	RET
