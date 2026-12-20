package arm64

import (
	"encoding/binary"
	"errors"
)

// The vector page for KVM. An hvc of the guest does not reach the host
// there: KVM answers it as a PSCI or SMCCC call. So the stub leaves the
// guest with a store to the exit page, which is mapped (MMIOExitVA) at a
// guest physical address that has no memory, as KVM_EXIT_MMIO. The offset
// in the page is 8 times the vector that "hvc #vector" would report. Once
// the host has completed the access, the vCPU is after the store.
//
// The store needs a register for the address: X1. So at the exit of the
// lower-EL synchronous stub, X1 holds the address, and the user's X1 is in
// the scratch page (ScratchX + 8), where the post-exit path loads it from.
// The stub also saves X0 to X8 there, so that the host can read the
// arguments of a system call without asking for registers.

// ScratchX is where the stub saves X0 to X8 at its exit (72 bytes).
const ScratchX = 0x80

// Layout of the stub (MMIOVectors) in the vector page.
const (
	mmioStubLen = 40 // with the exit page's address, the last two words
	mmioReports = VCPUStubOff + 4*mmioStubLen
)

// MMIOVectors rewrites a vector page of VCPUVectors (with AddFast or not)
// for KVM: the lower-EL synchronous stub is replaced by one that exits with
// a store to the page at exitVA, and every other hvc by a branch to code
// that stores to it at the offset of its vector.
//
//	      stp x0, x1, [sp, #-16]!
//	      mrs x0, tpidr_el1              ; ESR, ELR, SPSR, FAR as fastSyncStub
//	      ...
//	      stp x2, x3, [x0, #ScratchX+16] ; and X2 to X8
//	      stp x4, x5, [x0, #ScratchX+32]
//	      stp x6, x7, [x0, #ScratchX+48]
//	      str x8, [x0, #ScratchX+64]
//	      ldp x2, x3, [sp], #16           ; X0 and X1
//	      stp x2, x3, [x0, #ScratchX]
//	      ldp x2, x3, [x0, #ScratchX+16]
//	      ldr x0, [x0, #ScratchX]
//	      ldr x1, exit
//	      str xzr, [x1, #8*VecLowerA64Sync] ; exit
//	post: stp x0, x2, [sp, #-16]!
//	      mrs x1, tpidr_el1
//	      ldr x2, [x1, #ScratchFlags]
//	      tbz w2, #2, 1f
//	      ldr x0, [x1, #ScratchRoot] ; msr ttbr0_el1, x0
//	1:    tbz w2, #0, 2f
//	      dsb nsh ; tlbi vmalle1 ; ic iallu ; dsb nsh
//	2:    isb
//	      tbz w2, #1, 3f
//	      ldr x0, [x1, #ScratchRet] ; str x0, [sp]
//	3:    ldp x0, x2, [sp], #16
//	      ldr x1, [x1, #ScratchX+8]
//	      eret
//	exit: .quad exitVA
func MMIOVectors(page []byte, exitVA uint64) error {
	le := binary.LittleEndian
	if len(page) != PageSize || le.Uint32(page[VCPUSiteOff:]) != HVC(VecLowerA64Sync) {
		return errors.New("arm64: not a vector page")
	}
	const sx = ScratchX
	stub := append(append([]uint32{}, fastSyncStub[:10]...), // 0-9: ESR, ELR, SPSR, FAR
		stpOff(2, 3, 0, sx+16),             // 10
		stpOff(4, 5, 0, sx+32),             // 11
		stpOff(6, 7, 0, sx+48),             // 12
		strOff(8, 0, sx+64),                // 13
		0xA8C10FE2,                         // 14 ldp x2, x3, [sp], #16
		stpOff(2, 3, 0, sx),                // 15
		ldpOff(2, 3, 0, sx+16),             // 16
		ldrOff(0, 0, sx),                   // 17
		ldrLit(1, 38-18),                   // 18 ldr x1, exit
		strOff(31, 1, 8*VecLowerA64Sync),   // 19 str xzr, [x1, #64]
		0xA9BF0BE0,                         // 20 stp x0, x2, [sp, #-16]!
		0xD538D081,                         // 21 mrs x1, tpidr_el1
		ldrOff(2, 1, ScratchFlags),         // 22
		tbz(2, 2, 26-23),                   // 23
		ldrOff(0, 1, ScratchRoot),          // 24
		0xD5182000,                         // 25 msr ttbr0_el1, x0
		tbz(2, 0, 31-26),                   // 26
		0xD503379F,                         // 27 dsb nsh
		0xD508871F,                         // 28 tlbi vmalle1
		0xD508751F,                         // 29 ic iallu
		0xD503379F,                         // 30 dsb nsh
		ISB,                                // 31
		tbz(2, 1, 35-32),                   // 32
		ldrOff(0, 1, ScratchRet),           // 33
		0xF90003E0,                         // 34 str x0, [sp]
		0xA8C10BE0,                         // 35 ldp x0, x2, [sp], #16
		ldrOff(1, 1, sx+8),                 // 36
		ERET,                               // 37
		uint32(exitVA), uint32(exitVA>>32), // 38, 39 exit
	)
	if len(stub) != mmioStubLen || VCPUStubOff%8 != 0 {
		panic("arm64: MMIO stub layout changed")
	}
	clear(page[VCPUStubOff : VCPUStubOff+4*max(vcpuStubLen, mmioStubLen)])
	copy(page[VCPUStubOff:], Words(stub...))
	// Every other hvc: in the vector table and in the fast path.
	for _, r := range [][2]int{{0, VCPUStubOff}, {VCPUFastOff, PageSize}} {
		for off := r[0]; off < r[1]; off += 4 {
			w := le.Uint32(page[off:])
			if w&0xFFE0001F != 0xD4000002 {
				continue
			}
			vec := int(w >> 5 & 0xFFFF)
			if vec >= VectorEntries {
				return errors.New("arm64: unexpected hvc in a vector page")
			}
			at := mmioReports + 12*vec
			if at+12 > VCPUFastOff {
				return errors.New("arm64: no room for the MMIO exits")
			}
			// ldr x1, exit ; str xzr, [x1, #8*vec] ; brk #0
			lit := VCPUStubOff + 4*38
			put32(page[at:], ldrLit(1, int32(lit-at)/4))
			put32(page[at+4:], strOff(31, 1, 8*vec))
			put32(page[at+8:], BRK0)
			put32(page[off:], B(int32(at-off)))
		}
	}
	return nil
}

