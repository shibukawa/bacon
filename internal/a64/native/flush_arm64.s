//go:build darwin || linux

#include "textflag.h"

// func flushICache(addr, n uintptr)
TEXT ·flushICache(SB), NOSPLIT, $0-16
	MOVD	addr+0(FP), R0
	MOVD	n+8(FP), R1
	ADD	R0, R1, R1
	AND	$~63, R0, R0
loop:
	WORD	$0xD50B7B20 // dc cvau, x0
	WORD	$0xD5033B9F // dsb ish
	WORD	$0xD50B7520 // ic ivau, x0
	ADD	$64, R0, R0
	CMP	R1, R0
	BLO	loop
	WORD	$0xD5033B9F // dsb ish
	WORD	$0xD5033FDF // isb
	RET
