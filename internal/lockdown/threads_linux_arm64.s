#include "textflag.h"

// threadHandler is a signal handler (threads_linux.go). The kernel gives the
// thread its registers back afterwards.
TEXT threadHandler<>(SB), NOSPLIT|NOFRAME, $0
	MOVD $167, R8 // prctl
	MOVD $30, R0 // PR_GET_TIMERSLACK
	MOVD ZR, R1
	MOVD ZR, R2
	MOVD ZR, R3
	MOVD ZR, R4
	SVC
	MOVD ·threadMark(SB), R1
	CMP  R0, R1
	BEQ  done
	MOVD $1, R1
	MOVW R1, ·threadNew(SB)
	MOVD ·threadCall+0(SB), R8
	MOVD ·threadCall+8(SB), R0
	MOVD ·threadCall+16(SB), R1
	MOVD ·threadCall+24(SB), R2
	MOVD ZR, R3 // prctl wants the rest to be 0
	MOVD ZR, R4
	MOVD ZR, R5
	SVC
	CBZ  R0, ok
	MOVD R0, ·threadErr(SB)
	B    done
ok:
	MOVD $167, R8
	MOVD $29, R0 // PR_SET_TIMERSLACK
	MOVD ·threadMark(SB), R1
	MOVD ZR, R2
	MOVD ZR, R3
	MOVD ZR, R4
	SVC
done:
	MOVD $·threadDone(SB), R1
loop:
	LDAXRW (R1), R2
	ADDW $1, R2
	STLXRW R2, (R1), R3
	CBNZW R3, loop
	RET // to the restorer

TEXT threadRestorer<>(SB), NOSPLIT|NOFRAME, $0
	MOVD $139, R8 // rt_sigreturn
	SVC
	BRK $0

TEXT ·threadHandlers(SB), NOSPLIT, $0-16
	MOVD $threadHandler<>(SB), R0
	MOVD R0, handler+0(FP)
	MOVD $threadRestorer<>(SB), R0
	MOVD R0, restorer+8(FP)
	RET

// sigsysHandler makes a system call that a seccomp filter trapped fail with
// EPERM. R2 is the ucontext, whose mcontext (at 176) has the registers from 8
// on.
TEXT sigsysHandler<>(SB), NOSPLIT|NOFRAME, $0
	MOVD $-1, R0
	MOVD R0, (176+8)(R2)
	RET // to the restorer

TEXT ·sigsysHandlers(SB), NOSPLIT, $0-16
	MOVD $sigsysHandler<>(SB), R0
	MOVD R0, handler+0(FP)
	MOVD $threadRestorer<>(SB), R0
	MOVD R0, restorer+8(FP)
	RET
