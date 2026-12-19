package a64

import (
	"math"
	"math/bits"
)

// Advanced SIMD. Vectors are unpacked into lanes, computed lane by lane
// and packed again.

type lanes [16]uint64

// get returns n lanes of esize bits of register r.
func (c *CPU) get(r uint32, esize uint32, n int) (v lanes) {
	for i := 0; i < n; i++ {
		v[i] = c.elem(r, i, esize)
	}
	return v
}

// put writes n lanes to register r, zeroing the rest of it.
func (c *CPU) put(r uint32, esize uint32, n int, v *lanes) {
	c.V[r] = [2]uint64{}
	for i := 0; i < n; i++ {
		c.setElem(r, i, esize, v[i]&ones(esize))
	}
}

// putHalf writes n lanes of esize bits to the lower half of r (upper zero)
// or, for the "2" variants, to the upper half (lower kept).
func (c *CPU) putHalf(r uint32, esize uint32, n int, v *lanes, upper bool) {
	if !upper {
		c.put(r, esize, n, v)
		return
	}
	lo := c.V[r][0]
	c.V[r] = [2]uint64{lo, 0}
	for i := 0; i < n; i++ {
		c.setElem(r, n+i, esize, v[i]&ones(esize))
	}
}

func (c *CPU) qc() { c.FPSR |= 1 << 27 }

func sx(v uint64, esize uint32) int64 { return int64(signExtend(v, esize)) }

// Saturation of a value computed exactly (in more bits than esize).
func (c *CPU) satS(v int64, esize uint32) uint64 {
	max := int64(1)<<(esize-1) - 1
	min := -max - 1
	if v > max {
		c.qc()
		return uint64(max) & ones(esize)
	}
	if v < min {
		c.qc()
		return uint64(min) & ones(esize)
	}
	return uint64(v) & ones(esize)
}

func (c *CPU) satU(v int64, esize uint32) uint64 {
	if v < 0 {
		c.qc()
		return 0
	}
	if uint64(v) > ones(esize) {
		c.qc()
		return ones(esize)
	}
	return uint64(v)
}

// 64-bit saturating arithmetic.
func (c *CPU) sqadd64(a, b uint64) uint64 {
	s := a + b
	if (^(a^b)&(a^s))>>63 != 0 {
		c.qc()
		if int64(a) < 0 {
			return 1 << 63
		}
		return 1<<63 - 1
	}
	return s
}

func (c *CPU) sqsub64(a, b uint64) uint64 {
	s := a - b
	if ((a^b)&(a^s))>>63 != 0 {
		c.qc()
		if int64(a) < 0 {
			return 1 << 63
		}
		return 1<<63 - 1
	}
	return s
}

func (c *CPU) uqadd64(a, b uint64) uint64 {
	s, carry := bits.Add64(a, b, 0)
	if carry != 0 {
		c.qc()
		return ^uint64(0)
	}
	return s
}

func (c *CPU) uqsub64(a, b uint64) uint64 {
	if a < b {
		c.qc()
		return 0
	}
	return a - b
}

func (c *CPU) sqadd(a, b uint64, esize uint32) uint64 {
	if esize == 64 {
		return c.sqadd64(a, b)
	}
	return c.satS(sx(a, esize)+sx(b, esize), esize)
}

func (c *CPU) sqsub(a, b uint64, esize uint32) uint64 {
	if esize == 64 {
		return c.sqsub64(a, b)
	}
	return c.satS(sx(a, esize)-sx(b, esize), esize)
}

func (c *CPU) uqadd(a, b uint64, esize uint32) uint64 {
	if esize == 64 {
		return c.uqadd64(a, b)
	}
	return c.satU(int64(a+b), esize)
}

func (c *CPU) uqsub(a, b uint64, esize uint32) uint64 {
	if esize == 64 {
		return c.uqsub64(a, b)
	}
	return c.satU(int64(a)-int64(b), esize)
}

// shiftElem shifts x (esize bits, signed or not) by the signed amount sh:
// left if positive, right if negative, optionally rounding and saturating
// (SSHL, USHL, SRSHL, URSHL, SQSHL, UQSHL, SQRSHL, UQRSHL).
func (c *CPU) shiftElem(x uint64, sh int64, esize uint32, signed, round, sat bool) uint64 {
	if sh >= 0 {
		if !sat {
			if sh >= int64(esize) {
				return 0
			}
			return x << uint(sh) & ones(esize)
		}
		if x&ones(esize) == 0 {
			return 0
		}
		if signed {
			v := sx(x, esize)
			if sh >= int64(esize) {
				if v < 0 {
					return c.satS(math.MinInt64, esize)
				}
				return c.satS(math.MaxInt64, esize)
			}
			r := v << uint(sh)
			if r>>uint(sh) != v || r>>(esize-1) != 0 && r>>(esize-1) != -1 {
				if v < 0 {
					return c.satS(math.MinInt64, esize)
				}
				return c.satS(math.MaxInt64, esize)
			}
			return uint64(r) & ones(esize)
		}
		x &= ones(esize)
		if sh >= int64(esize) || x>>(uint64(esize)-uint64(sh)) != 0 {
			c.qc()
			return ones(esize)
		}
		return x << uint(sh) & ones(esize)
	}
	n := -sh
	if signed {
		v := sx(x, esize)
		if n > int64(esize) {
			n = int64(esize)
		}
		var r int64
		if n >= 64 {
			r = v >> 63
		} else {
			r = v >> uint(n)
		}
		if round && n > 0 {
			if n <= 64 && (v>>uint(n-1))&1 != 0 {
				r++
			}
		}
		if sat {
			return c.satS(r, esize)
		}
		return uint64(r) & ones(esize)
	}
	x &= ones(esize)
	var r uint64
	if n < 64 {
		r = x >> uint(n)
	}
	if round && n > 0 && n <= 64 && x>>uint(n-1)&1 != 0 {
		r++
	}
	if sat && r > ones(esize) {
		c.qc()
		return ones(esize)
	}
	return r & ones(esize)
}

