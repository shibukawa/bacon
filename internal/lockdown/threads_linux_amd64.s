#include "textflag.h"

// threadHandler is a signal handler (threads_linux.go). The kernel gives the
// thread its registers back afterwards.
TEXT threadHandler<>(SB), NOSPLIT|NOFRAME, $0
	MOVL $157, AX // prctl
	MOVL $30, DI // PR_GET_TIMERSLACK
	XORL SI, SI
	XORL DX, DX
	XORL R10, R10
	XORL R8, R8
	XORL R9, R9
	SYSCALL
	CMPQ AX, ·threadMark(SB)
	JEQ  done
	MOVL $1, ·threadNew(SB)
	MOVQ ·threadCall+0(SB), AX
	MOVQ ·threadCall+8(SB), DI
	MOVQ ·threadCall+16(SB), SI
	MOVQ ·threadCall+24(SB), DX
	XORL R10, R10 // prctl wants the rest to be 0
	XORL R8, R8
	XORL R9, R9
	SYSCALL
	TESTQ AX, AX
	JZ   ok
	MOVQ AX, ·threadErr(SB)
	JMP  done
ok:
	MOVL $157, AX
	MOVL $29, DI // PR_SET_TIMERSLACK
	MOVQ ·threadMark(SB), SI
	XORL DX, DX
	XORL R10, R10
	XORL R8, R8
	SYSCALL
done:
	LOCK
	INCL ·threadDone(SB)
	RET

TEXT threadRestorer<>(SB), NOSPLIT|NOFRAME, $0
	MOVL $15, AX // rt_sigreturn
	SYSCALL
	INT $3

TEXT ·threadHandlers(SB), NOSPLIT, $0-16
	LEAQ threadHandler<>(SB), AX
	MOVQ AX, handler+0(FP)
	LEAQ threadRestorer<>(SB), AX
	MOVQ AX, restorer+8(FP)
	RET
