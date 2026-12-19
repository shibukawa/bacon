#include "textflag.h"

// func ctr() uint64
TEXT ·ctr(SB),NOSPLIT,$0-8
	WORD	$0xD53B0020 // mrs x0, ctr_el0
	MOVD	R0, ret+0(FP)
	RET

// func syncICache(start, end, dline, iline, skip uintptr)
TEXT ·syncICache(SB),NOSPLIT,$0-40
	MOVD	start+0(FP), R0
	MOVD	end+8(FP), R1
	MOVD	dline+16(FP), R2
	MOVD	iline+24(FP), R3
	MOVD	skip+32(FP), R6
	TBNZ	$0, R6, dsync
	SUB	$1, R2, R4
	BIC	R4, R0, R5
dloop:
	WORD	$0xD50B7B25 // dc cvau, x5
	ADD	R2, R5, R5
	CMP	R1, R5
	BLO	dloop
dsync:
	WORD	$0xD5033B9F // dsb ish
	TBNZ	$1, R6, done
	SUB	$1, R3, R4
	BIC	R4, R0, R5
iloop:
	WORD	$0xD50B7525 // ic ivau, x5
	ADD	R3, R5, R5
	CMP	R1, R5
	BLO	iloop
	WORD	$0xD5033B9F // dsb ish
done:
	WORD	$0xD5033FDF // isb
	RET
