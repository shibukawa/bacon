package a64

import (
	"math/bits"
)

// Register helpers. Register 31 is XZR, or SP where the encoding says so.

func (c *CPU) x(n uint32) uint64 { return c.X[n] } // X[31] stays 0

func (c *CPU) setX(n uint32, v uint64) {
	if n != 31 {
		c.X[n] = v
	}
}

func (c *CPU) xsp(n uint32) uint64 {
	if n == 31 {
		return c.SP
	}
	return c.X[n]
}

func (c *CPU) setXSP(n uint32, v uint64) {
	if n == 31 {
		c.SP = v
	} else {
		c.X[n] = v
	}
}

// setW writes a 32-bit result, zero-extended.
func (c *CPU) setR(n uint32, v uint64, sf bool) {
	if !sf {
		v = uint64(uint32(v))
	}
	c.setX(n, v)
}

func (c *CPU) setRSP(n uint32, v uint64, sf bool) {
	if !sf {
		v = uint64(uint32(v))
	}
	c.setXSP(n, v)
}

func (c *CPU) r(n uint32, sf bool) uint64 {
	if sf {
		return c.X[n]
	}
	return uint64(uint32(c.X[n]))
}

func (c *CPU) rsp(n uint32, sf bool) uint64 {
	v := c.xsp(n)
	if !sf {
		v = uint64(uint32(v))
	}
	return v
}

const (
	flagN = 1 << 31
	flagZ = 1 << 30
	flagC = 1 << 29
	flagV = 1 << 28
)

// addWithCarry returns x+y+carry and its NZCV flags for a 32 or 64-bit add.
func addWithCarry(x, y, carry uint64, sf bool) (uint64, uint64) {
	var res, nzcv uint64
	if sf {
		s, c1 := bits.Add64(x, y, carry)
		res = s
		if c1 != 0 {
			nzcv |= flagC
		}
		if (^(x^y)&(x^s))>>63 != 0 {
			nzcv |= flagV
		}
		if s>>63 != 0 {
			nzcv |= flagN
		}
	} else {
		x32, y32 := uint32(x), uint32(y)
		s, c1 := bits.Add32(x32, y32, uint32(carry))
		res = uint64(s)
		if c1 != 0 {
			nzcv |= flagC
		}
		if (^(x32^y32)&(x32^s))>>31 != 0 {
			nzcv |= flagV
		}
		if s>>31 != 0 {
			nzcv |= flagN
		}
	}
	if res == 0 {
		nzcv |= flagZ
	}
	return res, nzcv
}

// nz returns the N and Z flags of a logical result.
func nz(v uint64, sf bool) uint64 {
	var f uint64
	if !sf {
		v = uint64(uint32(v))
		if v>>31 != 0 {
			f |= flagN
		}
	} else if v>>63 != 0 {
		f |= flagN
	}
	if v == 0 {
		f |= flagZ
	}
	return f
}

// holds evaluates a condition code against NZCV.
func holds(cond uint32, nzcv uint64) bool {
	n, z, cf, v := nzcv&flagN != 0, nzcv&flagZ != 0, nzcv&flagC != 0, nzcv&flagV != 0
	var r bool
	switch cond >> 1 {
	case 0:
		r = z
	case 1:
		r = cf
	case 2:
		r = n
	case 3:
		r = v
	case 4:
		r = cf && !z
	case 5:
		r = n == v
	case 6:
		r = n == v && !z
	case 7:
		return true // AL and NV both execute
	}
	if cond&1 != 0 {
		r = !r
	}
	return r
}

func ones(n uint32) uint64 {
	if n >= 64 {
		return ^uint64(0)
	}
	return 1<<n - 1
}

func ror(v uint64, sh, width uint32) uint64 {
	sh %= width
	if width == 64 {
		return bits.RotateLeft64(v, -int(sh))
	}
	m := ones(width)
	v &= m
	return (v>>sh | v<<(width-sh)) & m
}

// replicate repeats the low esize bits of v over 64 bits.
func replicate(v uint64, esize uint32) uint64 {
	v &= ones(esize)
	for s := esize; s < 64; s *= 2 {
		v |= v << s
	}
	return v
}

