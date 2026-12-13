package amd64

import "encoding/binary"

// The ring-0 stub is for hypervisors that, unlike WHP, cannot make guest
// exceptions exit to the host (KVM): the IDT points every exception vector at
// an entry that executes "out VECTOR, al", which exits with the vector as the
// port number. The CPU has pushed the user state on the per-vCPU ring-0 stack
// (TSS.RSP0) by then; the host reads and changes it there and lets the stub
// return to user mode with iretq.
//
// Each vCPU's stack top (RSP0) has the scratch slots above it and the frame
// below it, at fixed places: RSP0 is 16-byte aligned, so the CPU does not
// move it. Entries of vectors without an error code push a zero, so that the
// frame is the same for all.
//
//	RSP0+ScratchRAX    RAX while the stub needs the register
//	RSP0+ScratchCR2    CR2 of the last page fault
//	RSP0+ScratchRoot   CR3 to load before returning
//	RSP0+ScratchFlags  bit 0: load ScratchRoot (which also flushes the TLB)
//	RSP0-8             SS     \
//	RSP0-16            RSP     |
//	RSP0-24            RFLAGS  | iretq frame
//	RSP0-32            CS      |
//	RSP0-40            RIP    /
//	RSP0-48            error code
//
// The code page starts with the common return path (StubReturn), which runs
// with RSP = RSP0-48; the entries follow.

// Scratch slots, as offsets from RSP0.
const (
	ScratchFlags = 0
	ScratchRoot  = 8
	ScratchCR2   = 16
	ScratchRAX   = 24
	ScratchSize  = 64 // reserved above RSP0

	ScratchLoadRoot = 1 // ScratchFlags bit
)

// Frame slots, as offsets below RSP0.
const (
	FrameErr    = 48
	FrameRIP    = 40
	FrameCS     = 32
	FrameRFLAGS = 24
	FrameRSP    = 16
	FrameSS     = 8
)

// Selectors of the stub's GDT; the user ones are those of Linux.
const (
	KernelCS = 0x08
	KernelDS = 0x10
	UserDS   = 0x2B
	UserCS   = 0x33
	TSSSel   = 0x40
	GDTLimit = 0x4F
	TSSLimit = 0x67
)

// StubVectors is the number of IDT entries (the exceptions); software
// interrupts beyond them raise #GP, as INT 0x80 should without a 32-bit ABI.
const StubVectors = 32

// SyscallPort is what the SYSCALL entry (StubEntry(StubVectors), for
// LSTAR) reports. SYSCALL itself switches to ring 0 without an exception,
// leaving the user's RSP as it is, its RIP in RCX and RFLAGS in R11; the host
// moves them into the frame.
const SyscallPort = StubVectors

// Model specific registers for SYSCALL, and their values.
const (
	MSRStar   = 0xC000_0081
	MSRLstar  = 0xC000_0082
	MSRCstar  = 0xC000_0083
	MSRSfmask = 0xC000_0084

	// STAR: SYSCALL loads CS and SS from KernelCS (SYSRET, unused, would
	// take UserCS and UserDS as Linux has them).
	Star = KernelCS<<32 | (UserDS-8)<<48
	// SfmaskAll clears every flag that matters in ring 0 (IF, TF, DF, AC,
	// NT, IOPL...) on SYSCALL.
	SfmaskAll = 0x257FD5

	// EFERSyscall is EFER with SCE, for a guest with a SYSCALL entry.
	EFERSyscall = EFER | 1
)

const (
	// StubReturn is the offset of the common return path: with RSP at the
	// error code, it loads CR3 if asked to, drops the error code and returns.
	StubReturn = 0
	stubEntry  = 0x40 // vector 0's entry
	stubStride = 32
	IDTLimit   = StubVectors*16 - 1
)

// The return path; offsets of the instructions during which RAX holds the
// root instead of its value (saved in ScratchRAX).
var stubReturnCode = []byte{
	0xF6, 0x44, 0x24, 0x30, 0x01, // 00 test byte [rsp+48], 1    ; ScratchFlags
	0x74, 0x17, //                   05 jz 3e
	0x48, 0x89, 0x44, 0x24, 0x48, // 07 mov [rsp+72], rax       ; ScratchRAX
	0x48, 0x8B, 0x44, 0x24, 0x38, // 0c mov rax, [rsp+56]       ; ScratchRoot
	0x0F, 0x22, 0xD8, //             11 mov cr3, rax
	0x48, 0x8B, 0x44, 0x24, 0x48, // 14 mov rax, [rsp+72]
	0xC6, 0x44, 0x24, 0x30, 0x00, // 19 mov byte [rsp+48], 0
	0x48, 0x83, 0xC4, 0x08, //       1e add rsp, 8
	0x48, 0xCF, //                   22 iretq
}

const raxClobberedFrom, raxClobberedTo = 0x11, 0x14 // RIP in [from, to]

// HasErrorCode reports whether the CPU pushes an error code for vector v.
func HasErrorCode(v int) bool {
	switch v {
	case 8, 10, 11, 12, 13, 14, 17, 21, 29, 30:
		return true
	}
	return false
}

