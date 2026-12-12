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

// VectorTable returns a 2KB EL1 vector table in which every entry executes
// "hvc #index; eret". The host handles the exception during the hvc exit
// and edits ELR_EL1/SPSR_EL1/X regs before the guest erets back to EL0.
func VectorTable() []byte {
	b := make([]byte, VectorEntries*VectorStride)
	for i := 0; i < VectorEntries; i++ {
		off := i * VectorStride
		put32(b[off:], HVC(uint16(i)))
		put32(b[off+4:], ERET)
		for j := 8; j < VectorStride; j += 4 {
			put32(b[off+j:], BRK0)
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