// decodeBitMasks implements DecodeBitMasks for the logical immediates and
// the bitfield instructions.
func decodeBitMasks(n, imms, immr uint32, immediate bool, width uint32) (wmask, tmask uint64, ok bool) {
	l := bits.Len32((n<<6|(^imms&0x3F))&0x7F) - 1
	if l < 1 {
		return 0, 0, false
	}
	levels := uint32(1)<<l - 1
	if immediate && imms&levels == levels {
		return 0, 0, false
	}
	s := imms & levels
	r := immr & levels
	diff := (s - r) & levels
	esize := uint32(1) << l
	if esize > width {
		return 0, 0, false
	}
	welem := ones(s + 1)
	telem := ones(diff + 1)
	wmask = replicate(ror(welem, r, esize), esize)
	tmask = replicate(telem, esize)
	if width == 32 {
		wmask, tmask = uint64(uint32(wmask)), uint64(uint32(tmask))
	}
	return wmask, tmask, true
}

// shiftReg applies a shift (LSL, LSR, ASR, ROR) to a register operand.
func shiftReg(v uint64, typ, amount uint32, sf bool) uint64 {
	width := uint32(32)
	if sf {
		width = 64
	} else {
		v = uint64(uint32(v))
	}
	amount %= width
	switch typ {
	case 0:
		v <<= amount
	case 1:
		v >>= amount
	case 2:
		if sf {
			v = uint64(int64(v) >> amount)
		} else {
			v = uint64(uint32(int32(uint32(v)) >> amount))
		}
	case 3:
		v = ror(v, amount, width)
	}
	if !sf {
		v = uint64(uint32(v))
	}
	return v
}

// extendReg implements ExtendReg: option selects UXTB..SXTX, then a left
// shift of up to 4.
func extendReg(v uint64, option, shift uint32) uint64 {
	switch option {
	case 0:
		v = uint64(uint8(v))
	case 1:
		v = uint64(uint16(v))
	case 2:
		v = uint64(uint32(v))
	case 3:
	case 4:
		v = uint64(int64(int8(v)))
	case 5:
		v = uint64(int64(int16(v)))
	case 6:
		v = uint64(int64(int32(v)))
	case 7:
	}
	return v << shift
}

func signExtend(v uint64, bitsN uint32) uint64 {
	sh := 64 - bitsN
	return uint64(int64(v<<sh) >> sh)
}

// step executes one instruction. It returns false with c.exc set if the
// instruction took an exception; then PC is unchanged.
func (c *CPU) step(insn uint32) bool {
	switch op0 := insn >> 25 & 0xF; {
	case op0&0xE == 0x8:
		return c.dpImm(insn)
	case op0&0xE == 0xA:
		return c.branchSys(insn)
	case op0&0x5 == 0x4:
		return c.loadStore(insn)
	case op0&0x7 == 0x5:
		return c.dpReg(insn)
	case op0&0x7 == 0x7:
		return c.simdFP(insn)
	}
	return c.undefined(insn)
}