// StubEntry returns the offset of vector v's entry in the code page.
func StubEntry(v int) uint64 { return stubEntry + uint64(v)*stubStride }

// entryCode returns vector v's entry (or the SYSCALL entry) and the
// offset of its out instruction.
func entryCode(v int) ([]byte, int) {
	var b []byte
	switch {
	case v == SyscallPort:
	case v == 14:
		b = append(b,
			0x48, 0x89, 0x44, 0x24, 0x48, // mov [rsp+72], rax  ; ScratchRAX
			0x0F, 0x20, 0xD0, //             mov rax, cr2
			0x48, 0x89, 0x44, 0x24, 0x40, // mov [rsp+64], rax  ; ScratchCR2
			0x48, 0x8B, 0x44, 0x24, 0x48, // mov rax, [rsp+72]
		)
	case !HasErrorCode(v):
		b = append(b, 0x6A, 0x00) // push 0
	}
	out := len(b)
	b = append(b, 0xE6, byte(v)) // out v, al
	// jmp StubReturn; the host normally moves RIP there itself.
	rel := int32(StubReturn) - int32(StubEntry(v)) - int32(len(b)+5)
	b = append(b, 0xE9)
	b = binary.LittleEndian.AppendUint32(b, uint32(rel))
	return b, out
}

// StubCode returns the code page.
func StubCode() []byte {
	page := make([]byte, PageSize)
	for i := range page {
		page[i] = 0xCC // int3: a jump into padding faults in ring 0 and ends the VM
	}
	copy(page[StubReturn:], stubReturnCode)
	for v := 0; v <= SyscallPort; v++ {
		b, _ := entryCode(v)
		copy(page[StubEntry(v):], b)
	}
	return page
}

// StubPlace describes where in the code page a vCPU stopped.
type StubPlace struct {
	// Entering is set in an entry up to its out: an exception (or a
	// system call) was delivered and is still to be reported. Vector is its
	// number (SyscallPort).
	Entering bool
	Vector   int
	// RAXSaved is set if RAX holds a root and its value is in ScratchRAX.
	RAXSaved bool
}

// StubAt classifies offset off of the code page. Anywhere else than in an
// entry, the stub only returns, which it may as well start again with RSP at
// the error code.
func StubAt(off uint64) StubPlace {
	if off >= stubEntry && off < StubEntry(SyscallPort+1) {
		v := int((off - stubEntry) / stubStride)
		_, out := entryCode(v)
		if off-StubEntry(v) <= uint64(out) {
			return StubPlace{Entering: true, Vector: v}
		}
		return StubPlace{}
	}
	return StubPlace{RAXSaved: off >= raxClobberedFrom && off <= raxClobberedTo}
}

// IDT returns the interrupt descriptor table for a code page at codeVA.
// INT3 and INTO may be used at CPL 3, as on Linux.
func IDT(codeVA uint64) []byte {
	b := make([]byte, StubVectors*16)
	for v := 0; v < StubVectors; v++ {
		h := codeVA + StubEntry(v)
		dpl := byte(0)
		if v == 3 || v == 4 {
			dpl = 3
		}
		g := b[v*16:]
		binary.LittleEndian.PutUint16(g[0:], uint16(h))
		binary.LittleEndian.PutUint16(g[2:], KernelCS)
		g[4] = 0             // IST
		g[5] = 0x8E | dpl<<5 // present, 64-bit interrupt gate
		binary.LittleEndian.PutUint16(g[6:], uint16(h>>16))
		binary.LittleEndian.PutUint32(g[8:], uint32(h>>32))
	}
	return b
}

// GDT returns a global descriptor table with the kernel and user segments
// and a TSS at tssVA.
func GDT(tssVA uint64) []byte {
	b := make([]byte, GDTLimit+1)
	le := binary.LittleEndian
	le.PutUint64(b[KernelCS:], 0x00AF9B000000FFFF)  // 64-bit code, DPL 0
	le.PutUint64(b[KernelDS:], 0x00CF93000000FFFF)  // data, DPL 0
	le.PutUint64(b[UserDS&^3:], 0x00CFF3000000FFFF) // data, DPL 3
	le.PutUint64(b[UserCS&^3:], 0x00AFFB000000FFFF) // 64-bit code, DPL 3
	t := b[TSSSel:]
	le.PutUint16(t[0:], TSSLimit)
	le.PutUint16(t[2:], uint16(tssVA))
	t[4] = byte(tssVA >> 16)
	t[5] = 0x8B // present, busy 64-bit TSS
	t[7] = byte(tssVA >> 24)
	le.PutUint32(t[8:], uint32(tssVA>>32))
	return b
}

// TSS returns a 64-bit task state segment with stack rsp0 for ring 0 and no
// I/O permission bitmap (so that IN and OUT fault in user mode).
func TSS(rsp0 uint64) []byte {
	b := make([]byte, TSSLimit+1)
	binary.LittleEndian.PutUint64(b[4:], rsp0)
	binary.LittleEndian.PutUint16(b[0x66:], TSSLimit+1)
	return b
}
