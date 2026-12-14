//go:build darwin && arm64

#include "textflag.h"

// uint32_t callList(struct call *calls, uint64_t n)
//
// A C function (it runs on the thread's system stack) that makes the calls in
// order and returns the first result that is not HV_SUCCESS. See calls.go for
// struct call. Every call also gets its vector in V0, where the functions
// without a vector argument do not look.
TEXT callList(SB), NOSPLIT|NOFRAME, $0
	SUB   $32, RSP
	STP   (R29, R30), 0(RSP)
	STP   (R19, R20), 16(RSP)
	MOVD  RSP, R29
	MOVD  R0, R19
	MOVD  R1, R20
	MOVD  $0, R0

next:
	CBZ   R20, done
	MOVD  0(R19), R9
	LDP   8(R19), (R0, R1)
	MOVD  24(R19), R2
	FMOVQ 32(R19), F0
	BL    (R9)
	CBNZW R0, done
	ADD   $48, R19
	SUB   $1, R20
	B     next

done:
	LDP 16(RSP), (R19, R20)
	LDP 0(RSP), (R29, R30)
	ADD $32, RSP
	RET

GLOBL ·callListAddr(SB), NOPTR|RODATA, $8
DATA ·callListAddr(SB)/8, $callList(SB)
