// The fast path of system calls in the EL1 stub (fast_arm64.go). It runs in
// the guest, at EL1, and is copied into the vector page of each vCPU, so it
// only branches within itself and refers to the scratch page (TPIDR_EL1).
// SP is the top of that page; what is saved goes below it and SP stays.
//
// Every register of the user but X0 is kept. Nothing changes until COMMIT, so
// that the host can roll a system call back that it stopped halfway.

#include "textflag.h"

// movz xzr, #id: does nothing
#define MARK(id) WORD $(0xD280001F | (id)<<5)

// The scratch page (Fast* in fast_arm64.go).
#define ENABLED 0x100
#define IDS 0x108 // of the system calls 172 to 178
#define TID 0x138
#define MASK 0x140
#define PENDING 0x148
#define TIDADDR 0x150
#define TIDSET 0x158
#define SAVE_ELR 0x160
#define SAVE_SPSR 0x168
#define SAVE_ESR 0x170

TEXT ·fastCode(SB), NOSPLIT|NOFRAME, $0-0
	MARK(0xFA01)
	STP (R0, R1), -32(RSP)
	STP (R2, R3), -48(RSP)
	MRS TPIDR_EL1, R0
	MOVWU ENABLED(R0), R1
	CBZW R1, slow
	MRS ESR_EL1, R1
	LSR $26, R1, R1
	CMP $0x15, R1 // SVC
	BNE slow
	SUB $172, R8, R1
	CMP $6, R1
	BHI other
	ADD $IDS, R0, R2
	MOVD (R2)(R1<<3), R0
	TBNZ $63, R0, slow // not one that it answers
	B ret

other:
	CMP $96, R8
	BEQ settid
	CMP $135, R8
	BEQ sigprocmask

slow:
	LDP -48(RSP), (R2, R3)
	LDP -32(RSP), (R0, R1)
	// The branch to the stub that reports to the host is put here when
	// the code is copied.
	MARK(0xFA02)
	WORD $0xD4200000

ret:
	LDP -48(RSP), (R2, R3)
	MOVD -24(RSP), R1
	ERET

settid:
	MOVD -32(RSP), R1
	MOVD R1, TIDADDR(R0)
	MOVD $1, R1
	MOVD R1, TIDSET(R0)
	MOVD TID(R0), R0
	B ret

	// rt_sigprocmask(how, set, oldset, 8). What the host must see goes the
	// slow way: errors, and pending signals that become deliverable. User
	// memory is read and written with the rights of the user.
sigprocmask:
	CMP $8, R3
	BNE slow
	MRS ELR_EL1, R1
	MOVD R1, SAVE_ELR(R0)
	MRS SPSR_EL1, R1
	MOVD R1, SAVE_SPSR(R0)
	MRS ESR_EL1, R1
	MOVD R1, SAVE_ESR(R0)
	MOVD MASK(R0), R3 // old
	MOVD R3, R2       // new
	MOVD -24(RSP), R1
	CBZ R1, oldset
	MARK(0xFA03)
	WORD $0xF8400822 // ldtr x2, [x1]
	MOVWU -32(RSP), R1
	CBZW R1, block
	CMPW $1, R1
	BEQ unblock
	CMPW $2, R1
	BNE slow
	B masked

block:
	ORR R3, R2, R2
	B masked

unblock:
	BIC R2, R3, R2

masked:
	AND $~0x100, R2 // SIGKILL
	AND $~0x40000, R2 // SIGSTOP
	MOVD PENDING(R0), R1
	BIC R2, R1, R1
	CBNZ R1, slow

oldset:
	MOVD -48(RSP), R1
	CBZ R1, commit
	MARK(0xFA04)
	WORD $0xF8000823 // sttr x3, [x1]

commit:
	MOVD R2, MASK(R0)
	MARK(0xFA05)
	MOVD ZR, R0
	LDP -48(RSP), (R2, R3)
	MOVD -24(RSP), R1
	ERET

	// An exception at EL1: a page fault of the two accesses above. The
	// system call goes the slow way, as if nothing had happened.
	MARK(0xFA06)
	MRS ELR_EL1, R1
	MARK(0xFA07)
	ADR -1(PC), R2 // replaced by the address of the first access
	CMP R1, R2
	BEQ user
	MARK(0xFA08)
	ADR -1(PC), R2 // and of the second
	CMP R1, R2
	BEQ user
	HVC $4
	BRK $0

user:
	MRS TPIDR_EL1, R0
	MOVD SAVE_ELR(R0), R1
	MSR R1, ELR_EL1
	MOVD SAVE_SPSR(R0), R1
	MSR R1, SPSR_EL1
	MOVD SAVE_ESR(R0), R1
	MSR R1, ESR_EL1
	B slow
	MARK(0xFAFF)

// fastCodePC returns where fastCode is.
TEXT ·fastCodePC(SB), NOSPLIT, $0-8
	MOVD $·fastCode(SB), R0
	MOVD R0, ret+0(FP)
	RET
