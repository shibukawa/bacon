package arm64

// Minimal instruction encoders used for the EL1 stub and tests.

func MOVZ(rd int, imm16 uint16, shift int) uint32 {
	return 0xD2800000 | uint32(shift/16)<<21 | uint32(imm16)<<5 | uint32(rd)
}

func MOVK(rd int, imm16 uint16, shift int) uint32 {
	return 0xF2800000 | uint32(shift/16)<<21 | uint32(imm16)<<5 | uint32(rd)
}

// ADR rd, pc+off
func ADR(rd int, off int32) uint32 {
	return 0x10000000 | uint32(off&3)<<29 | (uint32(off>>2)&0x7FFFF)<<5 | uint32(rd)
}

func SVC(imm uint16) uint32 { return 0xD4000001 | uint32(imm)<<5 }
func HVC(imm uint16) uint32 { return 0xD4000002 | uint32(imm)<<5 }

const (
	ERET = 0xD69F03E0
	NOP  = 0xD503201F
	ISB  = 0xD5033FDF
	BRK0 = 0xD4200000
)

// B branches by off bytes.
func B(off int32) uint32 { return 0x14000000 | uint32(off>>2)&0x03FFFFFF }

// Vector table layout.
const (
	VectorEntries = 16
	VectorStride  = 0x80
)

// Vector entry indexes (offset / 0x80).
const (
	VecCurSP0Sync   = 0
	VecCurSPxSync   = 4
	VecLowerA64Sync = 8
	VecLowerA64IRQ  = 9
	VecLowerA64FIQ  = 10
	VecLowerA64SErr = 11
)

// Per-vCPU scratch page offsets (addressed via TPIDR_EL1). The lower-EL
// synchronous vector stub fills these before the hvc so the host can read the
// trap cause from guest memory instead of a WHvGetVirtualProcessorRegisters
// round-trip.
const (
	ScratchESR  = 0
	ScratchELR  = 8
	ScratchSPSR = 16
	ScratchFAR  = 32

	// Requests for the post-hvc path (see VCPUVectors), written by the host
	// before it lets the stub continue.
	ScratchFlags = 40 // ResumeRet | ResumeFlush | ResumeRoot
	ScratchRet   = 48 // new X0
	ScratchRoot  = 56 // new TTBR0_EL1
)

// ScratchFlags bits.
const (
	ResumeFlush = 1 << 0 // invalidate the TLB and I-cache
	ResumeRet   = 1 << 1 // load X0 from ScratchRet
	ResumeRoot  = 1 << 2 // load TTBR0_EL1 from ScratchRoot
)

// fastSyncStub stashes ESR/ELR/SPSR/FAR into the scratch page (TPIDR_EL1)
// without disturbing the guest's X registers, then does hvc. The host sets
// the EL0 return state via SetRegs as before, so the post-hvc path is unused.
//
//	stp x0, x1, [sp, #-16]!    ; save two temps on the per-vCPU EL1 stack
//	mrs x0, tpidr_el1          ; x0 = scratch base
//	mrs x1, esr_el1 ; str x1, [x0, #0]
//	mrs x1, elr_el1 ; str x1, [x0, #8]
//	mrs x1, spsr_el1; str x1, [x0, #16]
//	mrs x1, far_el1 ; str x1, [x0, #32]
//	ldp x0, x1, [sp], #16      ; restore temps so the exit context has the args
//	hvc #8
var fastSyncStub = []uint32{
	0xA9BF07E0, // stp x0, x1, [sp, #-16]!
	0xD538D080, // mrs x0, tpidr_el1
	0xD5385201, // mrs x1, esr_el1
	0xF9000001, // str x1, [x0, #0]
	0xD5384021, // mrs x1, elr_el1
	0xF9000401, // str x1, [x0, #8]
	0xD5384001, // mrs x1, spsr_el1
	0xF9000801, // str x1, [x0, #16]
	0xD5386001, // mrs x1, far_el1
	0xF9001001, // str x1, [x0, #32]
	0xA8C107E0, // ldp x0, x1, [sp], #16
	HVC(VecLowerA64Sync),
}