// Data processing, immediate.
func (c *CPU) dpImm(insn uint32) bool {
	sf := insn>>31 != 0
	rd := insn & 31
	rn := insn >> 5 & 31
	switch insn >> 23 & 7 {
	case 0, 1: // ADR, ADRP
		imm := signExtend(uint64(insn>>5&0x7FFFF)<<2|uint64(insn>>29&3), 21)
		if insn>>31 != 0 {
			c.setX(rd, c.PC&^0xFFF+imm<<12)
		} else {
			c.setX(rd, c.PC+imm)
		}
	case 2: // ADD/SUB immediate
		imm := uint64(insn >> 10 & 0xFFF)
		if insn>>22&1 != 0 {
			imm <<= 12
		}
		sub := insn>>30&1 != 0
		setFlags := insn>>29&1 != 0
		x := c.rsp(rn, sf)
		carry := uint64(0)
		if sub {
			imm = ^imm
			carry = 1
		}
		res, nzcv := addWithCarry(x, imm, carry, sf)
		if setFlags {
			c.NZCV = nzcv
			c.setR(rd, res, sf)
		} else {
			c.setRSP(rd, res, sf)
		}
	case 4: // logical immediate
		n := insn >> 22 & 1
		if !sf && n != 0 {
			return c.undefined(insn)
		}
		width := uint32(32)
		if sf {
			width = 64
		}
		imm, _, ok := decodeBitMasks(n, insn>>10&0x3F, insn>>16&0x3F, true, width)
		if !ok {
			return c.undefined(insn)
		}
		x := c.r(rn, sf)
		var res uint64
		switch insn >> 29 & 3 {
		case 0:
			res = x & imm
		case 1:
			res = x | imm
		case 2:
			res = x ^ imm
		case 3:
			res = x & imm
			c.NZCV = nz(res, sf)
			c.setR(rd, res, sf)
			c.PC += 4
			return true
		}
		c.setRSP(rd, res, sf)
	case 5: // move wide
		hw := insn >> 21 & 3
		if !sf && hw > 1 {
			return c.undefined(insn)
		}
		imm := uint64(insn>>5&0xFFFF) << (16 * hw)
		switch insn >> 29 & 3 {
		case 0: // MOVN
			c.setR(rd, ^imm, sf)
		case 2: // MOVZ
			c.setR(rd, imm, sf)
		case 3: // MOVK
			v := c.x(rd)&^(0xFFFF<<(16*hw)) | imm
			c.setR(rd, v, sf)
		default:
			return c.undefined(insn)
		}
	case 6: // bitfield
		n := insn >> 22 & 1
		if sf != (n != 0) {
			return c.undefined(insn)
		}
		width := uint32(32)
		if sf {
			width = 64
		}
		immr, imms := insn>>16&0x3F, insn>>10&0x3F
		if !sf && (immr > 31 || imms > 31) {
			return c.undefined(insn)
		}
		wmask, tmask, ok := decodeBitMasks(n, imms, immr, false, width)
		if !ok {
			return c.undefined(insn)
		}
		src := c.r(rn, sf)
		bot := ror(src, immr, width) & wmask
		var res uint64
		switch insn >> 29 & 3 {
		case 0: // SBFM
			top := uint64(0)
			if src>>imms&1 != 0 {
				top = ones(width)
			}
			res = top&^tmask | bot&tmask
		case 1: // BFM
			dst := c.r(rd, sf)
			bot = dst&^wmask | bot
			res = dst&^tmask | bot&tmask
		case 2: // UBFM
			res = bot & tmask
		default:
			return c.undefined(insn)
		}
		c.setR(rd, res, sf)
	case 7: // EXTR
		if insn>>29&3 != 0 || insn>>21&1 != 0 || (insn>>22&1 != 0) != sf {
			return c.undefined(insn)
		}
		lsb := insn >> 10 & 0x3F
		rm := insn >> 16 & 31
		if !sf && lsb > 31 {
			return c.undefined(insn)
		}
		hi, lo := c.r(rn, sf), c.r(rm, sf)
		var res uint64
		if sf {
			if lsb == 0 {
				res = lo
			} else {
				res = lo>>lsb | hi<<(64-lsb)
			}
		} else {
			res = (hi<<32 | lo) >> lsb
		}
		c.setR(rd, res, sf)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// Branches, exception generation, system instructions.
func (c *CPU) branchSys(insn uint32) bool {
	switch {
	case insn&0x7C000000 == 0x14000000: // B, BL
		off := signExtend(uint64(insn&0x03FFFFFF)<<2, 28)
		if insn>>31 != 0 {
			c.X[30] = c.PC + 4
		}
		c.PC += off
		return true
	case insn&0x7E000000 == 0x34000000: // CBZ, CBNZ
		sf := insn>>31 != 0
		v := c.r(insn&31, sf)
		if (v == 0) != (insn>>24&1 != 0) {
			c.PC += signExtend(uint64(insn>>5&0x7FFFF)<<2, 21)
		} else {
			c.PC += 4
		}
		return true
	case insn&0x7E000000 == 0x36000000: // TBZ, TBNZ
		bit := insn>>31<<5 | insn>>19&31
		set := c.X[insn&31]>>bit&1 != 0
		if set == (insn>>24&1 != 0) {
			c.PC += signExtend(uint64(insn>>5&0x3FFF)<<2, 16)
		} else {
			c.PC += 4
		}
		return true
	case insn&0xFF000000 == 0x54000000: // B.cond, BC.cond
		if holds(insn&15, c.NZCV) {
			c.PC += signExtend(uint64(insn>>5&0x7FFFF)<<2, 21)
		} else {
			c.PC += 4
		}
		return true
	case insn&0xFF000000 == 0xD4000000: // exception generation
		imm := uint16(insn >> 5)
		switch insn & 0x00E0001F {
		case 0x00000001: // SVC
			c.exc = Exception{Kind: ExcSVC, Imm: imm}
			return false
		case 0x00200000: // BRK
			c.exc = Exception{Kind: ExcBRK, Imm: imm}
			return false
		}
		return c.undefined(insn)
	case insn&0xFE000000 == 0xD6000000: // branch to register
		return c.branchReg(insn)
	case insn&0xFFC00000 == 0xD5000000: // system
		return c.system(insn)
	}
	return c.undefined(insn)
}

func (c *CPU) branchReg(insn uint32) bool {
	opc := insn >> 21 & 15
	op2 := insn >> 16 & 31
	op3 := insn >> 10 & 63
	op4 := insn & 31
	rn := insn >> 5 & 31
	if op2 != 31 || op3 != 0 {
		return c.undefined(insn) // pointer authentication variants
	}
	switch opc {
	case 0: // BR
		if op4 != 0 {
			return c.undefined(insn)
		}
		c.PC = c.x(rn)
	case 1: // BLR
		if op4 != 0 {
			return c.undefined(insn)
		}
		t := c.x(rn)
		c.X[30] = c.PC + 4
		c.PC = t
	case 2: // RET
		if op4 != 0 {
			return c.undefined(insn)
		}
		c.PC = c.x(rn)
	default:
		return c.undefined(insn)
	}
	return true
}

// Hints, barriers, system registers and cache maintenance.
func (c *CPU) system(insn uint32) bool {
	l := insn >> 21 & 1
	op0 := insn >> 19 & 3
	op1 := insn >> 16 & 7
	crn := insn >> 12 & 15
	crm := insn >> 8 & 15
	op2 := insn >> 5 & 7
	rt := insn & 31
	switch {
	case l == 0 && op0 == 0 && op1 == 3 && crn == 2 && rt == 31: // hints
		// NOP, YIELD, WFE, WFI, SEV, SEVL, ESB, PSB, TSB, CSDB, BTI, the
		// pointer authentication hints (no keys: they do nothing), ...
		c.PC += 4
		return true
	case l == 0 && op0 == 0 && op1 == 3 && crn == 3 && rt == 31: // barriers
		switch op2 {
		case 2: // CLREX
			c.exclValid = false
		case 4, 5, 6, 7: // DSB, DMB, ISB, SB
			fence()
		default:
			return c.undefined(insn)
		}
		c.PC += 4
		return true
	case op0 == 1: // SYS, SYSL
		if l != 0 || op1 != 3 || crn != 7 {
			return c.undefined(insn)
		}
		switch crm<<3 | op2 {
		case 4<<3 | 1: // DC ZVA
			va := c.x(rt) &^ 63
			if !c.checkWrite(va, 64) {
				c.exc.CM = false
				return false
			}
			for i := uint64(0); i < 64; i += 8 {
				c.store(va+i, 8, 0)
			}
		case 5<<3 | 1, // IC IVAU
			10<<3 | 1, // DC CVAC
			11<<3 | 1, // DC CVAU
			12<<3 | 1, // DC CVAP
			13<<3 | 1, // DC CVADP
			14<<3 | 1: // DC CIVAC
			// Nothing to do, but the address must be readable.
			if _, ok := c.translate(c.x(rt), PermRead); !ok {
				c.exc.CM = true
				c.exc.Write = false
				return false
			}
		default:
			return c.undefined(insn)
		}
		c.PC += 4
		return true
	case op0 >= 2: // MRS, MSR (register)
		return c.sysReg(insn, l != 0, op0, op1, crn, crm, op2, rt)
	case l == 0 && op0 == 0 && crn == 4 && rt == 31: // MSR (immediate)
		return c.sysRegTrap(insn)
	}
	return c.undefined(insn)
}

func (c *CPU) sysRegTrap(insn uint32) bool {
	c.exc = Exception{Kind: ExcSysReg, Insn: insn}
	return false
}

func (c *CPU) sysReg(insn uint32, read bool, op0, op1, crn, crm, op2, rt uint32) bool {
	key := op0<<14 | op1<<11 | crn<<7 | crm<<3 | op2
	const (
		nzcv     = 3<<14 | 3<<11 | 4<<7 | 2<<3 | 0
		fpcr     = 3<<14 | 3<<11 | 4<<7 | 4<<3 | 0
		fpsr     = 3<<14 | 3<<11 | 4<<7 | 4<<3 | 1
		tpidr    = 3<<14 | 3<<11 | 13<<7 | 0<<3 | 2
		tpidrro  = 3<<14 | 3<<11 | 13<<7 | 0<<3 | 3
		ctr      = 3<<14 | 3<<11 | 0<<7 | 0<<3 | 1
		dczid    = 3<<14 | 3<<11 | 0<<7 | 0<<3 | 7
		cntfrq   = 3<<14 | 3<<11 | 14<<7 | 0<<3 | 0
		cntpct   = 3<<14 | 3<<11 | 14<<7 | 0<<3 | 1
		cntvct   = 3<<14 | 3<<11 | 14<<7 | 0<<3 | 2
		cntpctss = 3<<14 | 3<<11 | 14<<7 | 0<<3 | 5
		cntvctss = 3<<14 | 3<<11 | 14<<7 | 0<<3 | 6
		midr     = 3<<14 | 0<<11 | 0<<7 | 0<<3 | 0
		dit      = 3<<14 | 3<<11 | 4<<7 | 2<<3 | 5
		ssbs     = 3<<14 | 3<<11 | 4<<7 | 2<<3 | 6
	)
	if read {
		var v uint64
		switch key {
		case nzcv:
			v = c.NZCV
		case fpcr:
			v = c.FPCR
		case fpsr:
			v = c.FPSR
		case tpidr:
			v = c.TPIDR
		case tpidrro:
			v = c.TPIDRRO
		case ctr:
			// 64-byte lines (DminLine, IminLine = 4 words << 4), PIPT
			// I-cache, IDC and DIC: no cleaning needed for coherence.
			v = 1<<31 | 3<<28 | 4<<16 | 3<<14 | 4
		case dczid:
			v = 4 // DC ZVA zeroes 64 bytes
		case cntfrq:
			v = c.Freq
		case cntpct, cntvct, cntpctss, cntvctss:
			if c.Counter != nil {
				v = c.Counter()
			}
		case midr:
			v = c.MIDR
		case dit, ssbs:
			v = 0
		default:
			if op0 == 3 && op1 == 0 && crn == 0 {
				// The ID registers that Linux lets EL0 read: report
				// nothing beyond HWCAP.
				v = 0
				break
			}
			return c.sysRegTrap(insn)
		}
		c.setX(rt, v)
		c.PC += 4
		return true
	}
	v := c.x(rt)
	switch key {
	case nzcv:
		c.NZCV = v & 0xF0000000
	case fpcr:
		c.FPCR = v & 0x07FF9F00
	case fpsr:
		c.FPSR = v & 0xF800009F
	case tpidr:
		c.TPIDR = v
	default:
		return c.sysRegTrap(insn)
	}
	c.PC += 4
	return true
}

// Data processing, register.
func (c *CPU) dpReg(insn uint32) bool {
	sf := insn>>31 != 0
	rd := insn & 31
	rn := insn >> 5 & 31
	rm := insn >> 16 & 31
	op1 := insn >> 28 & 1
	op2 := insn >> 21 & 15
	if op1 == 0 {
		if op2&8 == 0 { // logical (shifted register)
			if !sf && insn>>15&1 != 0 {
				return c.undefined(insn)
			}
			y := shiftReg(c.x(rm), insn>>22&3, insn>>10&0x3F, sf)
			if insn>>21&1 != 0 {
				y = ^y
				if !sf {
					y = uint64(uint32(y))
				}
			}
			x := c.r(rn, sf)
			var res uint64
			switch insn >> 29 & 3 {
			case 0:
				res = x & y
			case 1:
				res = x | y
			case 2:
				res = x ^ y
			case 3:
				res = x & y
				c.NZCV = nz(res, sf)
			}
			c.setR(rd, res, sf)
			c.PC += 4
			return true
		}
		sub := insn>>30&1 != 0
		setFlags := insn>>29&1 != 0
		var x, y uint64
		if op2&1 == 0 { // add/sub (shifted register)
			typ := insn >> 22 & 3
			amount := insn >> 10 & 0x3F
			if typ == 3 || (!sf && amount > 31) {
				return c.undefined(insn)
			}
			x = c.r(rn, sf)
			y = shiftReg(c.x(rm), typ, amount, sf)
		} else { // add/sub (extended register)
			if insn>>22&3 != 0 {
				return c.undefined(insn)
			}
			shift := insn >> 10 & 7
			if shift > 4 {
				return c.undefined(insn)
			}
			x = c.rsp(rn, sf)
			y = extendReg(c.x(rm), insn>>13&7, shift)
			if !sf {
				y = uint64(uint32(y))
			}
		}
		carry := uint64(0)
		if sub {
			y = ^y
			if !sf {
				y = uint64(uint32(y))
			}
			carry = 1
		}
		res, nzcv := addWithCarry(x, y, carry, sf)
		if setFlags {
			c.NZCV = nzcv
			c.setR(rd, res, sf)
		} else if op2&1 != 0 {
			c.setRSP(rd, res, sf)
		} else {
			c.setR(rd, res, sf)
		}
		c.PC += 4
		return true
	}
	switch {
	case op2 == 0: // ADC, SBC (and the flag manipulation ones: undefined)
		if insn>>10&0x3F != 0 {
			return c.undefined(insn)
		}
		x, y := c.r(rn, sf), c.r(rm, sf)
		if insn>>30&1 != 0 {
			y = ^y
			if !sf {
				y = uint64(uint32(y))
			}
		}
		res, nzcv := addWithCarry(x, y, c.NZCV>>29&1, sf)
		if insn>>29&1 != 0 {
			c.NZCV = nzcv
		}
		c.setR(rd, res, sf)
	case op2 == 2: // CCMN, CCMP
		if insn>>29&1 == 0 || insn>>10&1 != 0 || insn>>4&1 != 0 {
			return c.undefined(insn)
		}
		if holds(insn>>12&15, c.NZCV) {
			x := c.r(rn, sf)
			var y uint64
			if insn>>11&1 != 0 {
				y = uint64(rm) // imm5
			} else {
				y = c.r(rm, sf)
			}
			carry := uint64(0)
			if insn>>30&1 != 0 {
				y = ^y
				if !sf {
					y = uint64(uint32(y))
				}
				carry = 1
			}
			_, c.NZCV = addWithCarry(x, y, carry, sf)
		} else {
			c.NZCV = uint64(insn&15) << 28
		}
	case op2 == 4: // CSEL, CSINC, CSINV, CSNEG
		if insn>>29&1 != 0 || insn>>11&1 != 0 {
			return c.undefined(insn)
		}
		var res uint64
		if holds(insn>>12&15, c.NZCV) {
			res = c.x(rn)
		} else {
			res = c.x(rm)
			switch insn>>30&1<<1 | insn>>10&1 {
			case 1:
				res++
			case 2:
				res = ^res
			case 3:
				res = -res
			}
		}
		c.setR(rd, res, sf)
	case op2 == 6: // data processing (1 or 2 source)
		if insn>>30&1 != 0 {
			return c.dp1(insn, sf, rd, rn)
		}
		return c.dp2(insn, sf, rd, rn, rm)
	case op2&8 != 0: // data processing (3 source)
		return c.dp3(insn, sf, rd, rn, rm)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

func (c *CPU) dp1(insn uint32, sf bool, rd, rn uint32) bool {
	if insn>>29&1 != 0 || insn>>16&31 != 0 {
		return c.undefined(insn)
	}
	x := c.r(rn, sf)
	var res uint64
	switch insn >> 10 & 0x3F {
	case 0: // RBIT
		if sf {
			res = bits.Reverse64(x)
		} else {
			res = uint64(bits.Reverse32(uint32(x)))
		}
	case 1: // REV16
		res = (x&0x00FF00FF00FF00FF)<<8 | (x&0xFF00FF00FF00FF00)>>8
	case 2: // REV32 (64-bit), REV (32-bit)
		if sf {
			res = uint64(bits.ReverseBytes32(uint32(x))) | uint64(bits.ReverseBytes32(uint32(x>>32)))<<32
		} else {
			res = uint64(bits.ReverseBytes32(uint32(x)))
		}
	case 3: // REV (64-bit)
		if !sf {
			return c.undefined(insn)
		}
		res = bits.ReverseBytes64(x)
	case 4: // CLZ
		if sf {
			res = uint64(bits.LeadingZeros64(x))
		} else {
			res = uint64(bits.LeadingZeros32(uint32(x)))
		}
	case 5: // CLS: leading bits equal to the sign bit, not counting it
		if sf {
			res = uint64(bits.LeadingZeros64((x>>1^x)&(1<<63-1))) - 1
		} else {
			w := uint32(x)
			res = uint64(bits.LeadingZeros32((w>>1^w)&(1<<31-1))) - 1
		}
	default:
		return c.undefined(insn)
	}
	c.setR(rd, res, sf)
	c.PC += 4
	return true
}

func (c *CPU) dp2(insn uint32, sf bool, rd, rn, rm uint32) bool {
	if insn>>29&1 != 0 {
		return c.undefined(insn)
	}
	x, y := c.r(rn, sf), c.r(rm, sf)
	var res uint64
	opc := insn >> 10 & 0x3F
	switch opc {
	case 2: // UDIV
		if y != 0 {
			res = x / y
		}
	case 3: // SDIV
		if y != 0 {
			if sf {
				a, b := int64(x), int64(y)
				if a == -1<<63 && b == -1 {
					res = x
				} else {
					res = uint64(a / b)
				}
			} else {
				a, b := int32(x), int32(y)
				if a == -1<<31 && b == -1 {
					res = uint64(uint32(a))
				} else {
					res = uint64(uint32(a / b))
				}
			}
		}
	case 8, 9, 10, 11: // LSLV, LSRV, ASRV, RORV
		width := uint64(32)
		if sf {
			width = 64
		}
		res = shiftReg(x, opc&3, uint32(y%width), sf)
	case 16, 17, 18, 19, 20, 21, 22, 23: // CRC32, CRC32C
		if !c.Feat.CRC32 {
			return c.undefined(insn)
		}
		size := uint32(1) << (opc & 3)
		if (size == 8) != sf {
			return c.undefined(insn)
		}
		res = uint64(crc32Update(uint32(c.x(rn)), c.x(rm), size, opc&4 != 0))
		sf = false
	default:
		return c.undefined(insn)
	}
	c.setR(rd, res, sf)
	c.PC += 4
	return true
}

func (c *CPU) dp3(insn uint32, sf bool, rd, rn, rm uint32) bool {
	ra := insn >> 10 & 31
	op54 := insn >> 29 & 3
	op31 := insn >> 21 & 7
	o0 := insn >> 15 & 1
	if op54 != 0 {
		return c.undefined(insn)
	}
	var res uint64
	switch {
	case op31 == 0: // MADD, MSUB
		p := c.x(rn) * c.x(rm)
		if o0 == 0 {
			res = c.x(ra) + p
		} else {
			res = c.x(ra) - p
		}
	case sf && (op31 == 1 || op31 == 5): // SMADDL, SMSUBL, UMADDL, UMSUBL
		var p uint64
		if op31 == 1 {
			p = uint64(int64(int32(c.x(rn))) * int64(int32(c.x(rm))))
		} else {
			p = uint64(uint32(c.x(rn))) * uint64(uint32(c.x(rm)))
		}
		if o0 == 0 {
			res = c.x(ra) + p
		} else {
			res = c.x(ra) - p
		}
	case sf && op31 == 2 && o0 == 0: // SMULH
		hi, _ := bits.Mul64(c.x(rn), c.x(rm))
		a, b := int64(c.x(rn)), int64(c.x(rm))
		if a < 0 {
			hi -= uint64(b)
		}
		if b < 0 {
			hi -= uint64(a)
		}
		res = hi
	case sf && op31 == 6 && o0 == 0: // UMULH
		res, _ = bits.Mul64(c.x(rn), c.x(rm))
	default:
		return c.undefined(insn)
	}
	c.setR(rd, res, sf)
	c.PC += 4
	return true
}