// simd decodes the Advanced SIMD data processing groups.
func (c *CPU) simd(insn uint32) bool {
	if insn>>31 != 0 {
		return c.undefined(insn)
	}
	scalar := insn>>28&1 != 0
	if scalar && insn>>30&1 == 0 {
		return c.undefined(insn)
	}
	switch {
	case insn&0x0F208400 == 0x0E008400:
		return c.threeSameExtra(insn, scalar)
	case insn&0x0F60C400 == 0x0E400400:
		return c.threeSameFP16(insn, scalar)
	case insn&0x0F7E0C00 == 0x0E780800:
		return c.twoMiscFP16(insn, scalar)
	case !scalar && insn&0x9FE08400 == 0x0E000400:
		return c.simdCopy(insn)
	case scalar && insn&0xDFE0FC00 == 0x5E000400:
		return c.scalarDup(insn)
	case insn&0x0F200400 == 0x0E200400:
		return c.threeSame(insn, scalar)
	case insn&0x0F3E0C00 == 0x0E200800:
		return c.twoMisc(insn, scalar)
	case insn&0x0F3E0C00 == 0x0E300800:
		if scalar {
			return c.scalarPairwise(insn)
		}
		return c.acrossLanes(insn)
	case insn&0x0F200C00 == 0x0E200000:
		return c.threeDiff(insn, scalar)
	case !scalar && insn&0xBF208C00 == 0x0E000800:
		return c.permute(insn)
	case !scalar && insn&0xBFE08C00 == 0x0E000000:
		return c.tbl(insn)
	case !scalar && insn&0xBFE08400 == 0x2E000000:
		return c.ext(insn)
	case insn&0x0F800400 == 0x0F000400:
		if insn>>19&15 == 0 {
			if scalar {
				return c.undefined(insn)
			}
			return c.modImm(insn)
		}
		return c.shiftImm(insn, scalar)
	case insn&0x0F000400 == 0x0F000000:
		return c.byElement(insn, scalar)
	}
	return c.undefined(insn)
}