// Per-vCPU vector page layout (VCPUVectors).
const (
	VCPUStubOff = 0x800              // lower-EL synchronous handler
	VCPUSiteOff = VCPUStubOff + 11*4 // its hvc
	VCPUPostOff = VCPUSiteOff + 4    // continues here once the hvc is patched
	VCPUSiteJmp = 0x14000000 | 1     // "b VCPUPostOff", stored at the site
	vcpuStubLen = 38
)

// VCPUVectors returns one vCPU's vector page: the table, whose lower-EL
// synchronous entry branches to a stub that stashes the trap cause like
// fastSyncStub and then does hvc at VCPUSiteOff.
//
// After the exit, WHP leaves PC at the hvc, so resuming normally takes a
// register write (WHvSetVirtualProcessorRegisters, ~6 us). Instead the host
// may store VCPUSiteJmp over the hvc (invalidating the I-cache line), put
// its requests in the scratch page and run the vCPU: the stub then
// continues after the hvc, restores the hvc for the next trap, applies
// the requests (new TTBR0, TLB flush, X0) and erets to ELR/SPSR. The page
// must be mapped writable and executable at EL1.
//
//	post: stp x1, x2, [sp, #-16]!
//	      stp x3, x4, [sp, #-16]!
//	      mrs x1, tpidr_el1
//	      adr x3, site
//	      ldr w2, hvcword
//	      str w2, [x3]                 ; re-arm the hvc
//	      dc cvau, x3 ; dsb ish ; ic ivau, x3 ; dsb ish
//	      ldr x4, [x1, #ScratchFlags]
//	      tbz w4, #2, 1f
//	      ldr x2, [x1, #ScratchRoot] ; msr ttbr0_el1, x2
//	1:    tbz w4, #0, 2f
//	      dsb nsh ; tlbi vmalle1 ; ic iallu ; dsb nsh
//	2:    isb
//	      tbz w4, #1, 3f
//	      ldr x0, [x1, #ScratchRet]
//	3:    ldp x3, x4, [sp], #16
//	      ldp x1, x2, [sp], #16
//	      eret
//	hvcword: hvc #8
//
// With fast, system calls go through the fast path first (fast.go).
func VCPUVectors(fast bool) []byte {
	b := VectorTable()
	b = append(b, make([]byte, 4096-len(b))...)
	stub := append(append([]uint32{}, fastSyncStub...), // 0-11, hvc at 11
		0xA9BF0BE1,              // 12 stp x1, x2, [sp, #-16]!
		0xA9BF13E3,              // 13 stp x3, x4, [sp, #-16]!
		0xD538D081,              // 14 mrs x1, tpidr_el1
		ADR(3, -16),             // 15 adr x3, site
		0x18000000|(37-16)<<5|2, // 16 ldr w2, hvcword
		0xB9000062,              // 17 str w2, [x3]
		0xD50B7B23,              // 18 dc cvau, x3
		0xD5033B9F,              // 19 dsb ish
		0xD50B7523,              // 20 ic ivau, x3
		0xD5033B9F,              // 21 dsb ish
		0xF9400000|ScratchFlags/8<<10|1<<5|4, // 22 ldr x4, [x1, #ScratchFlags]
		0x36000000|2<<19|(26-23)<<5|4,        // 23 tbz w4, #2, 26
		0xF9400000|ScratchRoot/8<<10|1<<5|2,  // 24 ldr x2, [x1, #ScratchRoot]
		0xD5182002,                         // 25 msr ttbr0_el1, x2
		0x36000000|0<<19|(31-26)<<5|4,      // 26 tbz w4, #0, 31
		0xD503379F,                         // 27 dsb nsh
		0xD508871F,                         // 28 tlbi vmalle1
		0xD508751F,                         // 29 ic iallu
		0xD503379F,                         // 30 dsb nsh
		ISB,                                // 31
		0x36000000|1<<19|(34-32)<<5|4,      // 32 tbz w4, #1, 34
		0xF9400000|ScratchRet/8<<10|1<<5|0, // 33 ldr x0, [x1, #ScratchRet]
		0xA8C113E3,                         // 34 ldp x3, x4, [sp], #16
		0xA8C10BE1,                         // 35 ldp x1, x2, [sp], #16
		ERET,                               // 36
		HVC(VecLowerA64Sync),               // 37 hvcword
	)
	if len(stub) != vcpuStubLen {
		panic("arm64: vcpu stub layout changed")
	}
	copy(b[VCPUStubOff:], Words(stub...))
	entry, to := VecLowerA64Sync*VectorStride, VCPUStubOff
	if fast {
		code, fixup := fastCode()
		if VCPUFastOff+4*len(code) > len(b) || VCPUStubOff+4*vcpuStubLen > VCPUFastOff {
			panic("arm64: the fast path does not fit")
		}
		copy(b[VCPUFastOff:], Words(code...))
		to = VCPUFastOff
		cur := VecCurSPxSync * VectorStride
		put32(b[cur:], B(int32(fixup-cur)))
		for j := cur + 4; j < cur+VectorStride; j += 4 {
			put32(b[j:], BRK0)
		}
	}
	put32(b[entry:], B(int32(to-entry)))
	for j := entry + 4; j < entry+VectorStride; j += 4 {
		put32(b[j:], BRK0)
	}
	return b
}