// The post-exit path of the stub: words 20 (after the exit) to 37 (eret).
const (
	mmioPost   = 20
	mmioPushed = 21 // from here to the ldp at 35, X0 and X2 are on the stack
	mmioPopped = 36
	mmioEret   = 37
)

// MMIOPost tells where in the post-exit path of MMIOVectors a vCPU is that
// stopped at offset off of its vector page: in reports whether it is in the
// path (and has not returned yet), pushed whether the path has X0 and X2 on
// the stack, at SP. The path can start again from its beginning once they
// are back: what it does twice comes out the same.
func MMIOPost(off uint64) (in, pushed bool) {
	if off < VCPUStubOff+4*mmioPost || off > VCPUStubOff+4*mmioEret || off%4 != 0 {
		return false, false
	}
	i := (off - VCPUStubOff) / 4
	return true, i >= mmioPushed && i < mmioPopped
}

// stpOff is "stp xt, xt2, [xn, #off]".
func stpOff(t, t2, n, off int) uint32 {
	return 0xA9000000 | uint32(off/8&0x7F)<<15 | uint32(t2)<<10 | uint32(n)<<5 | uint32(t)
}

// ldpOff is "ldp xt, xt2, [xn, #off]".
func ldpOff(t, t2, n, off int) uint32 { return stpOff(t, t2, n, off) | 1<<22 }

// strOff is "str xt, [xn, #off]".
func strOff(t, n, off int) uint32 {
	return 0xF9000000 | uint32(off/8)<<10 | uint32(n)<<5 | uint32(t)
}

// ldrOff is "ldr xt, [xn, #off]".
func ldrOff(t, n, off int) uint32 { return strOff(t, n, off) | 1<<22 }

// ldrLit is "ldr xt, label" with label words away.
func ldrLit(t int, words int32) uint32 { return 0x58000000 | uint32(words)&0x7FFFF<<5 | uint32(t) }

// tbz is "tbz wt, #bit, label" with label words away.
func tbz(t, bit int, words int32) uint32 {
	return 0x36000000 | uint32(bit)<<19 | uint32(words)&0x3FFF<<5 | uint32(t)
}
