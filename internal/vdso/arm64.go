package vdso

import "fmt"

// The vvar page, mapped read-only one page below the vDSO. The host
// updates it under a sequence lock: seq is odd while it writes.
//
//	ns(counter) = monoBase + (counter - cntBase) * mult >> shift  (128-bit product)
//	CLOCK_MONOTONIC, _RAW, _COARSE, CLOCK_BOOTTIME = ns
//	CLOCK_REALTIME, _COARSE                        = ns + realOff
//
// While mode is non-zero the functions make the system call instead.
const (
	VvarSeq      = 0  // uint32
	VvarMode     = 4  // uint32: 0 = use the counter, else system call
	VvarCntBase  = 8  // uint64, guest counter units
	VvarMonoBase = 16 // uint64 ns
	VvarRealOff  = 24 // int64 ns, REALTIME - MONOTONIC
	VvarMult     = 32 // uint64
	VvarShift    = 40 // uint32, 1..63
)

// fastClocks are the clock ids the vDSO answers itself (bit per id):
// REALTIME 0, MONOTONIC 1, MONOTONIC_RAW 4, REALTIME_COARSE 5,
// MONOTONIC_COARSE 6, BOOTTIME 7.
const fastClocks = 1<<0 | 1<<1 | 1<<4 | 1<<5 | 1<<6 | 1<<7

// IsFastClock reports whether the vDSO handles clock id itself.
func IsFastClock(id int) bool { return id >= 0 && id < 8 && fastClocks&(1<<id) != 0 }

// IsRealtimeClock reports whether a fast clock counts from the epoch.
func IsRealtimeClock(id int) bool { return id == 0 || id == 5 }

// arm64 system call numbers used by the fallbacks.
const (
	nrClockGettime = 113
	nrClockGetres  = 114
	nrGettimeofday = 169
	nrRtSigreturn  = 139
)

// asm is a tiny AArch64 assembler with forward and backward labels.
type asm struct {
	code   []uint32
	labels map[string]int
	fixups []fixup
}

type fixup struct {
	at    int
	label string
	enc   func(off int32) uint32 // instruction with word offset (bytes/4) filled in
}

func (a *asm) emit(ins ...uint32) { a.code = append(a.code, ins...) }
func (a *asm) label(name string) {
	if a.labels == nil {
		a.labels = map[string]int{}
	}
	a.labels[name] = len(a.code)
}
func (a *asm) pc() int { return len(a.code) * 4 }
func (a *asm) ref(label string, enc func(int32) uint32) {
	a.fixups = append(a.fixups, fixup{len(a.code), label, enc})
	a.emit(0)
}

func (a *asm) bytes() ([]byte, error) {
	for _, f := range a.fixups {
		t, ok := a.labels[f.label]
		if !ok {
			return nil, fmt.Errorf("vdso: undefined label %s", f.label)
		}
		a.code[f.at] = f.enc(int32(t - f.at))
	}
	b := make([]byte, 4*len(a.code))
	for i, w := range a.code {
		b[4*i] = byte(w)
		b[4*i+1] = byte(w >> 8)
		b[4*i+2] = byte(w >> 16)
		b[4*i+3] = byte(w >> 24)
	}
	return b, nil
}

// Registers.
const (
	x0  = 0
	x1  = 1
	x2  = 2
	x3  = 3
	x4  = 4
	x5  = 5
	x6  = 6
	x7  = 7
	x8  = 8
	x9  = 9
	x10 = 10
	x11 = 11
	x12 = 12
	x13 = 13
	x14 = 14
	x15 = 15
	x16 = 16
	x17 = 17
	zr  = 31
)

// Condition codes.
const (
	condEQ = 0
	condNE = 1
	condHI = 8
)

// Encodings (64-bit forms unless the name ends in W).
func movz(rd int, imm uint16, shift int) uint32 {
	return 0xD2800000 | uint32(shift/16)<<21 | uint32(imm)<<5 | uint32(rd)
}
func movk(rd int, imm uint16, shift int) uint32 {
	return 0xF2800000 | uint32(shift/16)<<21 | uint32(imm)<<5 | uint32(rd)
}
func movzW(rd int, imm uint16) uint32 { return 0x52800000 | uint32(imm)<<5 | uint32(rd) }
func adr(rd int, off int32) uint32 {
	return 0x10000000 | uint32(off&3)<<29 | uint32(off>>2&0x7FFFF)<<5 | uint32(rd)
}
func cmpImmW(rn int, imm uint16) uint32 { return 0x7100001F | uint32(imm&0xFFF)<<10 | uint32(rn)<<5 }
func cmpW(rn, rm int) uint32            { return 0x6B00001F | uint32(rm)<<16 | uint32(rn)<<5 }