// DUP, INS, UMOV, SMOV.
func (c *CPU) simdCopy(insn uint32) bool {
	q := insn>>30&1 != 0
	op := insn >> 29 & 1
	imm5 := insn >> 16 & 31
	imm4 := insn >> 11 & 15
	rn := insn >> 5 & 31
	rd := insn & 31
	sz := uint32(bits.TrailingZeros32(imm5))
	if sz > 3 {
		return c.undefined(insn)
	}
	esize := uint32(8) << sz
	idx := int(imm5 >> (sz + 1))
	if op == 1 { // INS (element)
		if !q {
			return c.undefined(insn)
		}
		v := c.elem(rn, int(imm4>>sz), esize)
		c.setElem(rd, idx, esize, v)
		c.PC += 4
		return true
	}
	switch imm4 {
	case 0, 1: // DUP (element), DUP (general)
		if sz == 3 && !q {
			return c.undefined(insn)
		}
		var v uint64
		if imm4 == 0 {
			v = c.elem(rn, idx, esize)
		} else {
			v = c.x(rn) & ones(esize)
		}
		n := 64 / int(esize)
		if q {
			n *= 2
		}
		var l lanes
		for i := 0; i < n; i++ {
			l[i] = v
		}
		c.put(rd, esize, n, &l)
	case 3: // INS (general)
		if !q {
			return c.undefined(insn)
		}
		c.setElem(rd, idx, esize, c.x(rn)&ones(esize))
	case 5, 7: // SMOV, UMOV
		v := c.elem(rn, idx, esize)
		if imm4 == 5 {
			if !q && sz >= 2 || q && sz == 3 {
				return c.undefined(insn)
			}
			v = signExtend(v, esize)
			if !q {
				v = uint64(uint32(v))
			}
			c.setX(rd, v)
		} else {
			if q != (sz == 3) {
				return c.undefined(insn)
			}
			c.setX(rd, v)
		}
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// DUP (element), scalar: MOV Vd.T[0] from an element.
func (c *CPU) scalarDup(insn uint32) bool {
	imm5 := insn >> 16 & 31
	sz := uint32(bits.TrailingZeros32(imm5))
	if sz > 3 || insn>>29&1 != 0 {
		return c.undefined(insn)
	}
	esize := uint32(8) << sz
	v := c.elem(insn>>5&31, int(imm5>>(sz+1)), esize)
	c.V[insn&31] = [2]uint64{v, 0}
	c.PC += 4
	return true
}

// UZP1, TRN1, ZIP1, UZP2, TRN2, ZIP2.
func (c *CPU) permute(insn uint32) bool {
	q := insn>>30&1 != 0
	size := insn >> 22 & 3
	if size == 3 && !q {
		return c.undefined(insn)
	}
	esize := uint32(8) << size
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	a := c.get(insn>>5&31, esize, n)
	b := c.get(insn>>16&31, esize, n)
	opc := insn >> 12 & 7
	part := int(opc >> 2)
	var r lanes
	switch opc & 3 {
	case 1: // UZP
		for i := 0; i < n/2; i++ {
			r[i] = a[2*i+part]
			r[n/2+i] = b[2*i+part]
		}
	case 2: // TRN
		for i := 0; i < n/2; i++ {
			r[2*i] = a[2*i+part]
			r[2*i+1] = b[2*i+part]
		}
	case 3: // ZIP
		base := part * n / 2
		for i := 0; i < n/2; i++ {
			r[2*i] = a[base+i]
			r[2*i+1] = b[base+i]
		}
	default:
		return c.undefined(insn)
	}
	c.put(insn&31, esize, n, &r)
	c.PC += 4
	return true
}

// TBL, TBX.
func (c *CPU) tbl(insn uint32) bool {
	q := insn>>30&1 != 0
	rm := insn >> 16 & 31
	regs := int(insn>>13&3) + 1
	tbx := insn>>12&1 != 0
	rn := insn >> 5 & 31
	rd := insn & 31
	n := 8
	if q {
		n = 16
	}
	var table [64]byte
	for i := 0; i < regs; i++ {
		r := (rn + uint32(i)) % 32
		for j := 0; j < 16; j++ {
			table[16*i+j] = byte(c.elem(r, j, 8))
		}
	}
	idx := c.get(rm, 8, n)
	old := c.get(rd, 8, n)
	var out lanes
	for i := 0; i < n; i++ {
		if int(idx[i]) < 16*regs {
			out[i] = uint64(table[idx[i]])
		} else if tbx {
			out[i] = old[i]
		}
	}
	c.put(rd, 8, n, &out)
	c.PC += 4
	return true
}

func (c *CPU) ext(insn uint32) bool {
	q := insn>>30&1 != 0
	pos := int(insn >> 11 & 15)
	if !q && pos > 7 {
		return c.undefined(insn)
	}
	n := 8
	if q {
		n = 16
	}
	var concat [32]byte
	for i := 0; i < n; i++ {
		concat[i] = byte(c.elem(insn>>5&31, i, 8))
		concat[n+i] = byte(c.elem(insn>>16&31, i, 8))
	}
	var out lanes
	for i := 0; i < n; i++ {
		out[i] = uint64(concat[pos+i])
	}
	c.put(insn&31, 8, n, &out)
	c.PC += 4
	return true
}

// advSIMDExpandImm implements AdvSIMDExpandImm.
func advSIMDExpandImm(op, cmode, imm8 uint32) (uint64, bool) {
	i := uint64(imm8)
	switch cmode >> 1 {
	case 0:
		return replicate(i, 32), true
	case 1:
		return replicate(i<<8, 32), true
	case 2:
		return replicate(i<<16, 32), true
	case 3:
		return replicate(i<<24, 32), true
	case 4:
		return replicate(i, 16), true
	case 5:
		return replicate(i<<8, 16), true
	case 6:
		if cmode&1 == 0 {
			return replicate(i<<8|0xFF, 32), true
		}
		return replicate(i<<16|0xFFFF, 32), true
	}
	switch {
	case cmode&1 == 0 && op == 0:
		return replicate(i, 8), true
	case cmode&1 == 0:
		var v uint64
		for b := 0; b < 8; b++ {
			if imm8>>b&1 != 0 {
				v |= 0xFF << (8 * b)
			}
		}
		return v, true
	case op == 0:
		return replicate(vfpExpandImm(imm8, ftSingle), 32), true
	default:
		return vfpExpandImm(imm8, ftDouble), true
	}
}

// MOVI, MVNI, ORR, BIC (immediate), FMOV (vector, immediate).
func (c *CPU) modImm(insn uint32) bool {
	q := insn>>30&1 != 0
	op := insn >> 29 & 1
	cmode := insn >> 12 & 15
	imm8 := insn>>16&7<<5 | insn>>5&31
	if insn>>11&1 != 0 { // FMOV (vector, immediate), half precision
		if op != 0 || cmode != 15 || !c.Feat.FP16 {
			return c.undefined(insn)
		}
		imm := replicate(vfpExpandImm(imm8, ftHalf), 16)
		hi := imm
		if !q {
			hi = 0
		}
		c.V[insn&31] = [2]uint64{imm, hi}
		c.PC += 4
		return true
	}
	imm, _ := advSIMDExpandImm(op, cmode, imm8)
	rd := insn & 31
	if cmode == 15 && op == 1 && !q {
		return c.undefined(insn)
	}
	hi := imm
	if !q {
		hi = 0
	}
	switch {
	case cmode&9 == 1 || cmode&13 == 9: // ORR, BIC (32-bit 0xx1, 16-bit 10x1)
		if op == 0 {
			c.V[rd][0] |= imm
			if q {
				c.V[rd][1] |= imm
			} else {
				c.V[rd][1] = 0
			}
		} else {
			c.V[rd][0] &^= imm
			if q {
				c.V[rd][1] &^= imm
			} else {
				c.V[rd][1] = 0
			}
		}
	case op == 1 && cmode < 14: // MVNI
		lo := ^imm
		hi = ^imm
		if !q {
			hi = 0
		}
		c.V[rd] = [2]uint64{lo, hi}
	default: // MOVI, FMOV
		c.V[rd] = [2]uint64{imm, hi}
	}
	c.PC += 4
	return true
}

// geometry returns the element size and count of a vector operand.
func geometry(q bool, size uint32) (esize uint32, n int) {
	esize = 8 << size
	n = 64 / int(esize)
	if q {
		n *= 2
	}
	return esize, n
}

func (c *CPU) threeSame(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	rm := insn >> 16 & 31
	opcode := insn >> 11 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	if opcode >= 0x18 {
		return c.threeSameFP(insn, scalar)
	}
	if opcode == 3 { // logical
		if scalar {
			return c.undefined(insn)
		}
		a, b, d := c.V[rn], c.V[rm], c.V[rd]
		var r [2]uint64
		for i := 0; i < 2; i++ {
			x, y, z := a[i], b[i], d[i]
			switch b2u(u)<<2 | size {
			case 0:
				r[i] = x & y
			case 1:
				r[i] = x &^ y
			case 2:
				r[i] = x | y
			case 3:
				r[i] = x | ^y
			case 4:
				r[i] = x ^ y
			case 5: // BSL
				r[i] = z&x | ^z&y
			case 6: // BIT
				r[i] = z&^y | x&y
			case 7: // BIF
				r[i] = z&y | x&^y
			}
		}
		if !q {
			r[1] = 0
		}
		c.V[rd] = r
		c.PC += 4
		return true
	}
	esize, n := geometry(q, size)
	if scalar {
		n = 1
		// Only some exist as scalars, and the plain ones only for D.
		switch opcode {
		case 1, 5, 9, 11: // saturating add, sub, shifts
		case 0x16: // SQDMULH, SQRDMULH
			if size != 1 && size != 2 {
				return c.undefined(insn)
			}
		case 6, 7, 8, 10, 0x10, 0x11:
			if size != 3 {
				return c.undefined(insn)
			}
		default:
			return c.undefined(insn)
		}
	} else if size == 3 && !q {
		return c.undefined(insn)
	}
	a := c.get(rn, esize, n)
	b := c.get(rm, esize, n)
	d := c.get(rd, esize, n)
	var r lanes
	signed := !u
	m := ones(esize)
	cmp := func(t bool) uint64 {
		if t {
			return m
		}
		return 0
	}
	pairwise := opcode == 0x14 || opcode == 0x15 || opcode == 0x17
	if pairwise {
		if scalar || (opcode == 0x17 && u) || (size == 3 && opcode != 0x17) {
			return c.undefined(insn)
		}
		// Operate on the concatenation a:b, pairs of adjacent lanes.
		var cat [32]uint64
		copy(cat[:n], a[:n])
		copy(cat[n:], b[:n])
		for i := 0; i < n; i++ {
			x, y := cat[2*i], cat[2*i+1]
			switch opcode {
			case 0x14:
				r[i] = maxElem(x, y, esize, signed)
			case 0x15:
				r[i] = minElem(x, y, esize, signed)
			case 0x17:
				r[i] = (x + y) & m
			}
		}
		c.put(rd, esize, n, &r)
		c.PC += 4
		return true
	}
	for i := 0; i < n; i++ {
		x, y := a[i], b[i]
		switch opcode {
		case 0x00, 0x02, 0x04: // HADD, RHADD, HSUB
			var v int64
			if signed {
				switch opcode {
				case 0:
					v = (sx(x, esize) + sx(y, esize)) >> 1
				case 2:
					v = (sx(x, esize) + sx(y, esize) + 1) >> 1
				default:
					v = (sx(x, esize) - sx(y, esize)) >> 1
				}
			} else {
				switch opcode {
				case 0:
					v = (int64(x) + int64(y)) >> 1
				case 2:
					v = (int64(x) + int64(y) + 1) >> 1
				default:
					v = (int64(x) - int64(y)) >> 1
				}
			}
			if size == 3 {
				return c.undefined(insn)
			}
			r[i] = uint64(v) & m
		case 0x01:
			if signed {
				r[i] = c.sqadd(x, y, esize)
			} else {
				r[i] = c.uqadd(x, y, esize)
			}
		case 0x05:
			if signed {
				r[i] = c.sqsub(x, y, esize)
			} else {
				r[i] = c.uqsub(x, y, esize)
			}
		case 0x06: // CMGT, CMHI
			if signed {
				r[i] = cmp(sx(x, esize) > sx(y, esize))
			} else {
				r[i] = cmp(x > y)
			}
		case 0x07: // CMGE, CMHS
			if signed {
				r[i] = cmp(sx(x, esize) >= sx(y, esize))
			} else {
				r[i] = cmp(x >= y)
			}
		case 0x08, 0x09, 0x0A, 0x0B: // SSHL, SQSHL, SRSHL, SQRSHL (and U)
			sh := int64(int8(y))
			r[i] = c.shiftElem(x, sh, esize, signed, opcode&2 != 0, opcode&1 != 0)
		case 0x0C:
			if size == 3 {
				return c.undefined(insn)
			}
			r[i] = maxElem(x, y, esize, signed)
		case 0x0D:
			if size == 3 {
				return c.undefined(insn)
			}
			r[i] = minElem(x, y, esize, signed)
		case 0x0E, 0x0F: // ABD, ABA
			if size == 3 {
				return c.undefined(insn)
			}
			var diff uint64
			if signed {
				v := sx(x, esize) - sx(y, esize)
				if v < 0 {
					v = -v
				}
				diff = uint64(v)
			} else if x > y {
				diff = x - y
			} else {
				diff = y - x
			}
			if opcode == 0x0F {
				diff += d[i]
			}
			r[i] = diff & m
		case 0x10: // ADD, SUB
			if u {
				r[i] = (x - y) & m
			} else {
				r[i] = (x + y) & m
			}
		case 0x11: // CMTST, CMEQ
			if u {
				r[i] = cmp(x == y)
			} else {
				r[i] = cmp(x&y != 0)
			}
		case 0x12: // MLA, MLS
			if size == 3 {
				return c.undefined(insn)
			}
			if u {
				r[i] = (d[i] - x*y) & m
			} else {
				r[i] = (d[i] + x*y) & m
			}
		case 0x13: // MUL, PMUL
			if size == 3 || u && size != 0 {
				return c.undefined(insn)
			}
			if u {
				r[i] = pmul8(x, y)
			} else {
				r[i] = x * y & m
			}
		case 0x16: // SQDMULH, SQRDMULH
			if size == 0 || size == 3 {
				return c.undefined(insn)
			}
			r[i] = c.sqdmulh(x, y, esize, u)
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}

func maxElem(x, y uint64, esize uint32, signed bool) uint64 {
	if signed {
		if sx(x, esize) >= sx(y, esize) {
			return x
		}
		return y
	}
	if x >= y {
		return x
	}
	return y
}

func minElem(x, y uint64, esize uint32, signed bool) uint64 {
	if signed {
		if sx(x, esize) <= sx(y, esize) {
			return x
		}
		return y
	}
	if x <= y {
		return x
	}
	return y
}

// pmul8 is a polynomial (carry-less) multiplication of bytes, truncated.
func pmul8(x, y uint64) uint64 {
	var r uint64
	for i := 0; i < 8; i++ {
		if y>>i&1 != 0 {
			r ^= x << i
		}
	}
	return r & 0xFF
}

// pmull multiplies polynomials of n bits into 2n bits.
func pmull(x, y uint64, n uint32) uint64 {
	var r uint64
	for i := uint32(0); i < n; i++ {
		if y>>i&1 != 0 {
			r ^= x << i
		}
	}
	return r & ones(2*n)
}

// sqdmulh is (2*x*y [+ rounding]) >> esize, saturated.
func (c *CPU) sqdmulh(x, y uint64, esize uint32, round bool) uint64 {
	a, b := sx(x, esize), sx(y, esize)
	if esize == 32 && a == math.MinInt32 && b == math.MinInt32 {
		c.qc()
		return 1<<31 - 1
	}
	p := a * b * 2 // fits in int64 otherwise
	if round {
		p += 1 << (esize - 1)
	}
	return c.satS(p>>esize, esize)
}

// sqdmull is 2*x*y in 2*esize bits, saturated.
func (c *CPU) sqdmull(x, y uint64, esize uint32) uint64 {
	a, b := sx(x, esize), sx(y, esize)
	if esize == 32 {
		if a == math.MinInt32 && b == math.MinInt32 {
			c.qc()
			return 1<<63 - 1
		}
		return uint64(a * b * 2)
	}
	return c.satS(a*b*2, 2*esize)
}

// Two-register miscellaneous.
func (c *CPU) twoMisc(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	opcode := insn >> 12 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	if opcode >= 0x0C && opcode <= 0x0F || opcode >= 0x16 {
		return c.twoMiscFP(insn, scalar)
	}
	esize, n := geometry(q, size)
	if scalar {
		n = 1
	}
	m := ones(esize)
	cmp := func(t bool) uint64 {
		if t {
			return m
		}
		return 0
	}
	switch opcode {
	case 0x12, 0x14: // XTN, SQXTN, SQXTUN, UQXTN (narrowing)
		if size == 3 {
			return c.undefined(insn)
		}
		if opcode == 0x12 && !u && scalar {
			return c.undefined(insn) // no scalar XTN
		}
		src := c.get(rn, 2*esize, 64/int(esize))
		cnt := 64 / int(esize)
		if scalar {
			cnt = 1
		}
		var r lanes
		for i := 0; i < cnt; i++ {
			x := src[i]
			switch {
			case opcode == 0x12 && !u: // XTN
				r[i] = x & m
			case opcode == 0x12: // SQXTUN
				r[i] = c.satU(sx(x, 2*esize), esize)
			case !u: // SQXTN
				r[i] = c.satS(sx(x, 2*esize), esize)
			default: // UQXTN
				if esize == 32 {
					if x > ones(32) {
						c.qc()
						x = ones(32)
					}
					r[i] = x
				} else {
					r[i] = c.satU(int64(x), esize)
				}
			}
		}
		if scalar {
			c.put(rd, esize, 1, &r)
		} else {
			c.putHalf(rd, esize, cnt, &r, q)
		}
		c.PC += 4
		return true
	case 0x13: // SHLL
		if !u || scalar || size == 3 {
			return c.undefined(insn)
		}
		cnt := 64 / int(esize)
		src := c.get(rn, esize, 2*cnt)
		var r lanes
		for i := 0; i < cnt; i++ {
			x := src[i]
			if q {
				x = src[cnt+i]
			}
			r[i] = x << esize
		}
		c.put(rd, 2*esize, cnt, &r)
		c.PC += 4
		return true
	}
	if !scalar && size == 3 && !q {
		return c.undefined(insn)
	}
	if scalar {
		switch opcode {
		case 3, 7: // SUQADD, USQADD, SQABS, SQNEG
		case 8, 9, 10, 11:
			if size != 3 {
				return c.undefined(insn)
			}
		default:
			return c.undefined(insn)
		}
	}
	a := c.get(rn, esize, n)
	d := c.get(rd, esize, n)
	var r lanes
	switch opcode {
	case 0, 1: // REV64, REV32, REV16: reverse elements within containers
		cont := uint32(64)
		switch {
		case opcode == 0 && u:
			cont = 32
		case opcode == 1 && u:
			return c.undefined(insn)
		case opcode == 1:
			cont = 16
		}
		if esize >= cont {
			return c.undefined(insn)
		}
		per := int(cont / esize)
		for i := 0; i < n; i++ {
			base := i / per * per
			r[i] = a[base+per-1-(i-base)]
		}
	case 2, 6: // SADDLP, UADDLP, SADALP, UADALP
		if size == 3 {
			return c.undefined(insn)
		}
		for i := 0; i < n/2; i++ {
			var s uint64
			if u {
				s = a[2*i] + a[2*i+1]
			} else {
				s = uint64(sx(a[2*i], esize) + sx(a[2*i+1], esize))
			}
			if opcode == 6 {
				s += c.elem(rd, i, 2*esize)
			}
			r[i] = s & ones(2*esize)
		}
		c.put(rd, 2*esize, n/2, &r)
		c.PC += 4
		return true
	case 3: // SUQADD, USQADD
		for i := 0; i < n; i++ {
			x, y := a[i], d[i]
			if !u { // signed accumulator + unsigned value
				if esize == 64 {
					r[i] = c.suqadd64(y, x)
				} else {
					r[i] = c.satS(sx(y, esize)+int64(x), esize)
				}
			} else {
				if esize == 64 {
					r[i] = c.usqadd64(y, x)
				} else {
					r[i] = c.satU(int64(y)+sx(x, esize), esize)
				}
			}
		}
	case 4: // CLS, CLZ
		if size == 3 {
			return c.undefined(insn)
		}
		for i := 0; i < n; i++ {
			x := a[i]
			if u {
				r[i] = uint64(bits.LeadingZeros64(x) - (64 - int(esize)))
			} else {
				y := (x>>1 ^ x) & ones(esize-1)
				r[i] = uint64(bits.LeadingZeros64(y)-(64-int(esize))) - 1
			}
		}
	case 5: // CNT, NOT, RBIT
		switch {
		case !u && size == 0:
			for i := 0; i < n; i++ {
				r[i] = uint64(bits.OnesCount64(a[i]))
			}
		case u && size == 0:
			for i := 0; i < n; i++ {
				r[i] = ^a[i] & 0xFF
			}
		case u && size == 1:
			esize, n = geometry(q, 0)
			a = c.get(rn, 8, n)
			for i := 0; i < n; i++ {
				r[i] = uint64(bits.Reverse8(uint8(a[i])))
			}
		default:
			return c.undefined(insn)
		}
	case 7: // SQABS, SQNEG
		for i := 0; i < n; i++ {
			v := sx(a[i], esize)
			if u {
				v = -v
			} else if v < 0 {
				v = -v
			}
			if esize == 64 && a[i] == 1<<63 {
				c.qc()
				r[i] = 1<<63 - 1
				continue
			}
			if esize == 64 {
				r[i] = uint64(v)
			} else {
				r[i] = c.satS(v, esize)
			}
		}
	case 8: // CMGT #0, CMGE #0
		for i := 0; i < n; i++ {
			if u {
				r[i] = cmp(sx(a[i], esize) >= 0)
			} else {
				r[i] = cmp(sx(a[i], esize) > 0)
			}
		}
	case 9: // CMEQ #0, CMLE #0
		for i := 0; i < n; i++ {
			if u {
				r[i] = cmp(sx(a[i], esize) <= 0)
			} else {
				r[i] = cmp(a[i] == 0)
			}
		}
	case 10: // CMLT #0
		if u {
			return c.undefined(insn)
		}
		for i := 0; i < n; i++ {
			r[i] = cmp(sx(a[i], esize) < 0)
		}
	case 11: // ABS, NEG
		for i := 0; i < n; i++ {
			v := sx(a[i], esize)
			if u || v < 0 {
				v = -v
			}
			r[i] = uint64(v) & m
		}
	default:
		return c.undefined(insn)
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}

// suqadd64: signed y plus unsigned x, saturated to the signed range.
func (c *CPU) suqadd64(y, x uint64) uint64 {
	if int64(y) < 0 {
		// The true sum is in [-2^63, 2^64-2^63): only too large is possible.
		if x > uint64(1<<63-1)+(^y+1) {
			c.qc()
			return 1<<63 - 1
		}
		return y + x
	}
	s, carry := bits.Add64(y, x, 0)
	if carry != 0 || s > 1<<63-1 {
		c.qc()
		return 1<<63 - 1
	}
	return s
}

// usqadd64: unsigned y plus signed x, saturated to the unsigned range.
func (c *CPU) usqadd64(y, x uint64) uint64 {
	if int64(x) >= 0 {
		return c.uqadd64(y, x)
	}
	neg := ^x + 1
	if neg > y {
		c.qc()
		return 0
	}
	return y - neg
}

// Across lanes: ADDV, SADDLV, UADDLV, SMAXV, UMAXV, SMINV, UMINV, and the
// floating-point ones.
func (c *CPU) acrossLanes(insn uint32) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	opcode := insn >> 12 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	if (opcode == 0x0C || opcode == 0x0F) && !u {
		return c.acrossLanesFP16(insn)
	}
	if opcode == 0x0C || opcode == 0x0F {
		if size&1 != 0 || !q {
			return c.undefined(insn)
		}
		a := c.get(rn, 32, 4)
		// Pairwise, as a tree: (a0 op a1) op (a2 op a3).
		f := func(x, y uint64) uint64 {
			switch {
			case opcode == 0x0C && size == 0:
				return fpMax(ftSingle, x, y, true)
			case opcode == 0x0C:
				return fpMin(ftSingle, x, y, true)
			case size == 0:
				return fpMax(ftSingle, x, y, false)
			default:
				return fpMin(ftSingle, x, y, false)
			}
		}
		c.V[rd] = [2]uint64{f(f(a[0], a[1]), f(a[2], a[3])), 0}
		c.PC += 4
		return true
	}
	esize, n := geometry(q, size)
	if size == 3 || (size == 2 && !q) {
		return c.undefined(insn)
	}
	a := c.get(rn, esize, n)
	var r uint64
	switch opcode {
	case 0x03: // SADDLV, UADDLV
		var s int64
		for i := 0; i < n; i++ {
			if u {
				s += int64(a[i])
			} else {
				s += sx(a[i], esize)
			}
		}
		r = uint64(s) & ones(2*esize)
	case 0x0A, 0x1A: // MAXV, MINV
		r = a[0]
		for i := 1; i < n; i++ {
			if opcode == 0x0A {
				r = maxElem(r, a[i], esize, !u)
			} else {
				r = minElem(r, a[i], esize, !u)
			}
		}
	case 0x1B: // ADDV
		if u {
			return c.undefined(insn)
		}
		for i := 0; i < n; i++ {
			r += a[i]
		}
		r &= ones(esize)
	default:
		return c.undefined(insn)
	}
	c.V[rd] = [2]uint64{r, 0}
	c.PC += 4
	return true
}

// Scalar pairwise: ADDP, FADDP, FMAXP, FMINP, FMAXNMP, FMINNMP.
func (c *CPU) scalarPairwise(insn uint32) bool {
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	opcode := insn >> 12 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	if !u && (opcode == 0x0C || opcode == 0x0D || opcode == 0x0F) {
		return c.scalarPairwiseFP16(insn)
	}
	if !u {
		if opcode != 0x1B || size != 3 {
			return c.undefined(insn)
		}
		c.V[rd] = [2]uint64{c.V[rn][0] + c.V[rn][1], 0}
		c.PC += 4
		return true
	}
	ft := size & 1
	var x, y uint64
	if ft == ftSingle {
		x, y = c.V[rn][0]&0xFFFFFFFF, c.V[rn][0]>>32
	} else {
		x, y = c.V[rn][0], c.V[rn][1]
	}
	var r uint64
	switch opcode {
	case 0x0C:
		if size>>1 == 0 {
			r = fpMax(ft, x, y, true)
		} else {
			r = fpMin(ft, x, y, true)
		}
	case 0x0D:
		if size>>1 != 0 {
			return c.undefined(insn)
		}
		r = fpAdd(ft, x, y)
	case 0x0F:
		if size>>1 == 0 {
			r = fpMax(ft, x, y, false)
		} else {
			r = fpMin(ft, x, y, false)
		}
	default:
		return c.undefined(insn)
	}
	c.V[rd] = [2]uint64{r, 0}
	c.PC += 4
	return true
}

// Three different: the widening, narrowing and long operations.
func (c *CPU) threeDiff(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	rm := insn >> 16 & 31
	opcode := insn >> 12 & 15
	rn := insn >> 5 & 31
	rd := insn & 31
	esize := uint32(8) << size
	cnt := 64 / int(esize)
	if scalar {
		cnt = 1
		switch opcode {
		case 9, 11, 13: // SQDMLAL, SQDMLSL, SQDMULL
			if u || size == 0 || size == 3 {
				return c.undefined(insn)
			}
		default:
			return c.undefined(insn)
		}
	}
	if size == 3 && opcode != 14 {
		return c.undefined(insn)
	}
	// The narrow operands come from the lower or (Q) upper halves.
	half := func(r uint32, es uint32) lanes {
		all := c.get(r, es, 128/int(es))
		var l lanes
		off := 0
		if q && !scalar {
			off = 64 / int(es)
		}
		copy(l[:], all[off:off+64/int(es)])
		return l
	}
	ext := func(x uint64, es uint32) int64 {
		if u {
			return int64(x)
		}
		return sx(x, es)
	}
	wide := 2 * esize
	wm := ones(wide)
	var r lanes
	switch opcode {
	case 0, 2: // ADDL, SUBL
		a, b := half(rn, esize), half(rm, esize)
		for i := 0; i < cnt; i++ {
			if opcode == 0 {
				r[i] = uint64(ext(a[i], esize)+ext(b[i], esize)) & wm
			} else {
				r[i] = uint64(ext(a[i], esize)-ext(b[i], esize)) & wm
			}
		}
	case 1, 3: // ADDW, SUBW
		a := c.get(rn, wide, cnt)
		b := half(rm, esize)
		for i := 0; i < cnt; i++ {
			if opcode == 1 {
				r[i] = (a[i] + uint64(ext(b[i], esize))) & wm
			} else {
				r[i] = (a[i] - uint64(ext(b[i], esize))) & wm
			}
		}
	case 4, 6: // ADDHN, RADDHN, SUBHN, RSUBHN
		a := c.get(rn, wide, cnt)
		b := c.get(rm, wide, cnt)
		var out lanes
		for i := 0; i < cnt; i++ {
			var s uint64
			if opcode == 4 {
				s = a[i] + b[i]
			} else {
				s = a[i] - b[i]
			}
			if u {
				s += 1 << (esize - 1)
			}
			out[i] = s & wm >> esize
		}
		c.putHalf(rd, esize, cnt, &out, q)
		c.PC += 4
		return true
	case 5, 7: // ABAL, ABDL
		a, b := half(rn, esize), half(rm, esize)
		for i := 0; i < cnt; i++ {
			d := ext(a[i], esize) - ext(b[i], esize)
			if d < 0 {
				d = -d
			}
			if opcode == 5 {
				d += int64(c.elem(rd, i, wide))
			}
			r[i] = uint64(d) & wm
		}
	case 8, 10, 12: // MLAL, MLSL, MULL
		a, b := half(rn, esize), half(rm, esize)
		for i := 0; i < cnt; i++ {
			var p uint64
			if esize == 32 {
				if u {
					p = a[i] * b[i]
				} else {
					p = uint64(sx(a[i], 32) * sx(b[i], 32))
				}
			} else {
				p = uint64(ext(a[i], esize) * ext(b[i], esize))
			}
			switch opcode {
			case 8:
				p += c.elem(rd, i, wide)
			case 10:
				p = c.elem(rd, i, wide) - p
			}
			r[i] = p & wm
		}
	case 9, 11, 13: // SQDMLAL, SQDMLSL, SQDMULL
		if u || size == 0 {
			return c.undefined(insn)
		}
		a, b := half(rn, esize), half(rm, esize)
		for i := 0; i < cnt; i++ {
			p := c.sqdmull(a[i], b[i], esize)
			switch opcode {
			case 9:
				p = c.sqadd(c.elem(rd, i, wide), p, wide)
			case 11:
				p = c.sqsub(c.elem(rd, i, wide), p, wide)
			}
			r[i] = p
		}
	case 14: // PMULL
		if u || size == 1 || size == 2 || size == 3 && !c.Feat.AES {
			return c.undefined(insn)
		}
		if size == 3 { // PMULL{2} .1Q, FEAT_PMULL
			x, y := c.V[rn][0], c.V[rm][0]
			if q {
				x, y = c.V[rn][1], c.V[rm][1]
			}
			lo, hi := clmul64(x, y)
			c.V[rd] = [2]uint64{lo, hi}
			c.PC += 4
			return true
		}
		a, b := half(rn, 8), half(rm, 8)
		for i := 0; i < 8; i++ {
			r[i] = pmull(a[i], b[i], 8)
		}
	default:
		return c.undefined(insn)
	}
	c.put(rd, wide, cnt, &r)
	c.PC += 4
	return true
}

// Shift by immediate (vector and scalar).
func (c *CPU) shiftImm(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	immh := insn >> 19 & 15
	immhb := insn >> 16 & 127
	opcode := insn >> 11 & 31
	rn := insn >> 5 & 31
	rd := insn & 31
	hsb := uint32(bits.Len32(immh) - 1)
	esize := uint32(8) << hsb
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	if scalar {
		n = 1
	}
	m := ones(esize)
	rshift := int64(2*esize) - int64(immhb)
	lshift := int64(immhb) - int64(esize)
	switch opcode {
	case 0x10, 0x11, 0x12, 0x13: // SHRN, RSHRN, SQ(R)SHR(U)N, UQ(R)SHRN
		if immh&8 != 0 {
			return c.undefined(insn)
		}
		if scalar && opcode < 0x12 && !u {
			return c.undefined(insn)
		}
		cnt := 64 / int(esize)
		if scalar {
			cnt = 1
		}
		src := c.get(rn, 2*esize, cnt)
		round := opcode&1 != 0
		var r lanes
		for i := 0; i < cnt; i++ {
			x := src[i]
			switch {
			case opcode < 0x12 && !u: // SHRN, RSHRN
				v := x
				if round {
					v += 1 << (rshift - 1)
				}
				r[i] = v >> uint(rshift) & m
			case opcode < 0x12: // SQSHRUN, SQRSHRUN
				v := c.shiftElem(x, -rshift, 2*esize, true, round, false)
				r[i] = c.satU(sx(v, 2*esize), esize)
			case !u: // SQSHRN, SQRSHRN
				v := c.shiftElem(x, -rshift, 2*esize, true, round, false)
				r[i] = c.satS(sx(v, 2*esize), esize)
			default: // UQSHRN, UQRSHRN
				v := c.shiftElem(x, -rshift, 2*esize, false, round, false)
				if esize == 32 {
					if v > ones(32) {
						c.qc()
						v = ones(32)
					}
					r[i] = v
				} else {
					r[i] = c.satU(int64(v), esize)
				}
			}
		}
		if scalar {
			c.put(rd, esize, 1, &r)
		} else {
			c.putHalf(rd, esize, cnt, &r, q)
		}
		c.PC += 4
		return true
	case 0x14: // SSHLL, USHLL
		if immh&8 != 0 || scalar {
			return c.undefined(insn)
		}
		cnt := 64 / int(esize)
		all := c.get(rn, esize, 2*cnt)
		var r lanes
		for i := 0; i < cnt; i++ {
			x := all[i]
			if q {
				x = all[cnt+i]
			}
			if !u {
				x = signExtend(x, esize)
			}
			r[i] = x << uint(lshift) & ones(2*esize)
		}
		c.put(rd, 2*esize, cnt, &r)
		c.PC += 4
		return true
	case 0x1C, 0x1F: // SCVTF, UCVTF, FCVTZS, FCVTZU (fixed point)
		if esize == 16 && c.Feat.FP16 {
			fbits := uint32(rshift)
			a := c.get(rn, 16, n)
			var r lanes
			for i := 0; i < n; i++ {
				if opcode == 0x1C {
					r[i] = c.intToHalf(a[i], u, 16, fbits)
				} else {
					r[i] = c.hToInt(a[i], rnZero, u, 16, fbits)
				}
			}
			c.put(rd, 16, n, &r)
			c.PC += 4
			return true
		}
		if esize < 32 {
			return c.undefined(insn)
		}
		if !scalar && esize == 64 && !q {
			return c.undefined(insn)
		}
		ft := uint32(ftSingle)
		if esize == 64 {
			ft = ftDouble
		}
		fbits := uint32(rshift)
		a := c.get(rn, esize, n)
		var r lanes
		for i := 0; i < n; i++ {
			if opcode == 0x1C {
				r[i] = intToFP(ft, a[i], u, esize, fbits)
			} else {
				r[i] = fpToInt(ft, a[i], 3, u, esize, fbits)
			}
		}
		c.put(rd, esize, n, &r)
		c.PC += 4
		return true
	}
	if !scalar && immh&8 != 0 && !q {
		return c.undefined(insn)
	}
	if scalar && immh&8 == 0 {
		switch opcode {
		case 0x0C, 0x0E: // SQSHLU, SQSHL, UQSHL take any size
		default:
			return c.undefined(insn)
		}
	}
	a := c.get(rn, esize, n)
	d := c.get(rd, esize, n)
	var r lanes
	for i := 0; i < n; i++ {
		x := a[i]
		switch opcode {
		case 0x00, 0x02, 0x04, 0x06: // SSHR, SSRA, SRSHR, SRSRA (and U)
			v := c.shiftElem(x, -rshift, esize, !u, opcode&4 != 0, false)
			if opcode&2 != 0 {
				v = (v + d[i]) & m
			}
			r[i] = v
		case 0x08: // SRI
			if !u {
				return c.undefined(insn)
			}
			var mask uint64
			if rshift < 64 {
				mask = m >> uint(rshift)
			}
			var v uint64
			if rshift < 64 {
				v = x >> uint(rshift)
			}
			r[i] = d[i]&^mask | v&mask
		case 0x0A: // SHL, SLI
			if u {
				mask := m << uint(lshift) & m
				r[i] = d[i]&^mask | x<<uint(lshift)&mask
			} else {
				r[i] = x << uint(lshift) & m
			}
		case 0x0C: // SQSHLU
			if !u {
				return c.undefined(insn)
			}
			v := sx(x, esize)
			if v < 0 {
				c.qc()
				r[i] = 0
				continue
			}
			r[i] = c.shiftElem(x, lshift, esize, false, false, true)
		case 0x0E: // SQSHL, UQSHL (immediate)
			r[i] = c.shiftElem(x, lshift, esize, !u, false, true)
		default:
			return c.undefined(insn)
		}
	}
	c.put(rd, esize, n, &r)
	c.PC += 4
	return true
}

// Multiply by element.
func (c *CPU) byElement(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	l := insn >> 21 & 1
	mbit := insn >> 20 & 1
	rm := insn >> 16 & 15
	opcode := insn >> 12 & 15
	h := insn >> 11 & 1
	rn := insn >> 5 & 31
	rd := insn & 31
	switch {
	case opcode == 9: // FMUL, FMULX
		return c.byElementFP(insn, scalar)
	case opcode == 1 || opcode == 5: // FMLA, FMLS
		if u {
			return c.undefined(insn) // FCMLA
		}
		return c.byElementFP(insn, scalar)
	case size == 2 && !scalar && (!u && opcode&11 == 0 || u && opcode&11 == 8):
		// FMLAL, FMLSL, FMLAL2, FMLSL2
		return c.fmlal(insn, opcode&4 != 0, u, int(h<<2|l<<1|mbit))
	case opcode == 14 && size == 2 && !scalar: // SDOT, UDOT
		if !c.Feat.DotProd {
			return c.undefined(insn)
		}
		w := c.elem(rm|mbit<<4, int(h<<1|l), 32)
		_, n := geometry(q, 2)
		a, d := c.get(rn, 32, n), c.get(rd, 32, n)
		var r lanes
		for i := 0; i < n; i++ {
			r[i] = dot4(d[i], a[i], w, u)
		}
		c.put(rd, 32, n, &r)
		c.PC += 4
		return true
	}
	var index int
	switch size {
	case 1:
		index = int(h<<2 | l<<1 | mbit)
	case 2:
		index = int(h<<1 | l)
		rm |= mbit << 4
	default:
		return c.undefined(insn)
	}
	esize := uint32(8) << size
	n := 64 / int(esize)
	if q {
		n *= 2
	}
	b := c.elem(rm, index, esize)
	m := ones(esize)
	switch {
	case !u && opcode == 8, u && (opcode == 0 || opcode == 4), opcode == 12 || opcode == 13, u && opcode == 15:
		// MUL, MLA, MLS, SQDMULH, SQRDMULH, SQRDMLAH, SQRDMLSH:
		// same-size results.
		if scalar && opcode < 12 {
			return c.undefined(insn)
		}
		if u && (opcode == 12 || !c.Feat.RDM) {
			return c.undefined(insn)
		}
		if scalar {
			n = 1
		}
		a := c.get(rn, esize, n)
		d := c.get(rd, esize, n)
		var r lanes
		for i := 0; i < n; i++ {
			switch {
			case opcode == 8:
				r[i] = a[i] * b & m
			case opcode == 0:
				r[i] = (d[i] + a[i]*b) & m
			case opcode == 4:
				r[i] = (d[i] - a[i]*b) & m
			case u:
				r[i] = c.sqrdmlah(d[i], a[i], b, esize, opcode == 15)
			default:
				r[i] = c.sqdmulh(a[i], b, esize, opcode == 13)
			}
		}
		c.put(rd, esize, n, &r)
	case opcode == 2 || opcode == 6 || opcode == 10 || (!u && (opcode == 3 || opcode == 7 || opcode == 11)):
		// [SU]MLAL, [SU]MLSL, [SU]MULL, SQDMLAL, SQDMLSL, SQDMULL.
		sat := opcode&1 != 0
		if scalar && !sat {
			return c.undefined(insn)
		}
		cnt := 64 / int(esize)
		if scalar {
			cnt = 1
		}
		all := c.get(rn, esize, 128/int(esize))
		off := 0
		if q && !scalar {
			off = cnt
		}
		wide := 2 * esize
		var r lanes
		for i := 0; i < cnt; i++ {
			x := all[off+i]
			acc := c.elem(rd, i, wide)
			if sat {
				p := c.sqdmull(x, b, esize)
				switch opcode {
				case 3:
					p = c.sqadd(acc, p, wide)
				case 7:
					p = c.sqsub(acc, p, wide)
				}
				r[i] = p
				continue
			}
			var p uint64
			if u {
				p = x * b
			} else {
				p = uint64(sx(x, esize) * sx(b, esize))
			}
			switch opcode {
			case 2:
				p = acc + p
			case 6:
				p = acc - p
			}
			r[i] = p & ones(wide)
		}
		c.put(rd, wide, cnt, &r)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// Three same (extra): SQRDMLAH, SQRDMLSH (FEAT_RDM), SDOT, UDOT
// (FEAT_DotProd).
func (c *CPU) threeSameExtra(insn uint32, scalar bool) bool {
	q := insn>>30&1 != 0
	u := insn>>29&1 != 0
	size := insn >> 22 & 3
	rm := insn >> 16 & 31
	opcode := insn >> 11 & 15
	rn := insn >> 5 & 31
	rd := insn & 31
	switch {
	case u && opcode <= 1 && (size == 1 || size == 2) && c.Feat.RDM:
		esize, n := geometry(q, size)
		if scalar {
			n = 1
		}
		a, b, d := c.get(rn, esize, n), c.get(rm, esize, n), c.get(rd, esize, n)
		var r lanes
		for i := 0; i < n; i++ {
			r[i] = c.sqrdmlah(d[i], a[i], b[i], esize, opcode == 1)
		}
		c.put(rd, esize, n, &r)
	case opcode == 2 && size == 2 && !scalar && c.Feat.DotProd:
		_, n := geometry(q, 2)
		a, b, d := c.get(rn, 32, n), c.get(rm, 32, n), c.get(rd, 32, n)
		var r lanes
		for i := 0; i < n; i++ {
			r[i] = dot4(d[i], a[i], b[i], u)
		}
		c.put(rd, 32, n, &r)
	default:
		return c.undefined(insn)
	}
	c.PC += 4
	return true
}

// sqrdmlah is SQRDMLAH (or SQRDMLSH): acc + (2*x*y [negated] + rounding)
// >> esize, saturated; acc<<esize drops out of the shift.
func (c *CPU) sqrdmlah(acc, x, y uint64, esize uint32, sub bool) uint64 {
	p := sx(x, esize) * sx(y, esize)
	if sub {
		p = -p
	}
	return c.satS(sx(acc, esize)+(p+1<<(esize-2))>>(esize-1), esize)
}

// dot4 adds the dot product of the bytes of x and y to the 32-bit acc.
func dot4(acc, x, y uint64, unsigned bool) uint64 {
	s := uint32(acc)
	for j := 0; j < 4; j++ {
		a, b := x>>(8*j)&0xFF, y>>(8*j)&0xFF
		if unsigned {
			s += uint32(a * b)
		} else {
			s += uint32(int32(int8(a)) * int32(int8(b)))
		}
	}
	return uint64(s)
}