// VectorTable returns a 2KB EL1 vector table. The lower-EL synchronous entry
// (syscalls and faults from EL0) uses fastSyncStub; every other entry executes
// "hvc #index; eret".
func VectorTable() []byte {
	b := make([]byte, VectorEntries*VectorStride)
	for i := 0; i < VectorEntries; i++ {
		off := i * VectorStride
		if i == VecLowerA64Sync {
			copy(b[off:], Words(fastSyncStub...))
		} else {
			put32(b[off:], HVC(uint16(i)))
			put32(b[off+4:], ERET)
			for j := 8; j < VectorStride; j += 4 {
				put32(b[off+j:], BRK0)
			}
		}
	}
	return b
}

func put32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

// Words encodes instructions little-endian.
func Words(ins ...uint32) []byte {
	b := make([]byte, 4*len(ins))
	for i, v := range ins {
		put32(b[4*i:], v)
	}
	return b
}

// ESR_EL1 exception classes.
const (
	ECUnknown     = 0x00
	ECWFx         = 0x01
	ECFPAccess    = 0x07
	ECIllegal     = 0x0E
	ECSVC64       = 0x15
	ECSysReg      = 0x18
	ECIAbortLower = 0x20
	ECIAbortSame  = 0x21
	ECPCAlign     = 0x22
	ECDAbortLower = 0x24
	ECDAbortSame  = 0x25
	ECSPAlign     = 0x26
	ECFP64        = 0x2C
	ECBreakLower  = 0x30
	ECStepLower   = 0x32
	ECWatchLower  = 0x34
	ECBRK64       = 0x3C
)

func ESRClass(esr uint64) uint32 { return uint32(esr>>26) & 0x3F }

// Data/instruction abort ISS helpers.
func AbortWnR(esr uint64) bool   { return esr&(1<<6) != 0 }
func AbortFSC(esr uint64) uint32 { return uint32(esr & 0x3F) }

// FSC groups.
func FSCIsTranslation(fsc uint32) bool { return fsc&0x3C == 0x04 }
func FSCIsPermission(fsc uint32) bool  { return fsc&0x3C == 0x0C }
func FSCIsAccessFlag(fsc uint32) bool  { return fsc&0x3C == 0x08 }