// ccmpImmW: if cond then flags = compare(rn, imm) else flags = nzcv.
func ccmpImmW(rn int, imm uint8, nzcv uint8, cond uint32) uint32 {
	return 0x7A400800 | uint32(imm&31)<<16 | cond<<12 | uint32(rn)<<5 | uint32(nzcv&15)
}
func bcond(cond uint32) func(int32) uint32 {
	return func(off int32) uint32 { return 0x54000000 | uint32(off&0x7FFFF)<<5 | cond }
}
func tbz(rt int, bit uint) func(int32) uint32 {
	return func(off int32) uint32 {
		return 0x36000000 | uint32(bit>>5)<<31 | uint32(bit&31)<<19 | uint32(off&0x3FFF)<<5 | uint32(rt)
	}
}
func tbnz(rt int, bit uint) func(int32) uint32 {
	return func(off int32) uint32 {
		return 0x37000000 | uint32(bit>>5)<<31 | uint32(bit&31)<<19 | uint32(off&0x3FFF)<<5 | uint32(rt)
	}
}
func cbnzW(rt int) func(int32) uint32 {
	return func(off int32) uint32 { return 0x35000000 | uint32(off&0x7FFFF)<<5 | uint32(rt) }
}
func cbnz(rt int) func(int32) uint32 {
	return func(off int32) uint32 { return 0xB5000000 | uint32(off&0x7FFFF)<<5 | uint32(rt) }
}
func cbz(rt int) func(int32) uint32 {
	return func(off int32) uint32 { return 0xB4000000 | uint32(off&0x7FFFF)<<5 | uint32(rt) }
}
func lsrvW(rd, rn, rm int) uint32 { return 0x1AC02400 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func lsrv(rd, rn, rm int) uint32  { return 0x9AC02400 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func lslv(rd, rn, rm int) uint32  { return 0x9AC02000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func ldarW(rt, rn int) uint32     { return 0x88DFFC00 | uint32(rn)<<5 | uint32(rt) }
func ldrW(rt, rn int, off int) uint32 {
	return 0xB9400000 | uint32(off/4)<<10 | uint32(rn)<<5 | uint32(rt)
}
func ldrX(rt, rn int, off int) uint32 {
	return 0xF9400000 | uint32(off/8)<<10 | uint32(rn)<<5 | uint32(rt)
}
func subW(rd, rn, rm int) uint32  { return 0x4B000000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func sub(rd, rn, rm int) uint32   { return 0xCB000000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func add(rd, rn, rm int) uint32   { return 0x8B000000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func orr(rd, rn, rm int) uint32   { return 0xAA000000 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func mul(rd, rn, rm int) uint32   { return 0x9B007C00 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func umulh(rd, rn, rm int) uint32 { return 0x9BC07C00 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func udiv(rd, rn, rm int) uint32  { return 0x9AC00800 | uint32(rm)<<16 | uint32(rn)<<5 | uint32(rd) }
func msub(rd, rn, rm, ra int) uint32 {
	return 0x9B008000 | uint32(rm)<<16 | uint32(ra)<<10 | uint32(rn)<<5 | uint32(rd)
}
func csel(rd, rn, rm int, c uint32) uint32 {
	return 0x9A800000 | uint32(rm)<<16 | c<<12 | uint32(rn)<<5 | uint32(rd)
}
func stp(rt, rt2, rn int) uint32 { return 0xA9000000 | uint32(rt2)<<10 | uint32(rn)<<5 | uint32(rt) }

const (
	isb      = 0xD5033FDF
	dmbIshld = 0xD50339BF
	ret      = 0xD65F03C0
	svc0     = 0xD4000001
)

func mrsCntvct(rt int) uint32 { return 0xD53BE040 | uint32(rt) }

// vvarAddr loads the vvar page address: one page below the image start.
func (a *asm) vvarAddr(rd, textOff int) {
	a.emit(adr(rd, int32(-(PageSize + textOff + a.pc()))))
}

// readNS emits the sequence-locked read of the clock into x10 (ns). x2
// holds the vvar address. If realtime is the register number of a W
// register holding a clock id, REALTIME is chosen for ids 0 and 5; -1
// means always REALTIME. Jumps to fallback in system call mode.
// Clobbers x3-x17 except x0/x1.
func (a *asm) readNS(prefix string, clockReg int, fallback string) {
	a.label(prefix + "retry")
	a.emit(ldarW(x3, x2))
	a.ref(prefix+"retry", tbnz(x3, 0))
	a.emit(ldrW(x4, x2, VvarMode))
	a.ref(fallback, cbnzW(x4))
	a.emit(
		isb,
		mrsCntvct(x5),
		ldrX(x6, x2, VvarCntBase),
		ldrX(x7, x2, VvarMult),
		ldrW(x8, x2, VvarShift),
		sub(x5, x5, x6),
		mul(x10, x5, x7),
		umulh(x11, x5, x7),
		lsrv(x10, x10, x8),
		movzW(x12, 64),
		subW(x12, x12, x8),
		lslv(x11, x11, x12),
		orr(x10, x10, x11),
		ldrX(x13, x2, VvarMonoBase),
		ldrX(x14, x2, VvarRealOff),
	)
	if clockReg >= 0 {
		a.emit(
			cmpImmW(clockReg, 0),
			ccmpImmW(clockReg, 5, 4, condNE), // id == 0 or id == 5 -> EQ
			csel(x14, x14, zr, condEQ),
		)
	}
	a.emit(
		add(x10, x10, x13),
		add(x10, x10, x14),
		dmbIshld,
		ldrW(x15, x2, VvarSeq),
		cmpW(x15, x3),
	)
	a.ref(prefix+"retry", bcond(condNE))
}

// checkClock jumps to fallback unless clock id in w0 is a fast clock.
func (a *asm) checkClock(fallback string) {
	a.emit(cmpImmW(x0, 7))
	a.ref(fallback, bcond(condHI))
	a.emit(movzW(x9, fastClocks), lsrvW(x9, x9, x0))
	a.ref(fallback, tbz(x9, 0))
}

// BuildARM64 returns the arm64 vDSO. The vvar page must be mapped right
// below it. Exported: __kernel_clock_gettime, __kernel_gettimeofday,
// __kernel_clock_getres and __kernel_rt_sigreturn (the signal return
// trampoline), version LINUX_2.6.39 as on Linux.
func BuildARM64() (*Image, error) {
	const textOff = 0x400
	var a asm
	var syms []Symbol
	start := func(name string) int {
		for a.pc()%16 != 0 {
			a.emit(0xD503201F) // nop
		}
		a.label(name)
		return a.pc()
	}
	end := func(name string, at int) { syms = append(syms, Symbol{name, at, a.pc() - at}) }

	// int clock_gettime(clockid_t id, struct timespec *ts)
	at := start("cgt")
	a.checkClock("cgt_sys")
	a.vvarAddr(x2, textOff)
	a.readNS("cgt_", x0, "cgt_sys")
	a.emit(
		movz(x16, 0xCA00, 0), movk(x16, 0x3B9A, 16), // 1e9
		udiv(x17, x10, x16),
		msub(x3, x17, x16, x10),
		stp(x17, x3, x1),
		movz(x0, 0, 0),
		ret,
	)
	a.label("cgt_sys")
	a.emit(movz(x8, nrClockGettime, 0), svc0, ret)
	end("__kernel_clock_gettime", at)

	// int gettimeofday(struct timeval *tv, struct timezone *tz)
	at = start("gtod")
	a.ref("gtod_sys", cbnz(x1)) // timezone wanted: let the kernel fill it
	a.ref("gtod_done", cbz(x0))
	a.vvarAddr(x2, textOff)
	a.readNS("gtod_", -1, "gtod_sys")
	a.emit(
		movz(x16, 0xCA00, 0), movk(x16, 0x3B9A, 16),
		udiv(x17, x10, x16),
		msub(x3, x17, x16, x10),
		movz(x16, 1000, 0),
		udiv(x3, x3, x16),
		stp(x17, x3, x0),
	)
	a.label("gtod_done")
	a.emit(movz(x0, 0, 0), ret)
	a.label("gtod_sys")
	a.emit(movz(x8, nrGettimeofday, 0), svc0, ret)
	end("__kernel_gettimeofday", at)

	// int clock_getres(clockid_t id, struct timespec *res): 1 ns.
	at = start("res")
	a.checkClock("res_sys")
	a.ref("res_done", cbz(x1))
	a.emit(movz(x9, 1, 0), stp(zr, x9, x1))
	a.label("res_done")
	a.emit(movz(x0, 0, 0), ret)
	a.label("res_sys")
	a.emit(movz(x8, nrClockGetres, 0), svc0, ret)
	end("__kernel_clock_getres", at)

	// Signal return trampoline.
	at = start("sigret")
	a.emit(movz(x8, nrRtSigreturn, 0), svc0)
	end("__kernel_rt_sigreturn", at)

	code, err := a.bytes()
	if err != nil {
		return nil, err
	}
	return Build(183 /* EM_AARCH64 */, "linux-vdso.so.1", "LINUX_2.6.39", code, syms, textOff)
}
